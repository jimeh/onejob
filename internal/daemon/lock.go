package daemon

import (
	"errors"
	"os"
	"syscall"
)

// lock keeps a second process with the same SSH key from starting, because it would
// delete the machines of the first one. The system releases the lock when the file is
// closed or the process ends, however that happens. If it is the file that is locked
// already, lock returns that one.
//
// It is only a guard against an accident, so nothing but another process that has it
// is an error. The file is nil if it cannot be locked.
func (d *Daemon) lock(name string) (*os.File, error) {
	f, err := os.Open(name)
	if err == nil && sameFile(f, d.key) {
		_ = f.Close()
		return d.key, nil
	}
	if err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err == nil {
		return f, nil
	}
	_ = f.Close() // It is fine if there is no file.
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, errors.New("another onejob process runs with the same SSH key; " +
			"only one can run at a time, because each would delete the machines of the other")
	}
	d.log.Warn("cannot lock the file with the SSH key; make sure that no other onejob process uses it",
		"error", err)
	return nil, nil
}

// release closes a file that lock returned, unless it is the one that stays locked.
func (d *Daemon) release(f *os.File) {
	if f != d.key {
		_ = f.Close()
	}
}

func sameFile(a, b *os.File) bool {
	first, err := a.Stat()
	if err != nil {
		return false
	}
	second, err := b.Stat()
	return err == nil && os.SameFile(first, second)
}
