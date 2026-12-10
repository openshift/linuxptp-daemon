package daemon

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/hardwareconfig"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/network"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/plugin"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	"github.com/stretchr/testify/require"
)

func testProfileDaemon(t *testing.T, stop <-chan struct{}) *Daemon {
	t.Helper()
	previous := configPrefix
	configPrefix = t.TempDir()
	t.Cleanup(func() { configPrefix = previous })
	resolver := network.NewInterfaceResolver()
	return &Daemon{
		readyTracker: &ReadyTracker{}, ptpUpdate: &LinuxPTPConfUpdate{UpdateCh: make(chan bool, 1)},
		interfaceResolver: resolver, hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", resolver),
		hwconfigs: &[]ptpv1.HwConfig{}, stopCh: stop,
	}
}

func TestProfileRetirementTimeoutKeepsResourcesOwned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dn := testProfileDaemon(t, nil)
		oldFile := filepath.Join(configPrefix, "ptp4l.0.config")
		require.NoError(t, os.WriteFile(oldFile, []byte("old"), 0o600))
		old, err := dn.newProfileGeneration()
		require.NoError(t, err)
		dn.readyTracker.setProcessManager(old)
		old.process = []*ptpProcess{{name: ptp4lProcessName, hasCollectedMetrics: true}}
		dn.readyTracker.setConfig(true)
		started, release := make(chan struct{}), make(chan struct{})
		releaseWork := sync.OnceFunc(func() { close(release) })
		defer releaseWork()
		require.True(t, old.startWork(func() { close(started); <-release }))
		<-started

		require.ErrorContains(t, dn.applyNodePTPProfiles(), "timed out retiring PTP profile")
		require.Same(t, old, dn.processManager)
		require.FileExists(t, oldFile)
		ready, _ := dn.readyTracker.Ready()
		require.False(t, ready)
		require.False(t, old.startWork(func() { t.Error("retired work ran") }))

		require.ErrorContains(t, dn.UpdateHardwareConfig(nil), "timed out retiring PTP profile")
		require.False(t, dn.hardwareConfigManager.HasReadyHardwareConfigs())
		require.ErrorContains(t, dn.applyNodePTPProfiles(), "HardwareConfig update succeeds")
		releaseWork()
		require.NoError(t, dn.UpdateHardwareConfig(nil))
		require.True(t, dn.hardwareConfigManager.HasReadyHardwareConfigs())
		require.NoError(t, dn.applyNodePTPProfiles())
		defer dn.shutdown()
		require.NoFileExists(t, oldFile)
	})
}

func TestProfileGenerationOwnsEventQueueAndReplay(t *testing.T) {
	dn := testProfileDaemon(t, nil)
	require.NoError(t, dn.applyNodePTPProfiles())
	old := dn.processManager
	require.NoError(t, dn.applyNodePTPProfiles())
	t.Cleanup(dn.shutdown)
	current := dn.processManager
	require.NotSame(t, old.ptpEventHandler, current.ptpEventHandler)
	old.liveGate.Open()
	select {
	case <-current.liveGate.c:
		t.Fatal("opening the retired gate opened its replacement")
	default:
	}
	old.eventChannel <- event.Event{CfgName: "ptp4l.0.config", Reset: true}
	require.Len(t, old.eventChannel, 1, "retired queue has no consumer")
	require.Empty(t, current.eventChannel)

	w := httptest.NewRecorder()
	metricHandler{tracker: dn.readyTracker}.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emit-logs", nil))
	require.Equal(t, http.StatusNoContent, w.Code)
	select {
	case <-current.liveGate.c:
	default:
		t.Fatal("not-ready CEP request did not open the current gate")
	}
}

func TestProfileRetirementReapsChildBeforeReplacing(t *testing.T) {
	dn := testProfileDaemon(t, nil)
	old, err := dn.newProfileGeneration()
	require.NoError(t, err)
	t.Cleanup(dn.shutdown)
	p := &ptpProcess{name: ptp4lProcessName, cmd: exec.Command("sleep", "60"), stopped: true, generation: old}
	old.process = []*ptpProcess{p}
	require.True(t, p.cmdStart(false, &dn.pluginManager))
	require.Eventually(t, func() bool {
		p.execMutex.Lock()
		defer p.execMutex.Unlock()
		return p.cmd.Process != nil
	}, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, dn.applyNodePTPProfiles())
	require.True(t, p.Stopped())
	require.NotNil(t, p.cmd.ProcessState, "child was reaped, not just signaled")
	require.False(t, p.cmdStart(false, &dn.pluginManager), "an old process cannot restart")
}

func TestProfileStartupCanceledByHardwareUpdateOrShutdown(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		name := "hardware update"
		if shutdown {
			name = "shutdown"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stop := make(chan struct{})
				dn := testProfileDaemon(t, stop)
				for _, name := range []string{"a", "b"} {
					opts := ""
					dn.ptpUpdate.NodeProfiles = append(dn.ptpUpdate.NodeProfiles, ptpv1.PtpProfile{
						Name: &name, PtpSettings: map[string]string{"clockType": TGM}, Ptp4lOpts: &opts,
					})
				}
				entered, release := make(chan struct{}), make(chan struct{})
				calls := make(chan string, 2)
				dn.pluginManager.Plugins = map[string]*plugin.Plugin{"test": {OnPTPConfigChange: func(_ *interface{}, profile *ptpv1.PtpProfile) error {
					calls <- *profile.Name
					if *profile.Name == "a" {
						close(entered)
						<-release
					}
					return nil
				}}}
				done := make(chan struct{})
				go func() { defer close(done); dn.Run() }()
				dn.ptpUpdate.UpdateCh <- true
				<-entered
				pm := dn.processManager
				updated := make(chan error, 1)
				if shutdown {
					close(stop)
				} else {
					go func() { updated <- dn.UpdateHardwareConfig(nil) }()
				}
				<-pm.ctx.Done()
				require.Empty(t, updated, "hardware publish must wait for the admitted hook")
				select {
				case <-done:
					t.Error("shutdown returned before the admitted hook")
				default:
				}
				close(release)
				if !shutdown {
					require.NoError(t, <-updated)
					close(stop)
				}
				<-done
				require.Len(t, calls, 1, "a canceled apply must not program another profile")
			})
		})
	}
}
