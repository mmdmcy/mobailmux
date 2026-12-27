//go:build unix

package main

import (
	"os"
	"os/signal"
	"syscall"
)

func registerReloadSignal() (<-chan os.Signal, func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR1)
	return ch, func() { signal.Stop(ch) }
}

func reexecSelf(path string, args, env []string) error {
	return syscall.Exec(path, args, env)
}
