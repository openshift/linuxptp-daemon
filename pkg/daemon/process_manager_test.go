package daemon

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/addons/generic"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clock"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clockmgr"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ipc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/pmc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

const (
	testETH0         = "eth0"
	testE810         = "e810"
	testPtp4l1Config = "ptp4l.1.config"
	clockTypeSetting = "clockType"
	testTs2phcConfig = "ts2phc.0.config"
	ntpfailover      = "ntpfailover"
)

type stubProcess struct {
	name      string
	cfgName   string
	clockType event.ClockType
	iface     string
	state     process.State
	starts    int
	startErr  error
	stops     int
	deps      []process.Process
	conds     map[process.Action]process.Condition
	profile   *ptpv1.PtpProfile
	mu        sync.RWMutex
}

func (s *stubProcess) Name() string {
	return s.name
}

func (s *stubProcess) ConfigName() string { return s.cfgName }
func (s *stubProcess) SyncInitialState()  {}
func (s *stubProcess) Start(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starts++
	if s.startErr != nil {
		return s.startErr
	}
	s.state = process.Running
	return nil
}
func (s *stubProcess) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stops++
	s.state = process.Stopped
	return nil
}
func (s *stubProcess) MarkDead() {
	process.MarkDead(&s.mu, &s.state)
}
func (s *stubProcess) Starts() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.starts
}
func (s *stubProcess) Stops() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.stops
}
func (s *stubProcess) Conditions() map[process.Action]process.Condition {
	return s.conds
}
func (s *stubProcess) State() process.State {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state
}
func (s *stubProcess) Profile() *ptpv1.PtpProfile { return s.profile }
func (s *stubProcess) ClockType() event.ClockType {
	if s.clockType == "" {
		return event.OC
	}
	return s.clockType
}
func (s *stubProcess) DependentProcesses() []process.Process {
	return s.deps
}
func (s *stubProcess) IFace() string { return s.iface }

func newStubProcess(p process.Process) *stubProcess {
	if p == nil {
		return nil
	}
	var deps []process.Process
	for _, d := range p.DependentProcesses() {
		deps = append(deps, newStubProcess(d))
	}
	return &stubProcess{
		name:    p.Name(),
		cfgName: p.ConfigName(),
		state:   p.State(),
		conds:   p.Conditions(),
		profile: p.Profile(),
		deps:    deps,
	}
}

func stringPtr(s string) *string { return utils.ToPtr(s) }

type ConditionsTester struct {
	dn           *Daemon
	pm           *ProcessManager
	cm           *clockmgr.ClockManager
	clks         map[string]*clock.Clock
	ctx          context.Context
	cancel       context.CancelFunc
	t            *testing.T
	clockBarrier chan struct{}
}

func NewCondiitonsTester(t *testing.T, clockType event.ClockType, cfgNames ...string) *ConditionsTester {
	t.Helper()

	origPrefix := configPrefix
	configPrefix = t.TempDir()
	t.Cleanup(func() { configPrefix = origPrefix })

	inbound := make(chan event.Event, 20)
	handler := make(chan event.Event, 20)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	c := &ConditionsTester{
		t:      t,
		ctx:    ctx,
		cancel: cancel,
		pm: &ProcessManager{
			eventsIn:  inbound,
			eventsOut: handler,
		},
		clks:         make(map[string]*clock.Clock),
		clockBarrier: make(chan struct{}, 1),
	}

	cm := clockmgr.Init("test-node", handler, nil, nil, nil, nil)
	pm := c.pm
	pm.clockMgr = cm
	pm.statsIn = cm.StatsUpdatesCh()
	dn := &Daemon{
		processManager: pm,
	}
	pm.daemon = dn
	c.dn = dn
	c.cm = cm

	for _, n := range cfgNames {
		var (
			clk clock.Clock
			err error
		)

		switch clockType {
		case event.GM:
			clk, err = clock.NewGM(n, cm.GetUtcOffset, &pmc.MockClient{})
			assert.NoError(t, err)
		case event.TBC:
			clk, err = clock.NewTBC(n, cm.GetUtcOffset, &pmc.MockClient{}, "ptp4.1.config")
			assert.NoError(t, err)
		case event.BC:
			clk, err = clock.NewBC(n, false, event.PtpClockThreshold{})
			assert.NoError(t, err)
		default:
			clk, err = clock.NewBC(n, true, event.PtpClockThreshold{})
			assert.NoError(t, err)
		}
		err = cm.AddClock(clk)
		assert.NoError(t, err)

		c.clks[n] = &clk
	}

	return c
}

func (c *ConditionsTester) Daemon() *Daemon {
	return c.dn
}

func (c *ConditionsTester) Env(runID int, profile *ptpv1.PtpProfile, clockType event.ClockType, oSClockConfigs *ProfileTopology) ptpProcessEnv {
	return ptpProcessEnv{
		runID:       runID,
		nodeProfile: profile,
		clockType:   clockType,
		dn:          c.dn,
		hasFailover: profile.Plugins != nil && profile.Plugins[ntpfailover] != nil,
		topology:    oSClockConfigs,
	}
}

func (c *ConditionsTester) AddProcess(p process.Process) *stubProcess {
	s, ok := p.(*stubProcess)
	if !ok {
		s = newStubProcess(p)
	}
	c.pm.process = append(c.pm.process, s)
	return s
}

func (c *ConditionsTester) StartPM() {
	c.pm.startEvents(c.ctx)
}

func (c *ConditionsTester) StartCM() {
	go func() {
		for {
			select {
			case ev, ok := <-c.pm.eventsOut:
				if !ok {
					return
				}
				c.cm.ProcessEvent(ev)
				if ev.Source == event.MONITORING && ev.CfgName == "source-test-barrier" {
					select {
					case c.clockBarrier <- struct{}{}:
					case <-c.ctx.Done():
						return
					}
				}
			case <-c.ctx.Done():
				return
			}
		}
	}()
}

func (c *ConditionsTester) Start() {
	c.StartPM()
	c.StartCM()
}

func (c *ConditionsTester) StartProcesses() {
	require.NoError(c.t, c.pm.StartProcesses(c.ctx))
}

func (c *ConditionsTester) sendEvent(ev event.Event) {
	c.pm.eventsIn <- ev
	time.Sleep(5 * time.Millisecond)
}

func (c *ConditionsTester) SendProcessStatus(source event.EventSource, cfgName string, status int64) {
	c.sendEvent(event.ProcessStatusEvent(source, cfgName, event.OC, "", status))
}

func (c *ConditionsTester) SendPluginEvent(plugin, eventName string) {
	c.sendEvent(event.PluginEvent(event.EventSource(plugin), eventName))
}

func (c *ConditionsTester) SendOffsetClock(source event.EventSource, _, cfgName string, state event.PTPState, offset int64) {
	ev := event.Event{
		Source:  source,
		CfgName: cfgName,
		IFace:   testETH0,
		Data: &event.OffsetData{
			State:  state,
			Offset: offset,
		},
	}
	c.sendEvent(ev)
}

func (c *ConditionsTester) SendOffset(source event.EventSource, cfgName string, state event.PTPState, offset int64) {
	c.SendOffsetClock(source, cfgName, cfgName, state, offset)
}

func (c *ConditionsTester) SendOffsetSamples(source event.EventSource, cfgName string, state event.PTPState, offset int64, count int) {
	for i := 0; i < count; i++ {
		c.SendOffset(source, cfgName, state, offset)
	}
}

// SendSourceSamples supplies raw TR observations, not averaged offset telemetry.
// Bare process-condition tests install the same default policy as a TR profile.
func (c *ConditionsTester) SendSourceSamples(cfgName, port string, offset float64, count int) {
	c.t.Helper()
	result, exists := c.cm.SourceQualification(cfgName)
	if !exists {
		policy, err := resolveSourceQualificationPolicy(&ptpv1.PtpProfile{PtpSettings: map[string]string{clockTypeSetting: TBC}})
		require.NoError(c.t, err)
		_, err = c.cm.ConfigureSourceQualification(cfgName, []string{port}, policy.config, nil)
		require.NoError(c.t, err)
		result, exists = c.cm.SourceQualification(cfgName)
		require.True(c.t, exists)
	}
	c.sendEvent(event.Event{Source: event.PTP4l, CfgName: cfgName, IFace: port, Data: &event.PTPSourceObservation{
		Generation: result.Generation, PortRole: utils.ToPtr(parserconstants.PortRoleSlave)}})
	for i := 0; i < count; i++ {
		c.sendEvent(event.Event{Source: event.PTP4l, CfgName: cfgName, IFace: port, Data: &event.PTPSourceObservation{
			Generation: result.Generation, ServoState: "s2", Offset: offset}})
	}
	// The test marker crosses both managers after the samples; its notification
	// means the clock has evaluated them rather than merely received them.
	select {
	case c.pm.eventsIn <- event.Event{Source: event.MONITORING, CfgName: "source-test-barrier", Data: &event.PTPSourceObservation{}}:
	case <-time.After(time.Second):
		c.t.Fatal("source barrier was not delivered")
	}
	select {
	case <-c.clockBarrier:
	case <-time.After(time.Second):
		c.t.Fatal("source observations were not evaluated by the clock")
	}
}

