// Package utils provides utility functions for the linuxptp daemon.
package utils

import (
	"errors"
	"os"
	"syscall"
	"time"

	"github.com/golang/glog"
	expect "github.com/google/goexpect"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SpawnExpect makes completion observable even after the exit result is read.
func SpawnExpect(command string, timeout time.Duration) (*expect.GExpect, <-chan error, error) {
	exp, result, err := expect.Spawn(command, timeout, expect.SendTimeout(2*time.Second))
	if err != nil {
		return nil, nil, err
	}
	return exp, ExpectCompletion(result), nil
}

// ExpectCompletion closes after goexpect returns its single exit result.
func ExpectCompletion(result <-chan error) <-chan error {
	if result == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() {
		done <- <-result
		close(done)
	}()
	return done
}

// CloseExpect stops the expect session and waits for completion.
func CloseExpect(exp *expect.GExpect, r <-chan error) {
	if exp == nil || r == nil {
		return
	}
	if err := exp.SendSignal(syscall.SIGTERM); status.Code(err) == codes.Unimplemented {
		_ = exp.Close()
	} else if !errors.Is(err, os.ErrProcessDone) {
		if err != nil {
			glog.Errorf("Failed to send SIGTERM to PMC: %v", err)
		}
		defer KillAfterGrace("PMC", func() error { return exp.SendSignal(syscall.SIGKILL) }).Stop()
	}
	<-r
}
