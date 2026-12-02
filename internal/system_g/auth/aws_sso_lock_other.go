//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !windows

package auth

import (
	"context"
	"os"
)

func lockSSOFile(context.Context, *os.File) error {
	return errSSOCache
}

func makeSSOCacheDir(path string) error { return os.Mkdir(path, 0700) }
