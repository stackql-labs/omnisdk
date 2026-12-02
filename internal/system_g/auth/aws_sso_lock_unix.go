//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package auth

import (
	"context"
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func lockSSOFile(ctx context.Context, file *os.File) error {
	for ctx.Err() == nil {
		err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			return errSSOCache
		}
		if err := waitSSOPoll(ctx, 25*time.Millisecond); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func makeSSOCacheDir(path string) error { return os.Mkdir(path, 0700) }
