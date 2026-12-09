package daemon_test

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	expect "github.com/google/goexpect"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/daemon"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/pmc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/protocol"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

const pmcSubscriptionReply = `	000000.fffe.000000-0 seq 1 RESPONSE MANAGEMENT SUBSCRIBE_EVENTS_NP
		duration               0
		NOTIFY_PORT_STATE      off
		NOTIFY_TIME_SYNC       off
		NOTIFY_PARENT_DATA_SET on
`
const pmcCMLDSReply = "\t\tNOTIFY_CMLDS           off\n"
const pmcSetSubscribeCommand = "SET SUBSCRIBE_EVENTS_NP duration -1 NOTIFY_PORT_STATE off NOTIFY_TIME_SYNC off NOTIFY_PARENT_DATA_SET on NOTIFY_CMLDS off\n"

type pmcSubscriptionResponder struct {
	expected     string
	output       io.Writer
	reply        string
	closeMonitor func() error
}

func (r pmcSubscriptionResponder) Write(command []byte) (int, error) {
	if string(command) != r.expected {
		return 0, fmt.Errorf("unexpected PMC command: %q", command)
	}
	if r.reply == "" {
		return len(command), r.closeMonitor()
	}
	_, err := io.WriteString(r.output, r.reply)
	return len(command), err
}

func (r pmcSubscriptionResponder) Close() error { return nil }

// testPMCMonitor provides mock getMonitor and a MockClient for PMCProcess tests.
type testPMCMonitor struct {
	t                *testing.T
	subscribeCommand string
	killMu           sync.Mutex
	killCh           chan struct{} // kill channel of the latest monitor, cleared when it exits
	pollCount        atomic.Int32
	pmc              *daemon.PMCProcess
	maxPolls         int32
	mock             *pmc.MockClient
}

//nolint:unparam
func newTestPMCMonitor(t *testing.T, maxPolls int32) *testPMCMonitor {
	m := &testPMCMonitor{
		t:                t,
		subscribeCommand: pmcSetSubscribeCommand,
		maxPolls:         maxPolls,
	}
	m.mock = &pmc.MockClient{
		ParentDSErr: fmt.Errorf("test: poll disabled"),
	}
	return m
}

func (m *testPMCMonitor) client() pmc.Client {
	return &countingPMCClient{MockClient: m.mock, monitor: m}
}

// killLatest terminates the most recently created monitor instance.
func (m *testPMCMonitor) killLatest() {
	m.killMu.Lock()
	defer m.killMu.Unlock()
	if m.killCh != nil {
		ch := m.killCh
		m.killCh = nil
		close(ch)
	}
}

func (m *testPMCMonitor) getMonitor(_ string) (*expect.GExpect, <-chan error, error) {
	return m.getMonitorWithReply(pmcSubscriptionReply + pmcCMLDSReply)
}

func (m *testPMCMonitor) getMonitorWithReply(reply string) (*expect.GExpect, <-chan error, error) {
	pr, pw := io.Pipe()

	alive := &atomic.Bool{}
	alive.Store(true)
	doneCh := make(chan struct{})
	closeMonitor := sync.OnceValue(func() error {
		alive.Store(false)
		close(doneCh)
		return pw.Close()
	})

	exp, errCh, err := expect.SpawnGeneric(&expect.GenOptions{
		In:  pmcSubscriptionResponder{expected: m.subscribeCommand, output: pw, reply: reply, closeMonitor: closeMonitor},
		Out: pr,
		Wait: func() error {
			<-doneCh
			return nil
		},
		Close: closeMonitor,
		Check: func() bool { return alive.Load() },
	}, 10*time.Minute, expect.CheckDuration(100*time.Millisecond))
	if err != nil {
		return nil, nil, err
	}

	kill := make(chan struct{})
	m.killMu.Lock()
	m.killCh = kill
	m.killMu.Unlock()
	go func() {
		defer func() {
			m.killMu.Lock()
			if m.killCh == kill {
				m.killCh = nil
			}
			m.killMu.Unlock()
		}()
		select {
		case <-kill:
			_ = exp.Close()
		case <-doneCh:
		}
	}()

	return exp, errCh, nil
}

