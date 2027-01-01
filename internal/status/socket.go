package status

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// SocketPath returns where onejob answers that runs with a config file. It only depends
// on that path and on the user, so that the command finds it from another environment,
// and also if the config is not valid anymore. Links are not followed, because a config
// can be a link that changes. The length is fixed, because the one of a socket is limited.
func SocketPath(configPath string) (string, error) {
	path, err := filepath.Abs(configPath)
	if err != nil {
		return "", fmt.Errorf("cannot find the directory of the config: %w", err)
	}
	sum := sha256.Sum256([]byte(path))
	return fmt.Sprintf("/tmp/onejob-%d-%x/status.sock", os.Geteuid(), sum[:16]), nil
}

// Listen listens on a socket that only this user can open, in a directory of its own. The
// directory is locked until the listener is closed, and only the process that has the lock
// changes what is in there. So no process can take the socket from another one, and what
// is left of a process that was killed does no harm.
func Listen(path string) (net.Listener, error) {
	name := filepath.Dir(path)
	dir, err := lockDirectory(name)
	if err != nil {
		return nil, err
	}
	l, err := bind(path)
	if err != nil {
		_ = os.Remove(name) // It is fine if it has something else.
		_ = dir.Close()
		return nil, err
	}
	return &listener{UnixListener: l, path: name, dir: dir}, nil
}

type listener struct {
	*net.UnixListener
	path string // of the directory
	dir  *os.File
	once sync.Once
	err  error
}

// Close removes the socket and its directory, and then gives up the lock.
func (l *listener) Close() error {
	l.once.Do(func() {
		l.err = l.UnixListener.Close()
		_ = os.Remove(l.path) // It is fine if it has something else.
		_ = l.dir.Close()
	})
	return l.err
}

// lockDirectory makes a directory if there is none, and locks it.
func lockDirectory(name string) (*os.File, error) {
	for range 10 {
		dir, err := tryDirectory(name)
		if dir != nil || err != nil {
			return dir, err
		}
	}
	return nil, fmt.Errorf("%s: the directory is replaced again and again", name)
}

// tryDirectory returns nil without an error if the directory was replaced meanwhile, which
// a process does that ends.
func tryDirectory(name string) (*os.File, error) {
	if err := os.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	dir, err := os.OpenFile(name, syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("the directory of the socket: %w", err)
	}
	same, err := claimDirectory(dir, name)
	if err != nil || !same {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

// claimDirectory locks an open directory. It returns false if the name is that of another
// one now.
func claimDirectory(dir *os.File, name string) (bool, error) {
	info, err := dir.Stat()
	if err != nil {
		return false, err
	}
	if !isOurs(info) {
		return false, fmt.Errorf("%s belongs to another user", name)
	}
	err = syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	switch {
	case errors.Is(err, syscall.EWOULDBLOCK):
		return false, errors.New("another process answers for this config already")
	case err != nil:
		return false, fmt.Errorf("cannot lock %s: %w", name, err)
	}
	now, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !os.SameFile(info, now) {
		return false, nil
	}
	if err == nil && info.Mode().Perm() != 0o700 {
		err = dir.Chmod(0o700)
	}
	return err == nil, err
}

// isOurs reports whether a file belongs to the user of this process.
func isOurs(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid()
}

func bind(path string) (*net.UnixListener, error) {
	switch info, err := os.Lstat(path); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	case info.Mode().Type() != fs.ModeSocket:
		return nil, fmt.Errorf("%s is not a socket, so onejob does not replace it", path)
	default: // A process that was killed has left it.
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = l.Close()
		return nil, err
	}
	return l, nil
}
