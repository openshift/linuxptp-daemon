package dpll

import (
	"context"
	"io"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	"github.com/mdlayher/genetlink"
	"github.com/mdlayher/netlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type notificationSocket struct {
	closed, failed, release chan struct{}
}

func (s *notificationSocket) Close() error {
	close(s.closed)
	return nil
}

func (*notificationSocket) Send(netlink.Message) error           { return io.ErrUnexpectedEOF }
func (*notificationSocket) SendMessages([]netlink.Message) error { return io.ErrUnexpectedEOF }

func (s *notificationSocket) Receive() ([]netlink.Message, error) {
	select {
	case <-s.failed:
		return nil, io.ErrUnexpectedEOF
	case <-s.closed:
		<-s.release
		return nil, syscall.EBADF
	}
}

func TestDpllNetlinkRedialsOnlyWhileActive(t *testing.T) {
	for _, reason := range []string{"stop", "generation canceled", "receive failure"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				d := &DpllConfig{stopCh: make(chan struct{}), processConfig: config.ProcessConfig{
					ProfileGeneration: &event.ProfileGeneration{GenerationID: 1, Context: ctx},
				}}
				socket := &notificationSocket{closed: make(chan struct{}), failed: make(chan struct{}), release: make(chan struct{})}
				c := genetlink.NewConn(netlink.NewConn(socket, 0))
				redial := make(chan bool, 1)
				go func() { redial <- d.monitorNetlinkConn(ctx, c) }()
				synctest.Wait()
				switch reason {
				case "stop":
					close(d.stopCh)
				case "generation canceled":
					cancel()
				case "receive failure":
					close(socket.failed)
				}
				synctest.Wait()
				if reason != "receive failure" {
					// Even a quiet socket is closed, but do not return before the listener exits.
					assert.Empty(t, redial)
				}
				close(socket.release)
				require.Equal(t, reason == "receive failure", <-redial)
				select {
				case <-socket.closed:
				default:
					t.Fatal("monitor did not close the socket")
				}
			})
		})
	}
}

func waitDpllState(t *testing.T, d *DpllConfig, want process.State) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if d.State() == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for state %v, got %v", want, d.State())
}

func waitDpllStatus(t *testing.T, ch <-chan event.Event, want int64) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ps, ok := ev.Data.(*event.ProcessStatusData); ok && ps.Status == want {
				return
			}
		case <-deadline:
			t.Fatalf("timeout waiting for PROCESS_STATUS %d", want)
		}
	}
}

func TestDpllMarkDeadPreservesActiveProcess(t *testing.T) {
	for _, state := range []process.State{process.Created, process.Starting, process.Stopped, process.Dead, process.Running, process.Stopping} {
		d := &DpllConfig{processState: state}
		d.MarkDead()
		want := process.Dead
		if state == process.Running || state == process.Stopping {
			want = state
		}
		require.Equal(t, want, d.State())
	}
}

