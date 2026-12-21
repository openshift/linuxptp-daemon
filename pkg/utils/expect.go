// Package utils provides utility functions for the linuxptp daemon.
package utils

import (
	"syscall"
	"time"

	expect "github.com/google/goexpect"
)

const (
	sigTimeout = 500 * time.Millisecond
)

// CloseExpect gracefully closes a GExpect instance by sending SIGTERM and waiting for completion.
func CloseExpect(exp *expect.GExpect, r <-chan error) {
	if exp == nil || r == nil {
		return
	}
	if err := exp.SendSignal(syscall.SIGTERM); err != nil {
		_ = exp.Close()
	}
	select {
	case <-r:
	case <-time.After(sigTimeout):
		_ = exp.SendSignal(syscall.SIGKILL)
		<-r
	}
}

// ExpectCompletion remains observable after a monitor reads the single goexpect exit result.
func ExpectCompletion(result <-chan error) <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- <-result
		close(done)
	}()
	return done
}