func (c *ConditionsTester) SendOffsetClockSamples(source event.EventSource, clockID, cfgName string, state event.PTPState, offset int64, count int) {
	for i := 0; i < count; i++ {
		c.SendOffsetClock(source, clockID, cfgName, state, offset)
	}
}

func applyProfilesWithStubProcesses(t *testing.T, ct *ConditionsTester, files ...string) ([]*stubProcess, []ptpv1.PtpProfile) {
	t.Helper()
	RegisterMetrics("test-node")

	profiles := make([]ptpv1.PtpProfile, len(files))
	for i, file := range files {
		profile, err := loadProfile("testdata/" + file)
		require.NoError(t, err)
		profile.PtpSettings["unitTest"] = t.TempDir()
		profiles[i] = *profile
	}

	dn := NewDaemonForTests(&ReadyTracker{}, ct.pm)
	dn.processManager.clockMgr = ct.cm
	dn.processManager.daemon = dn
	ct.dn = dn
	t.Cleanup(dn.cancel)

	topology, err := NewProfileTopology(profiles)
	require.NoError(t, err)
	controlledRunIDs := reconcileRelatedProfiles(profiles)
	for runID := range profiles {
		profile := &profiles[runID]
		if controlledID, ok := controlledRunIDs[*profile.Name]; ok {
			profile.PtpSettings["controlledId"] = strconv.Itoa(controlledID)
		}
		require.NoError(t, dn.applyNodePtpProfile(runID, profile, &topology))
	}

	realProcesses := ct.pm.process
	ct.pm.process = nil
	var processes []*stubProcess
	for _, p := range realProcesses {
		root := ct.AddProcess(p)
		collectStubProcesses(root, &processes, make(map[*stubProcess]bool))
	}
	return processes, profiles
}

func collectStubProcesses(p *stubProcess, out *[]*stubProcess, seen map[*stubProcess]bool) {
	if p == nil || seen[p] {
		return
	}
	seen[p] = true
	*out = append(*out, p)
	for _, dep := range p.deps {
		if stub, ok := dep.(*stubProcess); ok {
			collectStubProcesses(stub, out, seen)
		}
	}
}

func assertRejectedStartupOffsets(t *testing.T, ct *ConditionsTester, p *stubProcess, source event.EventSource, cfgName string) {
	t.Helper()
	ct.SendOffset(event.GPSD, cfgName, event.PTP_LOCKED, 0)
	ct.SendOffset(source, cfgName, event.PTP_FREERUN, 0)
	ct.SendOffset(source, cfgName, event.PTP_LOCKED, int64(1<<63-1))
	assert.Zero(t, p.Starts(), "%s started on wrong-source, unlocked, or out-of-range samples", p.Name())
}

func findStubProcess(processes []*stubProcess, name string) *stubProcess {
	for _, p := range processes {
		if p.Name() == name {
			return p
		}
	}
	return nil
}

func findStubProcessForProfile(processes []*stubProcess, name, profileName string) *stubProcess {
	for _, p := range processes {
		if p.Name() == name && p.Profile() != nil && p.Profile().Name != nil && *p.Profile().Name == profileName {
			return p
		}
	}
	return nil
}

func assertConstructedProcessesRunning(t *testing.T, processes []*stubProcess) {
	t.Helper()
	require.NotEmpty(t, processes, "profile must construct processes")
	assert.Eventually(t, func() bool {
		for _, p := range processes {
			if p.State() != process.Running {
				return false
			}
		}
		return true
	}, 2*time.Second, 10*time.Millisecond, "constructed process graph did not start")
	for _, p := range processes {
		assert.Equal(t, 1, p.Starts(), "%s should start exactly once", p.Name())
	}
}

func TestApplyNodePtpProfileStartupConditions(t *testing.T) {
	t.Run("T-GM", func(t *testing.T) {
		ct := NewCondiitonsTester(t, event.GM)
		processes, _ := applyProfilesWithStubProcesses(t, ct, "profile-tgm.yaml")
		ts2phc := findStubProcess(processes, event.Ts2PhcProcessName)
		phc2sys := findStubProcess(processes, event.Phc2SysProcessName)
		require.NotNil(t, ts2phc)
		require.NotNil(t, phc2sys)

		gpsd := findStubProcess(processes, event.GpsdProcessName)
		gpspipe := findStubProcess(processes, event.GpsPipeProcessName)
		require.NotNil(t, gpsd)
		require.NotNil(t, gpspipe)
		// Keep GPSD down until the test releases it; reconciliation can otherwise
		// see the stub running before the test sends any process-up events.
		gpsd.conds[process.ActionStart] = process.OnPluginEvent{EventName: "start test GPSD"}
		ct.StartProcesses()
		ct.StartCM()
		assert.Zero(t, ts2phc.Starts(), "T-GM ts2phc must wait for its constructed process-up condition")
		ct.SendPluginEvent("test", "start test GPSD")
		ct.SendProcessStatus(event.GPSD, gpsd.ConfigName(), PtpProcessUp)
		ct.SendProcessStatus(event.GPSPIPE, gpspipe.ConfigName(), PtpProcessUp)
		assert.Eventually(t, func() bool { return ts2phc.State() == process.Running }, 2*time.Second, 10*time.Millisecond)

		assertRejectedStartupOffsets(t, ct, phc2sys, event.TS2PHC, ts2phc.ConfigName())
		ct.SendOffsetSamples(event.TS2PHC, ts2phc.ConfigName(), event.PTP_LOCKED, 0, 5)
		assertConstructedProcessesRunning(t, processes)
	})

	t.Run("T-BC", func(t *testing.T) {
		ct := NewCondiitonsTester(t, event.TBC)
		processes, profiles := applyProfilesWithStubProcesses(t, ct, "profile-tbc-tt.yaml", "profile-tbc-tr.yaml")
		ttProfileName := *profiles[0].Name
		trProfileName := *profiles[1].Name
		phc2sys := findStubProcessForProfile(processes, event.Phc2SysProcessName, trProfileName)
		ts2phc := findStubProcessForProfile(processes, event.Ts2PhcProcessName, trProfileName)
		ptp4l := findStubProcessForProfile(processes, event.Ptp4lProcessName, trProfileName)
		require.NotNil(t, phc2sys)
		require.NotNil(t, ts2phc)
		require.NotNil(t, ptp4l)
		require.NotNil(t, findStubProcessForProfile(processes, event.Ptp4lProcessName, ttProfileName))

		ct.StartProcesses()
		ct.StartCM()
		assert.Zero(t, phc2sys.Starts())
		assert.Zero(t, ts2phc.Starts())
		for _, ptp4lProcess := range processes {
			if ptp4lProcess.Name() == event.Ptp4lProcessName {
				ct.SendProcessStatus(event.PTP4l, ptp4lProcess.ConfigName(), PtpProcessUp)
			}
		}

		assertRejectedStartupOffsets(t, ct, phc2sys, event.PTP4l, ptp4l.ConfigName())
		ct.SendSourceSamples(ptp4l.ConfigName(), "ens4f0", 0, 5)
		assert.Eventually(t, func() bool { return phc2sys.State() == process.Running }, 2*time.Second, 10*time.Millisecond)

		assertRejectedStartupOffsets(t, ct, ts2phc, event.PHC2SYS, ptp4l.ConfigName())
		ct.SendOffsetSamples(event.PTP4l, ptp4l.ConfigName(), event.PTP_LOCKED, 0, 5)
		ct.SendOffsetSamples(event.PHC2SYS, ptp4l.ConfigName(), event.PTP_LOCKED, 0, 5)
		assert.Zero(t, ts2phc.Starts(), "raw LOCKED must not bypass the OS-clock debounce")
		ct.SendOffsetSamples(event.PHC2SYS, ptp4l.ConfigName(), event.PTP_LOCKED, 0, defaultSysOffsetSamples-5)
		assertConstructedProcessesRunning(t, processes)
	})
}