func TestDpllStartGates(t *testing.T) {
	d := NewDpll(1, 10, 2, 5, "ens01", []event.EventSource{event.GNSS}, MOCK, map[string]map[string]string{}, 0, 0, 0, config.ProcessConfig{}, &ptpv1.PtpProfile{})
	d.processState = process.Starting
	require.NoError(t, d.Start(context.Background()))
	assert.Equal(t, process.Starting, d.State())

	d.processState = process.Running
	require.NoError(t, d.Start(context.Background()))
	assert.Equal(t, process.Running, d.State())

	d.processState = process.Stopping
	err := d.Start(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is stopping")
}

func TestDpllStartStopRestart(t *testing.T) {
	ch := make(chan event.Event, 8)
	restarts := 0
	d := NewDpll(1, 10, 2, 5, "ens01", []event.EventSource{event.GNSS}, MOCK, map[string]map[string]string{}, 0, 0, 0, config.ProcessConfig{
		ClockType:    event.GM,
		ConfigName:   "test",
		EventChannel: ch,
	}, &ptpv1.PtpProfile{}, WithRestartCallback(func() { restarts++ }))

	require.NoError(t, d.Start(context.Background()))
	waitDpllState(t, d, process.Running)
	waitDpllStatus(t, ch, 1)
	require.Zero(t, restarts)

	firstStopCh := d.stopCh
	require.NoError(t, d.Stop())
	waitDpllState(t, d, process.Stopped)
	waitDpllStatus(t, ch, 0)

	require.NoError(t, d.Stop())
	assert.Equal(t, process.Stopped, d.State())

	require.NoError(t, d.Start(context.Background()))
	waitDpllState(t, d, process.Running)
	waitDpllStatus(t, ch, 1)
	require.Zero(t, restarts, "an intentional stop/start is not a crash recovery")
	assert.NotEqual(t, firstStopCh, d.stopCh)
	select {
	case <-d.stopCh:
		t.Fatal("stopCh should be open after Start")
	default:
	}

	require.NoError(t, d.Stop())
	waitDpllState(t, d, process.Stopped)
}

func TestDpllCountsOnlySuccessfulMonitorRecovery(t *testing.T) {
	ch := make(chan event.Event, 8)
	restarts := 0
	d := NewDpll(1, 10, 2, 5, "ens01", []event.EventSource{event.GNSS}, MOCK, nil, 0, 0, 0,
		config.ProcessConfig{ClockType: event.GM, ConfigName: "test", EventChannel: ch},
		&ptpv1.PtpProfile{}, WithRestartCallback(func() { restarts++ }))
	t.Cleanup(func() { _ = d.Stop() })

	d.apiType = NONE
	require.NoError(t, d.Start(t.Context()))
	waitDpllStatus(t, ch, 0)
	assert.Zero(t, restarts)
	assert.Equal(t, process.Dead, d.State())
	d.Wait()

	d.apiType = MOCK
	require.NoError(t, d.Start(t.Context()))
	waitDpllStatus(t, ch, 1)
	assert.Zero(t, restarts, "the first successful subscription does not count")

	close(d.stopCh) // The mock monitor exits without a request from Stop.
	d.Wait()
	waitDpllStatus(t, ch, 0)
	require.Equal(t, process.Dead, d.State())
	require.NoError(t, d.Start(t.Context()))
	waitDpllStatus(t, ch, 1)
	assert.Equal(t, 1, restarts)

	d.monitorStarted()
	assert.Equal(t, 1, restarts, "redial in the same monitor run does not count")
	assert.Empty(t, ch)

	close(d.stopCh) // The mock monitor exits without a request from Stop.
	d.Wait()
	waitDpllStatus(t, ch, 0)
	require.Equal(t, process.Dead, d.State())
	require.NoError(t, d.Stop())
	require.NoError(t, d.Start(t.Context()))
	waitDpllStatus(t, ch, 1)
	assert.Equal(t, 1, restarts, "stop after a crash makes the next start intentional")
}

func TestDpllStopCreatedNoop(t *testing.T) {
	d := NewDpll(1, 10, 2, 5, "ens01", []event.EventSource{event.GNSS}, MOCK, map[string]map[string]string{}, 0, 0, 0, config.ProcessConfig{}, &ptpv1.PtpProfile{})
	require.NoError(t, d.Stop())
	assert.Equal(t, process.Created, d.State())
}

func TestDpllRetirementWaitsForNotificationWork(t *testing.T) {
	t.Run("external Stop first", func(t *testing.T) { testDpllRetirementWait(t, false) })
	t.Run("monitor requests stop first", func(t *testing.T) { testDpllRetirementWait(t, true) })
}

func testDpllRetirementWait(t *testing.T, monitorFirst bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		events := make(chan event.Event, 2)
		generation := &event.ProfileGeneration{GenerationID: 5, Context: ctx}
		d := NewDpll(1, 10, 2, 5, "ens01", []event.EventSource{event.GNSS}, MOCK, nil, 0, 0, 0,
			config.ProcessConfig{ProfileGeneration: generation, EventChannel: events}, &ptpv1.PtpProfile{})
		require.NoError(t, d.Start(ctx))
		require.Equal(t, generation.ID(), (<-events).ProfileGenerationID)
		release := make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		d.workers.Go(func() { <-release })
		cancel()
		if monitorFirst {
			require.True(t, d.requestStop())
		}
		stopped := make(chan error, 1)
		go func() { stopped <- d.Stop() }()
		<-d.stopCh
		synctest.Wait()
		if monitorFirst {
			require.Len(t, stopped, 1, "Stop should return when shutdown is already in progress")
			require.NoError(t, <-stopped)
			joined := make(chan bool, 1)
			go func() { d.Wait(); joined <- true }()
			synctest.Wait()
			require.Empty(t, joined, "Wait must join pending notification work")
			finish()
			<-joined
			return
		}
		select {
		case err := <-stopped:
			t.Fatalf("Stop returned before notification work: %v", err)
		default:
		}
		finish()
		require.NoError(t, <-stopped)
	})
}
