//go:build !exclude_local && unix

package local

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"
)

var errLockBusy = errors.New("local storage: lock busy")

func osAcquireFileLock(ctx context.Context, lockPath string, exclusive bool, tryOnly bool) (*os.File, error) {
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}

	backoff := 50 * time.Microsecond
	const maxBackoff = 5 * time.Millisecond

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}

		err = syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		if err == nil {
			fi1, err1 := f.Stat()
			fi2, err2 := os.Stat(lockPath)
			if err1 == nil && err2 == nil && os.SameFile(fi1, fi2) {
				return f, nil
			}
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
			continue
		}

		_ = f.Close()

		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			if tryOnly {
				return nil, errLockBusy
			}
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
			if backoff < maxBackoff {
				backoff *= 2
				if backoff > maxBackoff {
					backoff = maxBackoff
				}
			}
			continue
		}

		return nil, err
	}
}

func osReleaseFileLock(f *os.File) error {
	if f == nil {
		return nil
	}
	err1 := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	err2 := f.Close()
	if err1 != nil {
		return err1
	}
	return err2
}

func osDurableRename(src, dst string) error {
	return os.Rename(src, dst)
}

func osSyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func osRemove(path string) error {
	return os.Remove(path)
}