// countingPMCClient wraps a MockClient and counts GetParentDS calls to detect runaway polling.
type countingPMCClient struct {
	*pmc.MockClient
	monitor *testPMCMonitor
}

func (c *countingPMCClient) GetParentDS(cfgName string) (protocol.ParentDataSet, error) {
	count := c.monitor.pollCount.Add(1)
	if count > c.monitor.maxPolls {
		c.monitor.t.Errorf("runaway detected: poll called %d times, orphaned expectWorker spinning", count)
		c.monitor.pmc.Stop()
	}
	return c.MockClient.GetParentDS(cfgName)
}

//nolint:unparam
func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.After(timeout)
	for !cond() {
		select {
		case <-deadline:
			t.Fatalf("timeout waiting for: %s", desc)
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestMonitorExitsViaCmdStop(t *testing.T) {
	mock := newTestPMCMonitor(t, 50)
	pmc.SetMock(mock.client())
	defer pmc.ResetMock()
	proc := daemon.NewTestPMCProcess("test.config", event.TBC, make(chan event.Event, 100), mock.getMonitor)
	mock.pmc = proc

	proc.Start(context.TODO())

	waitFor(t, 5*time.Second, "poll called at least once", func() bool {
		return mock.pollCount.Load() > 0
	})

	proc.Stop()

	waitFor(t, 5*time.Second, "process stopped", func() bool {
		return proc.Stopped()
	})
}

func TestMonitorNoOrphanAfterProcessDeath(t *testing.T) {
	mock := newTestPMCMonitor(t, 50)
	pmc.SetMock(mock.client())
	defer pmc.ResetMock()
	proc := daemon.NewTestPMCProcess("test.config", event.TBC, make(chan event.Event, 100), mock.getMonitor)
	mock.pmc = proc

	proc.Start(context.TODO())

	waitFor(t, 5*time.Second, "poll called at least once", func() bool {
		return mock.pollCount.Load() > 0
	})

	// Simulate process death
	mock.killLatest()

	// Wait for death to propagate through CloseExpect (~500ms) and monitor restart
	time.Sleep(2 * time.Second)

	countAfterKill := mock.pollCount.Load()

	// An orphaned expectWorker tight-looping would cause poll count to grow rapidly
	time.Sleep(1 * time.Second)
	countFinal := mock.pollCount.Load()

	// The restarted monitor may trigger a few polls, but an orphan would cause hundreds
	delta := countFinal - countAfterKill
	if delta > 5 {
		t.Errorf("expectWorker appears orphaned: poll count grew by %d after process death (from %d to %d)",
			delta, countAfterKill, countFinal)
	}

	proc.Stop()
	waitFor(t, 5*time.Second, "process stopped", func() bool {
		return proc.Stopped()
	})
}

func TestCmdStopIdempotent(t *testing.T) {
	mock := newTestPMCMonitor(t, 50)
	pmc.SetMock(mock.client())
	defer pmc.ResetMock()
	proc := daemon.NewTestPMCProcess("test.config", event.TBC, make(chan event.Event, 100), mock.getMonitor)
	mock.pmc = proc

	proc.Start(context.TODO())

	waitFor(t, 5*time.Second, "poll called at least once", func() bool {
		return mock.pollCount.Load() > 0
	})

	proc.Stop()
	proc.Stop()
	proc.Stop()

	waitFor(t, 5*time.Second, "process stopped", func() bool {
		return proc.Stopped()
	})
}

func TestPMCCountsOnlyConfirmedCrashRecovery(t *testing.T) {
	mock := newTestPMCMonitor(t, 50)
	pmc.SetMock(mock.client())
	t.Cleanup(pmc.ResetMock)

	events := make(chan event.Event, 8)
	attempt := 0
	proc := daemon.NewTestPMCProcess("ptp4l.pmc-restart-test.config", event.OC, events,
		func(cfgName string) (*expect.GExpect, <-chan error, error) {
			attempt++
			switch attempt {
			case 1:
				return nil, nil, fmt.Errorf("mock monitor initialization failed")
			case 2:
				// Older linuxptp does not report NOTIFY_CMLDS.
				return mock.getMonitorWithReply(pmcSubscriptionReply)
			case 3:
				return mock.getMonitorWithReply("")
			default:
				return mock.getMonitor(cfgName)
			}
		})
	mock.pmc = proc
	labels := []string{proc.Name(), daemon.NodeName, proc.ConfigName()}
	counter := daemon.ProcessRestartCount.WithLabelValues(labels...)
	t.Cleanup(func() {
		_ = proc.Stop()
		daemon.ProcessRestartCount.DeleteLabelValues(labels...)
	})

	waitStatus := func(want int64) {
		t.Helper()
		select {
		case ev := <-events:
			require.Equal(t, &event.ProcessStatusData{Status: want}, ev.Data)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for PMC status %d", want)
		}
	}
	start := func(want int64) {
		t.Helper()
		require.NoError(t, proc.Start(t.Context()))
		waitStatus(want)
	}

	start(daemon.PtpProcessDown)
	start(daemon.PtpProcessUp)
	require.Zero(t, testutil.ToFloat64(counter), "first confirmed subscription does not count")
	mock.killLatest()
	waitStatus(daemon.PtpProcessDown)
	start(daemon.PtpProcessDown)
	require.Zero(t, testutil.ToFloat64(counter), "exit before the subscription reply does not count")
	start(daemon.PtpProcessUp)
	require.Equal(t, float64(1), testutil.ToFloat64(counter))

	mock.killLatest()
	waitStatus(daemon.PtpProcessDown)
	require.NoError(t, proc.Stop())
	start(daemon.PtpProcessUp)
	require.Equal(t, float64(1), testutil.ToFloat64(counter), "stop after a crash makes the next start intentional")

	// A stop racing the exit must not count the next start either.
	mock.killLatest()
	stoppedErr := make(chan error, 1)
	go func() { stoppedErr <- proc.Stop() }()
	waitStatus(daemon.PtpProcessDown)
	require.NoError(t, <-stoppedErr)
	start(daemon.PtpProcessUp)
	require.Equal(t, float64(1), testutil.ToFloat64(counter), "stop concurrent with the exit is not a crash recovery")
}

func TestPMCConfirmsSubscriptionWithoutCMLDS(t *testing.T) {
	mock := newTestPMCMonitor(t, 50)
	mock.subscribeCommand = strings.Replace(pmcSetSubscribeCommand, "NOTIFY_CMLDS off", "NOTIFY_CMLDS on", 1)
	pmc.SetMock(mock.client())
	t.Cleanup(pmc.ResetMock)

	events := make(chan event.Event, 8)
	proc := daemon.NewTestPMCProcess("ptp4l.pmc-cmlds-test.config", event.OC, events,
		func(string) (*expect.GExpect, <-chan error, error) {
			return mock.getMonitorWithReply(pmcSubscriptionReply)
		}, true)
	mock.pmc = proc
	t.Cleanup(func() { _ = proc.Stop() })

	// CMLDS monitoring enabled against a ptp4l that does not report NOTIFY_CMLDS.
	require.NoError(t, proc.Start(t.Context()))
	waitPMCStatus(t, events, daemon.PtpProcessUp)
}

func waitPMCStatus(t *testing.T, events <-chan event.Event, want int64) {
	t.Helper()
	select {
	case ev := <-events:
		require.Equal(t, &event.ProcessStatusData{Status: want}, ev.Data)
	case <-time.After(6 * time.Second):
		t.Fatalf("timed out waiting for PMC status %d", want)
	}
}

func TestCmdStopThenStartRuns(t *testing.T) {
	mock := newTestPMCMonitor(t, 50)
	pmc.SetMock(mock.client())
	defer pmc.ResetMock()
	proc := daemon.NewTestPMCProcess("test.config", event.TBC, make(chan event.Event, 100), mock.getMonitor)
	mock.pmc = proc

	proc.Stop()

	if !proc.Stopped() {
		t.Error("expected process to be stopped after Stop")
	}

	if err := proc.Start(context.TODO()); err != nil {
		t.Fatalf("Start after Stop: %v", err)
	}

	waitFor(t, 5*time.Second, "poll called after Start from Stopped", func() bool {
		return mock.pollCount.Load() > 0
	})

	proc.Stop()
}