func TestForwardEvents_HopsEvent(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	ct.pm.clockMgr = nil // Without a clock manager, retain channel forwarding.
	ct.StartPM()

	want := event.Event{
		Source:    event.PTP4l,
		CfgName:   ptp4lConfig,
		ClockType: event.OC,
		Reset:     true,
	}
	ct.sendEvent(want)

	select {
	case got := <-ct.pm.eventsOut:
		assert.Equal(t, want, got)
	case <-time.After(2 * time.Second):
		t.Fatal("did not receive hopped event on handlerChannel")
	}
}

func TestProcessManager_ConditionsWaitForEvaluatedOSClockState(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	ct.cm.ConfigureOSClockFilter(clock.OSClockFilterConfig{InSyncThreshold: 50, OutOfSyncThreshold: 100, Samples: 3})
	stateWaiter := ct.AddProcess(&stubProcess{
		name: "state-waiter", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
		},
	})
	ct.Start()
	for i := 1; i <= 3; i++ {
		ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_LOCKED, 10)
		if i < 3 {
			assert.Zero(t, stateWaiter.Starts(), "raw state must not satisfy state conditions")
		}
	}
	require.Eventually(t, func() bool { return stateWaiter.Starts() == 1 }, time.Second, time.Millisecond,
		"the settling sample itself must satisfy conditions, without waiting for another event")
}

func TestForwardEvents_CancelReturns(t *testing.T) {
	inbound := make(chan event.Event)
	handler := make(chan event.Event)
	pm := &ProcessManager{
		eventsIn:  inbound,
		eventsOut: handler,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		pm.processEvents(ctx)
		close(done)
	}()

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("forwardEvents did not return after cancel")
	}
}

func TestForwardEvents_ProcessStatusDownDeadRestarts(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	stub := ct.AddProcess(&stubProcess{name: string(event.PTP4l), cfgName: ptp4lConfig, state: process.Dead})
	ct.StartPM()

	ct.SendProcessStatus(event.PTP4l, ptp4lConfig, PtpProcessDown)

	assert.Zero(t, stub.Starts(), "process-down must wait for reconciliation")
	ct.pm.withActiveGeneration(ct.ctx, func() { ct.pm.reconcileWaiting(ct.ctx, true) })
	assert.Eventually(t, func() bool { return stub.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Len(t, ct.pm.eventsOut, 1, "process-down event must be forwarded")
}

func TestForwardEvents_Phc2sysDownEmitsOSClockFreerun(t *testing.T) {
	ct := NewCondiitonsTester(t, event.BC)
	cache := ipc.NewCache(20)
	ct.cm = clockmgr.Init("test-node", ct.pm.eventsOut, nil, nil, nil, cache)
	ct.pm.clockMgr = ct.cm
	ct.pm.statsIn = ct.cm.StatsUpdatesCh()
	const cfg = "phc2sys.0.config"
	stub := ct.AddProcess(&stubProcess{name: event.Phc2SysProcessName, cfgName: cfg, state: process.Dead})
	ct.Start()
	ct.pm.eventsIn <- event.Event{Source: event.PHC2SYS, CfgName: cfg, IFace: "CLOCK_REALTIME", Data: &event.OffsetData{State: event.PTP_LOCKED, Offset: 10}}
	select {
	case msg := <-cache.Out():
		require.Equal(t, ipc.TypeOSClockState, msg.Type)
		require.Equal(t, ipc.StateLocked, msg.Values.(ipc.StateValue).State)
	case <-time.After(time.Second):
		t.Fatal("OS clock did not become LOCKED")
	}

	ct.SendProcessStatus(event.PHC2SYS, cfg, PtpProcessDown)

	select {
	case msg := <-cache.Out():
		require.Equal(t, ipc.TypeOSClockState, msg.Type)
		require.Equal(t, ipc.StateFreerun, msg.Values.(ipc.StateValue).State)
	case <-time.After(time.Second):
		t.Fatal("phc2sys down did not emit OS clock FREERUN")
	}
	assert.Zero(t, stub.Starts(), "process-down must wait for reconciliation")
	ct.pm.withActiveGeneration(ct.ctx, func() { ct.pm.reconcileWaiting(ct.ctx, true) })
	assert.Eventually(t, func() bool { return stub.Starts() == 1 }, time.Second, time.Millisecond)
}

func TestProcessStatusEventsUpdateMetrics(t *testing.T) {
	const configName = "phc2sys.999.config"
	ct := NewCondiitonsTester(t, event.BC)
	ct.AddProcess(&stubProcess{name: event.Phc2SysProcessName, cfgName: configName, state: process.Running})
	ct.StartPM()

	status := ProcessStatus.WithLabelValues(event.Phc2SysProcessName, NodeName, configName)
	restarts := ProcessRestartCount.WithLabelValues(event.Phc2SysProcessName, NodeName, configName)
	t.Cleanup(func() {
		ProcessStatus.DeleteLabelValues(event.Phc2SysProcessName, NodeName, configName)
		ProcessRestartCount.DeleteLabelValues(event.Phc2SysProcessName, NodeName, configName)
	})

	ct.SendProcessStatus(event.PHC2SYS, configName, PtpProcessUp)
	require.Eventually(t, func() bool { return testutil.ToFloat64(status) == 1 }, time.Second, time.Millisecond)
	assert.Equal(t, float64(1), testutil.ToFloat64(restarts))

	ct.SendProcessStatus(event.PHC2SYS, configName, PtpProcessDown)
	require.Eventually(t, func() bool { return testutil.ToFloat64(status) == 0 }, time.Second, time.Millisecond)
	assert.Equal(t, float64(1), testutil.ToFloat64(restarts))
}

func TestStopAllProcessesRemovesStatusMetrics(t *testing.T) {
	const ptpConfig = "ptp4l.999.config"
	parent := &ptpProcess{
		ExecProcess: ExecProcess{
			name: event.Ptp4lProcessName, configName: ptpConfig, messageTag: "[ptp4l.999.config:{level}]",
		},
		depProcess: []process.Process{&PMCProcess{configFileName: ptpConfig}},
	}
	chronyd := &chronydProcess{ptpProcess: &ptpProcess{ExecProcess: ExecProcess{
		name: event.ChronydProcessName, configName: "chronyd.999.config", messageTag: "[chronyd.999.config:{level}]",
	}}}
	pm := &ProcessManager{process: []process.Process{parent, chronyd}}

	for _, p := range pm.process {
		name, cfg := p.Name(), p.ConfigName()
		t.Cleanup(func() {
			ProcessStatus.DeleteLabelValues(name, NodeName, cfg)
			ProcessRestartCount.DeleteLabelValues(name, NodeName, cfg)
		})
		for _, d := range p.DependentProcesses() {
			depName, depCfg := d.Name(), d.ConfigName()
			t.Cleanup(func() {
				ProcessStatus.DeleteLabelValues(depName, NodeName, depCfg)
				ProcessRestartCount.DeleteLabelValues(depName, NodeName, depCfg)
			})
		}
		pm.dispatchEvent(context.Background(), event.ProcessStatusEvent(event.EventSource(name), cfg, event.OC, "", PtpProcessUp))
		require.Equal(t, float64(PtpProcessUp), testutil.ToFloat64(ProcessStatus.WithLabelValues(name, NodeName, cfg)), "%s[%s]", name, cfg)
		require.Equal(t, float64(1), testutil.ToFloat64(ProcessRestartCount.WithLabelValues(name, NodeName, cfg)), "%s[%s]", name, cfg)
	}
	pmc := parent.depProcess[0]
	pm.dispatchEvent(context.Background(), event.ProcessStatusEvent(event.PMC, pmc.ConfigName(), event.OC, "", PtpProcessUp))
	require.Equal(t, float64(PtpProcessUp), testutil.ToFloat64(ProcessStatus.WithLabelValues(event.PMCProcessName, NodeName, ptpConfig)))
	require.Equal(t, float64(1), testutil.ToFloat64(ProcessRestartCount.WithLabelValues(event.PMCProcessName, NodeName, ptpConfig)))

	pm.stopAllProcesses()

	for _, p := range pm.process {
		name, cfg := p.Name(), p.ConfigName()
		assert.False(t, ProcessStatus.DeleteLabelValues(name, NodeName, cfg), "%s[%s] status gauge should be gone", name, cfg)
		assert.False(t, ProcessRestartCount.DeleteLabelValues(name, NodeName, cfg), "%s[%s] restart count should be gone", name, cfg)
	}
	assert.False(t, ProcessStatus.DeleteLabelValues(event.PMCProcessName, NodeName, ptpConfig), "pmc status gauge should be gone")
	assert.False(t, ProcessRestartCount.DeleteLabelValues(event.PMCProcessName, NodeName, ptpConfig), "pmc restart count should be gone")
}

func TestForwardEvents_ProcessStatusDownStoppedNoRestart(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	stub := ct.AddProcess(&stubProcess{name: string(event.PTP4l), state: process.Stopped})
	ct.StartPM()

	ct.SendProcessStatus(event.PTP4l, ptp4lConfig, PtpProcessDown)

	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 0, stub.starts)
	require.Len(t, ct.pm.eventsOut, 1, "process-down event must be forwarded")
}

func TestForwardEvents_ProcessStatusDownRestartsDep(t *testing.T) {
	ct := NewCondiitonsTester(t, event.GM, testTs2phcConfig)
	dep := &stubProcess{name: string(event.GPSD), cfgName: testTs2phcConfig, state: process.Dead}
	parent := ct.AddProcess(&stubProcess{name: string(event.TS2PHC), cfgName: testTs2phcConfig, state: process.Running, deps: []process.Process{dep}})
	ct.StartPM()

	ct.SendProcessStatus(event.GPSD, testTs2phcConfig, PtpProcessDown)

	assert.Zero(t, dep.Starts(), "process-down must wait for reconciliation")
	ct.pm.withActiveGeneration(ct.ctx, func() { ct.pm.reconcileWaiting(ct.ctx, true) })
	assert.Eventually(t, func() bool { return dep.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, 0, parent.starts)
	require.Len(t, ct.pm.eventsOut, 1, "process-down event must be forwarded")
}

func TestStartProcesses_MissingConditionStartsImmediately(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	dep := &stubProcess{name: "gpspipe"}
	parent := ct.AddProcess(&stubProcess{name: "ts2phc", deps: []process.Process{dep}})

	ct.StartProcesses()

	assert.Equal(t, 1, dep.starts)
	assert.Equal(t, 1, parent.starts)
}

// TestStartProcessesRejectsStoppedEventLoop also covers an empty initial batch.
func TestStartProcessesRejectsStoppedEventLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		in := make(chan event.Event)
		close(in)
		pm := &ProcessManager{eventsIn: in}
		pm.startEvents(ctx)
		<-pm.eventsDone
		require.ErrorContains(t, pm.StartProcesses(ctx), "process event loop exited")
	})
}

