//go:build !windows

package main

import (
	"os/signal"
	"syscall"
)

// allowBackgroundStdin makes reading the terminal from a background job fail
// instead of stopping asynk.
func allowBackgroundStdin() { signal.Ignore(syscall.SIGTTIN) }
