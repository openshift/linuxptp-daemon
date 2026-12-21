package daemon

import (
	"context"
	"net"
	"os/exec"
	"syscall"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
)

type process interface {
	Name() string
	Stopped() bool
	CmdStop()
	CmdInit()
	ProcessStatus(c net.Conn, status int64)
	CmdRun(stdToSocket bool)
	MonitorProcess(p config.ProcessConfig)
	ExitCh() chan struct{}
}

func profileCommand(ctx context.Context, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

func waitContext(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return ctx.Err() == nil
	}
}