func TestStartProcesses_ContinuesAfterStartFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		first := &stubProcess{name: event.Ptp4lProcessName, cfgName: ptp4lConfig, startErr: errors.New("first start failure")}
		second := &stubProcess{name: event.Ptp4lProcessName, cfgName: testPtp4l1Config, startErr: errors.New("second start failure")}
		healthy := &stubProcess{name: event.Phc2SysProcessName}
		delayed := &stubProcess{name: event.Ts2PhcProcessName, conds: map[process.Action]process.Condition{process.ActionStart: process.Never{}}}
		pm := &ProcessManager{process: []process.Process{first, second, healthy, delayed}}

		require.NoError(t, pm.StartProcesses(ctx))
		assert.Equal(t, 1, first.Starts())
		assert.Equal(t, 1, second.Starts())
		assert.Equal(t, process.Dead, first.State())
		assert.Equal(t, process.Dead, second.State())
		assert.Equal(t, 1, healthy.Starts())
		assert.Zero(t, delayed.Starts())
	})
}

type blockedSyncProcess struct {
	stubProcess
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

// SyncInitialState simulates a hardware read that blocks until the test releases it.
func (p *blockedSyncProcess) SyncInitialState() {
	p.once.Do(func() {
		close(p.entered)
		<-p.release
	})
}

// TestSlowStartupBuffersSourceRoles until the initial batch completes.
func TestSlowStartupBuffersSourceRoles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := &stubProcess{name: event.Ptp4lProcessName, cfgName: ptp4lConfig}
		blocker := &blockedSyncProcess{stubProcess: stubProcess{name: event.DpllProcessName},
			entered: make(chan struct{}), release: make(chan struct{})}
		finish := sync.OnceFunc(func() { close(blocker.release) })
		defer finish()
		in, out := make(chan event.Event, 1000), make(chan event.Event, 1000)
		pm := &ProcessManager{process: []process.Process{first, blocker}, eventsIn: in, eventsOut: out}
		p := &ptpProcess{ExecProcess: ExecProcess{name: first.Name(), configName: first.ConfigName(), eventCh: in},
			sourceQualification: &sourceQualificationRuntime{generation: 1}}
		started := make(chan error, 1)
		go func() { started <- pm.StartProcesses(ctx) }()
		<-blocker.entered
		require.Equal(t, 1, first.Starts())
		for range cap(in) - 1 {
			p.forwardSourceData(&parser.Metrics{Iface: "master", Offset: 5, ServoState: "s2"}, nil)
		}
		p.forwardSourceData(nil, &parser.PTPEvent{Iface: "tr0", Role: parserconstants.PortRoleSlave})
		synctest.Wait()
		require.Len(t, in, cap(in))
		require.Empty(t, out, "the new event loop starts after the initial pass")
		finish()
		require.NoError(t, <-started)
		synctest.Wait()
		require.Len(t, out, cap(in))
		for range cap(in) - 1 {
			<-out
		}
		require.NotNil(t, (<-out).Data.(*event.PTPSourceObservation).PortRole)
	})
}

// TestSlowEventTriggeredStartKeepsForwarding covers starts admitted by a transient event.
func TestSlowEventTriggeredStartKeepsForwarding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		blocker := &blockedSyncProcess{stubProcess: stubProcess{name: "waiter", conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: "ready"},
		}}, entered: make(chan struct{}), release: make(chan struct{})}
		finish := sync.OnceFunc(func() { close(blocker.release) })
		defer finish()
		in, out := make(chan event.Event, 100), make(chan event.Event, 101)
		pm := &ProcessManager{process: []process.Process{blocker}, eventsIn: in, eventsOut: out}
		p := &ptpProcess{ExecProcess: ExecProcess{name: event.Ptp4lProcessName, configName: ptp4lConfig, eventCh: in},
			sourceQualification: &sourceQualificationRuntime{generation: 1}}
		pm.startEvents(ctx)
		in <- event.PluginEvent("plugin", "ready")
		<-out
		<-blocker.entered
		for range cap(in) {
			p.forwardSourceData(&parser.Metrics{Iface: "master", Offset: 5, ServoState: "s2"}, nil)
			synctest.Wait()
		}
		p.forwardSourceData(nil, &parser.PTPEvent{Iface: "tr0", Role: parserconstants.PortRoleSlave})
		synctest.Wait()
		require.Len(t, out, cap(in)+1, "an event-driven start must not block the inbox")
		for range cap(in) {
			<-out
		}
		require.NotNil(t, (<-out).Data.(*event.PTPSourceObservation).PortRole)
		finish()
		pm.startWG.Wait()
	})
}

// TestEarlyExitDuringStartup waits for the hook and retries on the ticker.
func TestEarlyExitDuringStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := &blockedSyncProcess{stubProcess: stubProcess{name: string(event.DPLL), cfgName: ptp4lConfig},
			entered: make(chan struct{}), release: make(chan struct{})}
		finish := sync.OnceFunc(func() { close(p.release) })
		defer finish()
		in, out := make(chan event.Event, 2), make(chan event.Event, 2)
		pm := &ProcessManager{process: []process.Process{p}, eventsIn: in, eventsOut: out}
		started := make(chan error, 1)
		go func() { started <- pm.StartProcesses(ctx) }()
		<-p.entered
		p.mu.Lock()
		p.state = process.Dead
		p.mu.Unlock()
		in <- event.ProcessStatusEvent(event.DPLL, ptp4lConfig, event.TBC, "", PtpProcessDown)
		in <- event.Event{Source: event.PTP4l, CfgName: ptp4lConfig, Data: &event.OffsetData{Offset: 5}}
		synctest.Wait()
		require.Len(t, in, 2, "events wait until the initial pass completes")
		require.Empty(t, out)
		require.Equal(t, 1, p.Starts())
		finish()
		require.NoError(t, <-started)
		synctest.Wait()
		require.Len(t, out, 2, "the buffered events must be forwarded")
		time.Sleep(waitingProcessReconcileInterval)
		synctest.Wait()
		require.Equal(t, 2, p.Starts())
	})
}

