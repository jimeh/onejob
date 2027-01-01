package daemon

import (
	"errors"
	"os"
	"syscall"
)

// lock keeps a second process with the same SSH key from starting, because it would
// delete the machines of the first one. The system releases the lock when the process
// ends, however that happens.
//
// It is only a guard against an accident, so nothing but another process that has it
// is an error.
func (d *Daemon) lock() (unlock func(), err error) {
	f, err := os.Open(d.keyFile)
	if err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	switch {
	case errors.Is(err, syscall.EWOULDBLOCK):
		_ = f.Close()
		return nil, errors.New("another onejob process runs with the same SSH key; " +
			"only one can run at a time, because each would delete the machines of the other")
	case err != nil:
		d.log.Warn("cannot lock the file with the SSH key; make sure that no other onejob process uses it",
			"error", err)
	}
	return func() { _ = f.Close() }, nil // It is fine if there is no file.
}
