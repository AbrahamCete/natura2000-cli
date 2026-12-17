//go:build unix

package main

import (
	"os/signal"
	"syscall"
)

func initPipeSignals() {
	signal.Ignore(syscall.SIGPIPE)
}