// The start worker can finish before the child is running.
func TestFailoverStopsLaunchingChild(t *testing.T) {
	p := &ptpProcess{ExecProcess: ExecProcess{state: process.Starting}}
	p.conditions = map[process.Action]process.Condition{process.ActionStop: process.OnPluginEvent{EventName: generic.GnssFailoverEventName}}
	pm := &ProcessManager{process: []process.Process{p}}
	pm.evalActions(t.Context(), event.PluginEvent("plugin", generic.GnssFailoverEventName))
	require.Equal(t, process.Stopping, p.State())
}

type crashingProcess struct{ stubProcess }

// State simulates the child exiting just after the manager observes it running.
func (p *crashingProcess) State() process.State {
	p.mu.Lock()
	defer p.mu.Unlock()
	state := p.state
	p.state = process.Dead
	return state
}

func TestCrashDuringDecisionDoesNotTriggerRestart(t *testing.T) {
	for _, input := range []string{"failover", "snapshot"} {
		t.Run(input, func(t *testing.T) {
			p := &crashingProcess{stubProcess{state: process.Running, conds: map[process.Action]process.Condition{
				process.ActionStop:    process.OnPluginEvent{EventName: generic.GnssFailoverEventName},
				process.ActionRestart: process.Immediate{},
			}}}
			pm := &ProcessManager{process: []process.Process{p}}
			if input == "failover" {
				pm.evalActions(t.Context(), event.PluginEvent("plugin", generic.GnssFailoverEventName))
			} else {
				pm.reconcileWaiting(t.Context(), false)
			}
			pm.startWG.Wait()
			require.Zero(t, p.Starts())
			if input == "failover" {
				require.Equal(t, 1, p.Stops())
			}
		})
	}
}

// TestStopDuringStartup preserves transient stop and restart decisions.
func TestStopDuringStartup(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(strconv.FormatBool(restart), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				p := &blockedSyncProcess{stubProcess: stubProcess{name: "waiter", conds: map[process.Action]process.Condition{
					process.ActionStart: process.OnPluginEvent{EventName: "start"},
					process.ActionStop:  process.OnPluginEvent{EventName: "stop"},
				}}, entered: make(chan struct{}), release: make(chan struct{})}
				finish := sync.OnceFunc(func() { close(p.release) })
				defer finish()
				in, out := make(chan event.Event, 2), make(chan event.Event, 3)
				pm := &ProcessManager{process: []process.Process{p}, eventsIn: in, eventsOut: out}
				pm.startEvents(ctx)
				in <- event.PluginEvent("plugin", "start")
				<-p.entered
				in <- event.PluginEvent("plugin", "stop")
				synctest.Wait()
				if restart {
					in <- event.PluginEvent("plugin", "start")
					synctest.Wait()
				}
				require.Zero(t, p.Stops(), "stop waits for the startup hook")
				finish()
				pm.startWG.Wait()
				require.Equal(t, 1, p.Starts())
				if restart {
					require.Zero(t, p.Stops(), "a later start cancels the pending stop")
				} else {
					require.Equal(t, 1, p.Stops())
				}
			})
		})
	}
}

// TestStaleDownBeforeInitialStartDoesNotRetry protects a successful queued start.
func TestStaleDownBeforeInitialStartDoesNotRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		blocker := &blockedSyncProcess{stubProcess: stubProcess{name: "slow"}, entered: make(chan struct{}), release: make(chan struct{})}
		finish := sync.OnceFunc(func() { close(blocker.release) })
		defer finish()
		p := &stubProcess{name: string(event.DPLL), cfgName: ptp4lConfig}
		in, out := make(chan event.Event, 1), make(chan event.Event, 1)
		pm := &ProcessManager{process: []process.Process{blocker, p}, eventsIn: in, eventsOut: out}
		started := make(chan error, 1)
		go func() { started <- pm.StartProcesses(ctx) }()
		<-blocker.entered
		in <- event.ProcessStatusEvent(event.DPLL, ptp4lConfig, event.TBC, "", PtpProcessDown)
		synctest.Wait()
		require.Len(t, in, 1)
		finish()
		require.NoError(t, <-started)
		synctest.Wait()
		require.Len(t, out, 1)
		require.Equal(t, 1, p.Starts())
		time.Sleep(waitingProcessReconcileInterval)
		synctest.Wait()
		require.Equal(t, 1, p.Starts(), "a successful start must not inherit an old down event")
	})
}

func TestStartProcesses_AlreadyRunningNotRestarted(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	parent := ct.AddProcess(&stubProcess{
		name:  "ts2phc",
		state: process.Running,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.GPSD, ConfigName: "ts2phc.0.config"},
		},
	})
	ct.SendProcessStatus(event.GPSD, "ts2phc.0.config", PtpProcessUp)
	time.Sleep(10 * time.Millisecond)
	assert.Equal(t, 0, parent.starts)
}

func TestForwardEvents_OnProcessUpStartsCreated(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	pmc := &stubProcess{
		name: "pmc",
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.PTP4l, ConfigName: ptp4lConfig},
		},
	}
	parent := ct.AddProcess(&stubProcess{name: string(event.PTP4l), state: process.Running, deps: []process.Process{pmc}})
	ct.StartPM()

	ct.SendProcessStatus(event.PTP4l, ptp4lConfig, PtpProcessUp)

	assert.Eventually(t, func() bool { return pmc.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, 0, parent.starts)
}

func TestForwardEvents_OnProcessUpWrongSourceNoStart(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	pmc := &stubProcess{
		name: "pmc",
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.PTP4l, ConfigName: ptp4lConfig},
		},
	}
	ct.AddProcess(&stubProcess{name: string(event.PTP4l), state: process.Running, deps: []process.Process{pmc}})
	ct.StartPM()

	ct.SendProcessStatus(event.GPSD, ptp4lConfig, PtpProcessUp)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 0, pmc.starts)

	ct.SendProcessStatus(event.PTP4l, ptp4lConfig, PtpProcessDown)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 0, pmc.starts)
}

func TestStartProcesses_ImmediateDoesNotCauseProcessToBeRestartedWhileRunning(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	parent := ct.AddProcess(&stubProcess{name: string(event.PTP4l)})
	ct.StartProcesses()
	assert.Equal(t, 1, parent.starts)

	ct.StartPM()
	ct.SendProcessStatus(event.PTP4l, ptp4lConfig, PtpProcessUp)
	assert.Eventually(t, func() bool { return parent.starts == 1 }, 5*time.Second, 1*time.Millisecond)
	assert.Empty(t, ct.pm.eventsOut, "ProcessStatusData must not be forwarded to handler")
}

func TestEvalActions_StopRunningProcess(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Running,
		conds: map[process.Action]process.Condition{
			process.ActionStop: process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
		},
	})
	ct.StartPM()

	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)

	require.Eventually(t, func() bool { return phc2sys.Stops() == 1 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, process.Stopped, phc2sys.State())
}

func TestEvalActions_StartStoppedProcess(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Stopped,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
		},
	})
	ct.Start()

	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)

	assert.Eventually(t, func() bool { return phc2sys.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestEvalActions_StartStopChronyD(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	chronyd := ct.AddProcess(&stubProcess{
		name:  "chronyd",
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: generic.GnssFailoverEventName},
			process.ActionStop:  process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
		},
	})

	ct.StartPM()

	ct.SendPluginEvent(ntpfailover, generic.GnssFailoverEventName)
	require.Eventually(t, func() bool { return chronyd.Starts() == 1 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, 1, chronyd.starts)
	assert.Equal(t, 0, chronyd.stops)
	assert.Equal(t, process.Running, chronyd.state)

	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)
	require.Eventually(t, func() bool { return chronyd.Stops() == 1 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, 1, chronyd.starts)
	assert.Equal(t, 1, chronyd.stops)
	assert.Equal(t, process.Stopped, chronyd.state)

	// Do it a second time to make sure it can handle a cycles
	ct.SendPluginEvent(ntpfailover, generic.GnssFailoverEventName)
	require.Eventually(t, func() bool { return chronyd.Starts() == 2 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, 2, chronyd.starts)
	assert.Equal(t, 1, chronyd.stops)
	assert.Equal(t, process.Running, chronyd.state)

	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)
	require.Eventually(t, func() bool { return chronyd.Stops() == 2 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, 2, chronyd.starts)
	assert.Equal(t, 2, chronyd.stops)
	assert.Equal(t, process.Stopped, chronyd.state)
}

func TestEvalActions_StartNotCheckedWhenRunning(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Running,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
		},
	})
	ct.StartPM()

	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)
	assert.Equal(t, 0, phc2sys.starts)
}

