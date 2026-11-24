//go:build !exclude_local && windows

package local

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32DLL      = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32DLL.NewProc("LockFileEx")
	procUnlockFileEx = kernel32DLL.NewProc("UnlockFileEx")
	procMoveFileExW  = kernel32DLL.NewProc("MoveFileExW")
)

const (
	lockfileFailImmediately = uintptr(0x00000001)
	lockfileExclusiveLock   = uintptr(0x00000002)

	movefileReplaceExisting = uintptr(0x00000001)
	movefileWriteThrough    = uintptr(0x00000008)

	errSharingViolation = syscall.Errno(32)
	errLockViolation    = syscall.Errno(33)
	errAccessDenied     = syscall.Errno(5)
)

var errLockBusy = errors.New("local storage: lock busy")

func isTransientWinErr(err error) bool {
	return errors.Is(err, errSharingViolation) || errors.Is(err, errAccessDenied)
}

func osAcquireFileLock(ctx context.Context, lockPath string, exclusive bool, tryOnly bool) (*os.File, error) {
	flags := lockfileFailImmediately
	if exclusive {
		flags |= lockfileExclusiveLock
	}

	backoff := 50 * time.Microsecond
	const maxBackoff = 5 * time.Millisecond

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			if isTransientWinErr(err) {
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

		var ov syscall.Overlapped
		r1, _, callErr := procLockFileEx.Call(
			uintptr(f.Fd()),
			flags,
			0,
			1,
			0,
			uintptr(unsafe.Pointer(&ov)),
		)
		if r1 != 0 {
			return f, nil
		}

		_ = f.Close()

		if errors.Is(callErr, errLockViolation) || isTransientWinErr(callErr) {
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

		return nil, callErr
	}
}

func osReleaseFileLock(f *os.File) error {
	if f == nil {
		return nil
	}
	var ov syscall.Overlapped
	r1, _, callErr := procUnlockFileEx.Call(
		uintptr(f.Fd()),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ov)),
	)
	closeErr := f.Close()
	if r1 == 0 {
		return callErr
	}
	return closeErr
}

func osDurableRename(src, dst string) error {
	srcPtr, err := syscall.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	dstPtr, err := syscall.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}

	delay := 2 * time.Millisecond
	for attempt := 0; attempt < 6; attempt++ {
		r1, _, callErr := procMoveFileExW.Call(
			uintptr(unsafe.Pointer(srcPtr)),
			uintptr(unsafe.Pointer(dstPtr)),
			movefileReplaceExisting|movefileWriteThrough,
		)
		if r1 != 0 {
			return nil
		}
		if !isTransientWinErr(callErr) || attempt == 5 {
			return callErr
		}
		time.Sleep(delay)
		delay *= 2
	}
	return nil
}

func osSyncDir(dir string) error {
	// FlushFileBuffers on a directory handle fails with ERROR_ACCESS_DENIED on Windows;
	// MOVEFILE_WRITE_THROUGH in osDurableRename flushes the directory rename metadata.
	return nil
}

func osRemove(path string) error {
	delay := 2 * time.Millisecond
	for attempt := 0; attempt < 6; attempt++ {
		err := os.Remove(path)
		if err == nil || os.IsNotExist(err) {
			return err
		}
		if !isTransientWinErr(err) || attempt == 5 {
			return err
		}
		time.Sleep(delay)
		delay *= 2
	}
	return nil
}
