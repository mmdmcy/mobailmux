//go:build !unix

package main

import (
	"errors"
	"os"
)

func registerReloadSignal() (<-chan os.Signal, func()) {
	return nil, func() {}
}

func reexecSelf(path string, args, env []string) error {
	return errors.New("in-place reload is not supported on this platform")
}