func TestEvalActions_StartOnlyWhenStopped(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	chronyd := ct.AddProcess(&stubProcess{
		name:  "chronyd",
		state: process.Running,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: generic.GnssFailoverEventName},
			process.ActionStop:  process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
		},
	})
	chronyd.state = process.Running
	ct.pm.process = append(ct.pm.process, chronyd)
	ct.StartPM()

	ct.SendPluginEvent(ntpfailover, generic.GnssFailoverEventName)
	assert.Equal(t, 0, chronyd.starts)
	assert.Equal(t, 0, chronyd.stops)
}

func TestEvalActions_NoActionWithoutCondition(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	stub := ct.AddProcess(&stubProcess{name: event.Ptp4lProcessName, state: process.Running})
	ct.StartPM()

	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)
	assert.Equal(t, process.Running, stub.state)
}

func TestEvalActions_FailOverStart(t *testing.T) {
	inbound := make(chan event.Event, 4)
	handler := make(chan event.Event, 4)
	phc2sys := &stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
			process.ActionStop:  process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
		},
	}

	pm := &ProcessManager{
		process:   []process.Process{phc2sys},
		eventsIn:  inbound,
		eventsOut: handler,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pm.StartProcesses(ctx)
	assert.Equal(t, 0, phc2sys.Starts(), "phc2sys should not start before GNSS recovered")
	inbound <- event.PluginEvent("ntpfailover", generic.GnssRecoveredEventName)
	select {
	case <-handler:
	case <-time.After(2 * time.Second):
		t.Fatal("failover event was not forwarded")
	}
	require.Eventually(t, func() bool {
		return phc2sys.Starts() == 1
	}, 2*time.Second, 10*time.Millisecond, "phc2sys should start after GNSS recovered")
}

func TestEvalActions_FullFailoverFlow(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Running,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
			process.ActionStop:  process.OnPluginEvent{EventName: generic.GnssFailoverEventName},
		},
	})
	chronyd := ct.AddProcess(&stubProcess{
		name:  "chronyd",
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: generic.GnssFailoverEventName},
			process.ActionStop:  process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
		},
	})
	ct.StartPM()

	// Failover: stop phc2sys + Start chronyd
	ct.SendPluginEvent(ntpfailover, generic.GnssFailoverEventName)
	require.Eventually(t, func() bool { return chronyd.Starts() == 1 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, 1, chronyd.Starts(), "chronyd should start on failover")
	require.Equal(t, process.Stopped, phc2sys.State(), "failover must stop phc2sys")

	// Recovery: start phc2sys + Stop chronyd
	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)
	assert.Eventually(t, func() bool { return phc2sys.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return chronyd.Stops() == 1 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, 1, chronyd.Stops(), "chronyd should stop on recovery")
}

func TestForwardEvents_AllStatefulStartsWhenAllConditionsMet(t *testing.T) {
	ct := NewCondiitonsTester(t, event.GM, testTs2phcConfig)
	parent := ct.AddProcess(&stubProcess{
		name: string(event.TS2PHC),
		conds: map[process.Action]process.Condition{
			process.ActionStart: &process.All{Conditions: []process.Condition{
				process.OnProcessUp{Source: event.GPSD},
				process.OnProcessUp{Source: event.GPSPIPE},
			}},
		},
	})
	ct.Start()

	ct.SendProcessStatus(event.GPSD, testTs2phcConfig, PtpProcessUp)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 0, parent.Starts(), "not yet started with only first condition met")

	ct.SendProcessStatus(event.GPSPIPE, testTs2phcConfig, PtpProcessUp)
	assert.Eventually(t, func() bool { return parent.Starts() == 1 }, 2*time.Second, 10*time.Millisecond, "stateful All starts when all conditions have been met (even at different times)")
}

func TestEvalActions_DelayedPhc2sysStartOnSubSecondOffset(t *testing.T) {
	const count = 3
	ct := NewCondiitonsTester(t, event.OC, testTs2phcConfig)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnStateAndOffsetForCount{
				ClockID:    testTs2phcConfig,
				ConfigName: testTs2phcConfig,
				Source:     event.TS2PHC,
				State:      event.PTP_LOCKED,
				MaxOffset:  1e9,
				Count:      count,
			},
		},
	})
	ct.Start()

	ct.SendOffset(event.TS2PHC, testTs2phcConfig, event.PTP_LOCKED, 37000000000)
	assert.Equal(t, 0, phc2sys.starts, "large offset should not start phc2sys")

	ct.SendOffset(event.TS2PHC, testTs2phcConfig, event.PTP_LOCKED, 1000000000)
	assert.Equal(t, 0, phc2sys.starts, "boundary offset should not start phc2sys")

	ct.SendOffset(event.TS2PHC, testTs2phcConfig, event.PTP_LOCKED, -2000000000)
	assert.Equal(t, 0, phc2sys.starts, "negative super-second offset should not start phc2sys")

	ct.SendOffsetSamples(event.TS2PHC, testTs2phcConfig, event.PTP_LOCKED, 100000, count)
	assert.Equal(t, 0, phc2sys.starts, "should not start yet, need > count samples")

	ct.SendOffset(event.TS2PHC, testTs2phcConfig, event.PTP_LOCKED, -5000)
	assert.Eventually(t, func() bool { return phc2sys.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestEvalActions_DelayedPhc2sysWrongStateDoesNotStart(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, testTs2phcConfig)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnStateAndOffsetForCount{
				ClockID:    testTs2phcConfig,
				ConfigName: testTs2phcConfig,
				Source:     event.TS2PHC,
				State:      event.PTP_LOCKED,
				MaxOffset:  1e9,
				Count:      1,
			},
		},
	})
	ct.Start()

	// Sub-second offset but FREERUN state should NOT start phc2sys
	ct.SendOffsetSamples(event.TS2PHC, testTs2phcConfig, event.PTP_FREERUN, 50000, 5)
	assert.Equal(t, 0, phc2sys.starts, "FREERUN state should not start phc2sys regardless of offset")
}

func TestEvalActions_DelayedPhc2sysTBCWaitsForPtp4l(t *testing.T) {
	const cfgName = "ptp4l.0.config"
	ct := NewCondiitonsTester(t, event.OC, cfgName, testTs2phcConfig)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnStateAndOffsetForCount{
				ClockID:    cfgName,
				ConfigName: cfgName,
				Source:     event.PTP4l,
				State:      event.PTP_LOCKED,
				MaxOffset:  1e9,
				Count:      1,
			},
		},
	})
	ct.Start()

	// ts2phc events must not start phc2sys in T-BC
	ct.SendOffsetSamples(event.TS2PHC, testTs2phcConfig, event.PTP_LOCKED, 50000, 3)
	assert.Equal(t, 0, phc2sys.starts, "T-BC phc2sys must not start on ts2phc events")

	// ptp4l events start phc2sys in T-BC
	ct.SendOffsetSamples(event.PTP4l, cfgName, event.PTP_LOCKED, 50000, 3)
	assert.Eventually(t, func() bool { return phc2sys.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestEvalActions_DelayedPhc2sysHAProfile(t *testing.T) {
	master1 := ptp4lConfig
	master2 := testPtp4l1Config
	ct := NewCondiitonsTester(t, event.BC, master1, master2)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.Any{Conditions: []process.Condition{
				process.OnStateAndOffsetForCount{
					ClockID:    master1,
					ConfigName: master1,
					Source:     event.PTP4l,
					State:      event.PTP_LOCKED,
					MaxOffset:  1e9, Count: 1,
				},
				process.OnStateAndOffsetForCount{
					ClockID:    master2,
					ConfigName: master2, Source: event.PTP4l,
					State: event.PTP_LOCKED, MaxOffset: 1e9, Count: 1,
				},
			}},
		},
	})
	ct.Start()

	ct.SendOffsetSamples(event.PTP4l, master1, event.PTP_LOCKED, 37000000000, 3)
	assert.Equal(t, 0, phc2sys.starts, "large offset from HA-linked profile should not start phc2sys")

	ct.SendOffsetSamples(event.PTP4l, master2, event.PTP_LOCKED, 500000000, 3)
	assert.Eventually(t, func() bool { return phc2sys.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestPhc2sysOffsetStartCondition_TGM(t *testing.T) {
	profile := ptpv1.PtpProfile{PtpSettings: map[string]string{clockTypeSetting: TGM}}
	c := phc2sysOffsetStartCondition(ptpProcessEnv{runID: 2, clockType: event.GM, nodeProfile: &profile})
	assert.Equal(t, process.OnStateAndOffsetForCount{
		ClockID:    "ts2phc.2.config",
		ConfigName: "ts2phc.2.config",
		Source:     event.TS2PHC,
		State:      event.PTP_LOCKED,
		MaxOffset:  1e9,
		Count:      3,
	}, c)
}

func TestPhc2sysOffsetStartCondition_InferredGM(t *testing.T) {
	c := phc2sysOffsetStartCondition(ptpProcessEnv{runID: 0, clockType: event.GM})
	assert.Equal(t, process.OnStateAndOffsetForCount{
		ClockID:    "ts2phc.0.config",
		ConfigName: "ts2phc.0.config",
		Source:     event.TS2PHC,
		State:      event.PTP_LOCKED,
		MaxOffset:  1e9,
		Count:      3,
	}, c)
}

func TestPhc2sysOffsetStartCondition_TBC(t *testing.T) {
	profile := ptpv1.PtpProfile{PtpSettings: map[string]string{clockTypeSetting: TBC}}
	topology, err := NewProfileTopology([]ptpv1.PtpProfile{profile})
	require.NoError(t, err)
	c := phc2sysOffsetStartCondition(ptpProcessEnv{runID: 0, clockType: event.TBC, nodeProfile: &profile, topology: &topology})
	assert.Equal(t, process.OnSourceQualified{ConfigName: "ptp4l.0.config"}, c)
}

func TestTBC_Ts2phcUnlocksThroughProcessManager(t *testing.T) {
	ct := NewCondiitonsTester(t, event.TBC, ptp4lConfig)

	profileName := "test-tbc"
	profile := &ptpv1.PtpProfile{
		Name: &profileName,
		PtpSettings: map[string]string{
			clockTypeSetting: TBC,
		},
		Ts2PhcConf: stringPtr("[global]\n[ts2phc.0.config]\n"),
		Ts2PhcOpts: stringPtr("-s"),
	}

	topology, err := NewProfileTopology([]ptpv1.PtpProfile{*profile})
	require.NoError(t, err)

	realTs2phc, err := NewTs2phcProcess(ct.Env(0, profile, event.TBC, &topology))
	require.NoError(t, err)
	ts2phcStub := ct.AddProcess(realTs2phc)

	ct.StartProcesses()
	assert.Equal(t, 0, ts2phcStub.Starts(), "T-BC ts2phc must not start immediately")

	ct.Start()

	// FREERUN -> must not start
	ct.SendOffset(event.PTP4l, ptp4lConfig, event.PTP_FREERUN, 50000)
	assert.Equal(t, 0, ts2phcStub.Starts(), "must not start on FREERUN")

	// Super-second offset (> 1s) -> must not start
	ct.SendOffset(event.PTP4l, ptp4lConfig, event.PTP_LOCKED, 2000000000)
	assert.Equal(t, 0, ts2phcStub.Starts(), "must not start on super-second offset")

	// Omitted source settings still require five fresh qualifying samples.
	ct.SendSourceSamples(ptp4lConfig, testETH0, 10, 4)
	source, ok := ct.cm.SourceQualification(ptp4lConfig)
	require.True(t, ok)
	require.False(t, source.Qualified, "four samples must not qualify the source")
	assert.Equal(t, 0, ts2phcStub.Starts(), "must wait for the default sample count")
	ct.SendSourceSamples(ptp4lConfig, testETH0, 10, 1)
	assert.Eventually(t, func() bool { return ts2phcStub.Starts() == 1 }, 2*time.Second, 10*time.Millisecond,
		"T-BC ts2phc must start once the default source qualification policy is satisfied")

	assert.Equal(t,
		[]process.StatsRequest{
			{ClockID: ptp4lConfig, Source: event.PTP4l},
		},
		realTs2phc.Conditions()[process.ActionStart].GetStatsRequests(),
		"Incorrect stats requests",
	)
}

func TestTBC_Ts2phcWithPhc2sysUnlocksThroughProcessManager(t *testing.T) {
	for _, tt := range []struct {
		name      string
		samples   int64
		offset    int64
		threshold int64
	}{
		{"one sample, no second debounce", 1, 10, 50},
		{"three samples", 3, 10, 50},
		{"more than the old window capacity", 12, 10, 50},
		{"configured threshold replaces the one-second check", 1, 1500000000, 2000000000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ct := NewCondiitonsTester(t, event.TBC, ptp4lConfig)
			profileName := "test-tbc-phc2sys"
			profile := &ptpv1.PtpProfile{
				Name:        &profileName,
				PtpSettings: map[string]string{clockTypeSetting: TBC},
				Ts2PhcConf:  stringPtr("[global]\n[ts2phc.0.config]\n"),
				Ts2PhcOpts:  stringPtr("-s"),
				Phc2sysConf: stringPtr("[global]\n"),
				PtpClockThreshold: &ptpv1.PtpClockThreshold{
					SysOffsetInSyncThreshold:    utils.ToPtr(tt.threshold),
					SysOffsetOutOfSyncThreshold: utils.ToPtr(tt.threshold),
					SysOffsetSamples:            utils.ToPtr(tt.samples),
				},
			}
			ct.cm.ConfigureOSClockFilter(osClockFilterConfig(profile))
			topology, err := NewProfileTopology([]ptpv1.PtpProfile{*profile})
			require.NoError(t, err)
			realTs2phc, err := NewTs2phcProcess(ct.Env(0, profile, event.TBC, &topology))
			require.NoError(t, err)
			ts2phcStub := ct.AddProcess(realTs2phc)
			ct.StartProcesses()
			ct.StartCM()
			assert.Zero(t, ts2phcStub.Starts())

			// Source qualification is independent of the OS-clock filter.
			ct.SendSourceSamples(ptp4lConfig, testETH0, 10, 5)
			assert.Zero(t, ts2phcStub.Starts(), "still waiting for phc2sys")
			ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_HOLDOVER, tt.offset)
			assert.Zero(t, ts2phcStub.Starts(), "HOLDOVER is not ready")
			for i := int64(1); i <= tt.samples; i++ {
				ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_LOCKED, tt.offset)
				if i < tt.samples {
					assert.Zero(t, ts2phcStub.Starts(), "raw LOCKED must not bypass the configured filter")
				}
			}
			require.Eventually(t, func() bool { return ts2phcStub.Starts() == 1 }, time.Second, time.Millisecond,
				"the settling sample must start ts2phc without an additional offset-window check")
			requests := realTs2phc.Conditions()[process.ActionStart].GetStatsRequests()
			assert.Equal(t, []process.StatsRequest{
				{ClockID: ptp4lConfig, Source: event.PTP4l},
				{ClockID: ptp4lConfig, Source: event.PHC2SYS},
			}, requests)
			stats := ct.pm.latestStats
			assert.Equal(t, event.PTP_LOCKED, stats.States[ptp4lConfig][event.PHC2SYS])
			assert.Nil(t, stats.Windows[ptp4lConfig][event.PHC2SYS])
		})
	}
}

func TestUnlock_TBC_Phc2sys(t *testing.T) {
	ct := NewCondiitonsTester(t, event.TBC, ptp4lConfig)

	profileName := "test-tbc-phc2sys"
	profile := &ptpv1.PtpProfile{
		Name: &profileName,
		PtpSettings: map[string]string{
			clockTypeSetting: TBC,
		},
		Phc2sysConf: stringPtr("[global]\n"),
		Phc2sysOpts: stringPtr("-a -r"),
	}
	topology, err := NewProfileTopology([]ptpv1.PtpProfile{*profile})
	require.NoError(t, err)

	realPhc2sys, err := NewPhc2sysProcess(ct.Env(0, profile, event.TBC, &topology))
	require.NoError(t, err)
	stub := ct.AddProcess(realPhc2sys)

	ct.StartProcesses()
	assert.Equal(t, 0, stub.Starts(), "T-BC phc2sys must not start immediately")

	ct.Start()

	// FREERUN -> stays 0
	ct.SendOffset(event.PTP4l, ptp4lConfig, event.PTP_FREERUN, 50000)
	assert.Equal(t, 0, stub.Starts())

	// Large offset -> stays 0
	ct.SendOffset(event.PTP4l, ptp4lConfig, event.PTP_LOCKED, 2000000000)
	assert.Equal(t, 0, stub.Starts())

	// The default source policy, not averaged offsets, releases startup.
	ct.SendSourceSamples(ptp4lConfig, testETH0, 10, 5)
	assert.Eventually(t, func() bool { return stub.Starts() == 1 }, 2*time.Second, 10*time.Millisecond,
		"T-BC phc2sys must start once source qualification is confirmed")
}

func TestUnlock_TGM_Phc2sys(t *testing.T) {
	ct := NewCondiitonsTester(t, event.GM, "ts2phc.0.config")

	profileName := "test-tgm-phc2sys"
	profile := &ptpv1.PtpProfile{
		Name: &profileName,
		PtpSettings: map[string]string{
			clockTypeSetting: TGM,
		},
		Phc2sysConf: stringPtr("[global]\n"),
		Phc2sysOpts: stringPtr("-a -r"),
	}

	topology, err := NewProfileTopology([]ptpv1.PtpProfile{*profile})
	require.NoError(t, err)
	realPhc2sys, err := NewPhc2sysProcess(ct.Env(0, profile, event.GM, &topology))
	require.NoError(t, err)
	stub := ct.AddProcess(realPhc2sys)

	ct.StartProcesses()
	assert.Equal(t, 0, stub.Starts(), "T-GM phc2sys must not start immediately")

	ct.Start()

	// FREERUN -> stays 0
	ct.SendOffset(event.TS2PHC, "ts2phc.0.config", event.PTP_FREERUN, 50000)
	assert.Equal(t, 0, stub.Starts())

	// 5 in-spec samples (> 3) -> unlocks!
	ct.SendOffsetSamples(event.TS2PHC, "ts2phc.0.config", event.PTP_LOCKED, 10000, 5)
	assert.Eventually(t, func() bool { return stub.Starts() == 1 }, 2*time.Second, 10*time.Millisecond,
		"T-GM phc2sys must unlock and start once ts2phc lock is confirmed")
}

func TestUnlock_Failover_Phc2sysAndChronyd(t *testing.T) {
	ct := NewCondiitonsTester(t, event.GM, "ts2phc.0.config")

	profileName := "test-failover"
	profile := &ptpv1.PtpProfile{
		Plugins: map[string]*v1.JSON{
			ntpfailover: {
				Raw: []byte("true"),
			},
		},
		Name: &profileName,
		PtpSettings: map[string]string{
			clockTypeSetting: TGM,
		},
		Phc2sysConf: stringPtr("[global]\n"),
		Phc2sysOpts: stringPtr("-a -r"),
		ChronydConf: stringPtr("[global]\n"),
		ChronydOpts: stringPtr("-s"),
	}

	topology, err := NewProfileTopology([]ptpv1.PtpProfile{*profile})
	require.NoError(t, err)
	realPhc2sys, err := NewPhc2sysProcess(ct.Env(0, profile, event.GM, &topology))
	require.NoError(t, err)
	realChronyd, err := NewChronydProcess(ct.Env(0, profile, event.GM, &topology))
	require.NoError(t, err)

	phc2sysStub := ct.AddProcess(realPhc2sys)
	chronydStub := ct.AddProcess(realChronyd)

	ct.StartPM()

	// Failover event triggers stop on phc2sys
	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)
	require.Eventually(t, func() bool { return phc2sysStub.Starts() == 1 }, 2*time.Second, time.Millisecond)

	// Recovery event triggers start on phc2sys
	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)
	assert.Eventually(t, func() bool { return phc2sysStub.Starts() == 1 }, 2*time.Second, 10*time.Millisecond,
		"phc2sys must start when gnss_recovered event arrives")

	assert.NotNil(t, chronydStub.Conditions()[process.ActionStart])
	assert.NotNil(t, chronydStub.Conditions()[process.ActionStop])
}

func TestStoppedProcessUsesExplicitRestartCondition(t *testing.T) {
	p := &stubProcess{state: process.Stopped, conds: map[process.Action]process.Condition{
		process.ActionStart:   process.OnPluginEvent{EventName: "start"},
		process.ActionRestart: process.OnPluginEvent{EventName: "restart"},
	}}
	pm := &ProcessManager{process: []process.Process{p}}
	pm.evalActions(t.Context(), event.PluginEvent("plugin", "start"))
	pm.startWG.Wait()
	require.Zero(t, p.Starts())
	pm.evalActions(t.Context(), event.PluginEvent("plugin", "restart"))
	pm.startWG.Wait()
	require.Equal(t, 1, p.Starts())
}

func TestFailoverPhc2sysRecoversAfterCrash(t *testing.T) {
	ct := NewCondiitonsTester(t, event.GM)
	name := "failover"
	profile := &ptpv1.PtpProfile{
		Name: &name, PtpSettings: map[string]string{clockTypeSetting: TGM},
		Phc2sysConf: stringPtr("[global]\n"), Phc2sysOpts: stringPtr("-a -r"),
		Plugins: map[string]*v1.JSON{ntpfailover: {Raw: []byte("true")}},
	}
	topology, err := NewProfileTopology([]ptpv1.PtpProfile{*profile})
	require.NoError(t, err)
	phc2sys, err := NewPhc2sysProcess(ct.Env(0, profile, event.GM, &topology))
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := newStubProcess(phc2sys)
		in, out := make(chan event.Event, 3), make(chan event.Event, 4)
		pm := &ProcessManager{process: []process.Process{p}, eventsIn: in, eventsOut: out}
		require.NoError(t, pm.StartProcesses(ctx))
		in <- event.PluginEvent(ntpfailover, generic.GnssRecoveredEventName)
		synctest.Wait()
		require.Equal(t, 1, p.Starts())
		p.mu.Lock()
		p.state = process.Dead
		p.mu.Unlock()
		time.Sleep(waitingProcessReconcileInterval)
		synctest.Wait()
		require.Equal(t, 2, p.Starts(), "the recovered event is not repeated after a crash")

		p.mu.Lock()
		p.state = process.Dead
		p.mu.Unlock()
		in <- event.PluginEvent(ntpfailover, generic.GnssFailoverEventName)
		synctest.Wait()
		require.Equal(t, process.Stopped, p.State())
		in <- event.PluginEvent("other", "unrelated")
		time.Sleep(2 * waitingProcessReconcileInterval)
		synctest.Wait()
		require.Equal(t, 2, p.Starts(), "failover must keep phc2sys stopped")
		in <- event.PluginEvent(ntpfailover, generic.GnssRecoveredEventName)
		synctest.Wait()
		require.Equal(t, 3, p.Starts())
	})
}

func TestReconcileWaiting_StartsWaiterWhenSourceAlreadyUp(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	pmc := &stubProcess{
		name: "pmc",
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.PTP4l, ConfigName: ptp4lConfig},
		},
	}
	ptp4l := ct.AddProcess(&stubProcess{name: string(event.PTP4l), cfgName: ptp4lConfig, state: process.Running, deps: []process.Process{pmc}})
	ct.AddProcess(pmc)

	// No up event is ever sent: the waiter missed the transient event.
	ct.pm.reconcileForTest(ct.ctx)

	assert.Equal(t, 1, pmc.Starts(), "stranded pmc must be started by reconcile")
	assert.Equal(t, 0, ptp4l.Starts())
}

func TestReconcileWaiting_DoesNotStartWhenSourceDown(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	pmc := &stubProcess{
		name: "pmc",
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.PTP4l, ConfigName: ptp4lConfig},
		},
	}
	ct.AddProcess(&stubProcess{name: string(event.PTP4l), cfgName: ptp4lConfig, state: process.Dead, deps: []process.Process{pmc}})
	ct.AddProcess(pmc)

	ct.pm.reconcileForTest(ct.ctx)

	assert.Equal(t, 0, pmc.Starts())
}

func TestReconcileWaiting_WrongConfigNotStarted(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	pmc := &stubProcess{
		name: "pmc",
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.PTP4l, ConfigName: "ptp4l.0.config"},
		},
	}
	ct.AddProcess(&stubProcess{name: string(event.PTP4l), state: process.Running, deps: []process.Process{pmc}, cfgName: "ptp4l.1.config"})
	ct.AddProcess(pmc)

	ct.pm.reconcileForTest(ct.ctx)

	assert.Equal(t, 0, pmc.Starts(), "pmc for ptp4l.0.config must not start while only ptp4l.1.config is up")
}

func TestReconcileWaiting_TickerRecoversStrandedWaiter(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	ct.pm.clockMgr = nil
	ct.pm.statsIn = nil // Exercise the periodic fallback without pushed clock snapshots.
	pmc := &stubProcess{
		name: "pmc",
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.PTP4l, ConfigName: ptp4lConfig},
		},
	}
	ct.AddProcess(&stubProcess{name: string(event.PTP4l), cfgName: ptp4lConfig, state: process.Running, deps: []process.Process{pmc}})
	ct.AddProcess(pmc)

	ct.StartPM()

	assert.Eventually(t, func() bool { return pmc.Starts() == 1 },
		waitingProcessReconcileInterval+5*time.Second, 50*time.Millisecond,
		"event loop reconcile ticker must recover a waiter that missed the up event")
}
