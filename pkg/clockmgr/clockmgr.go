package clockmgr

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	fbprotocol "github.com/facebook/time/ptp/protocol"
	"github.com/golang/glog"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/alias"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clock"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/debug"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ipc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/leap"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/protocol"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	configLabel  = "config"
	fromLabel    = "from"
	ifaceLabel   = "iface"
	nodeLabel    = "node"
	processLabel = "process"
)

// ClockManager ... event handler to process events
type ClockManager struct {
	clockLifecycleMu  sync.Mutex
	clockManagementMu sync.Mutex
	nodeName          string
	events            chan event.Event
	metricCache       map[metricKey]metricEntry
	registeredGauges  map[string]*prometheus.GaugeVec
	offsetMetric      *prometheus.GaugeVec
	clockMetric       *prometheus.GaugeVec
	clockClassMetric  *prometheus.GaugeVec
	haMetric          *prometheus.GaugeVec
	clocks            map[string]clock.Clock // cfgName → Clock
	osClock           clock.OsClock
	ipcCache          *ipc.Cache
	profileGeneration *event.ProfileGeneration // guarded by clockManagementMu
	applyingProfiles  atomic.Bool              // status publication only
	// syncStatusCh is signalled (non-blocking) whenever a clock state transitions.
	syncStatusCh chan struct{}
	// statsUpdates holds the latest complete snapshot for ProcessManager. All
	// publishers are serialized by clockManagementMu; old pending snapshots
	// are replaced so a slow consumer cannot block clock processing.
	statsUpdates   chan process.EventStats
	osClockConfigs map[string]struct{}
}

// ConfigureSourceQualification sets policy for the active upstream PTP input of
// cfg's ptp4l instance, not aggregate lock or the remote GM's time reference.
// Configure before process startup; runtime observations use the event channel.
func (m *ClockManager) ConfigureSourceQualification(cfg string, ports []string, policy utils.QualificationConfig, apply func(bool) error) (uint64, error) {
	// Process setup and the clock event loop share source qualification state.
	m.clockManagementMu.Lock()
	defer m.clockManagementMu.Unlock()
	clk, ok := m.clocks[cfg].(*clock.TBC)
	if !ok {
		return 0, fmt.Errorf("source qualification requires a T-BC clock for %s", cfg)
	}
	generation, err := clk.ConfigureSourceQualification(ports, policy, apply)
	m.publishStats()
	return generation, err
}

// SourceQualification snapshots the upstream state and generation. Startup
// conditions consume the retained stats channel instead.
func (m *ClockManager) SourceQualification(cfg string) (event.SourceQualification, bool) {
	// Process startup, action admission, and the clock loop share the generation.
	m.clockManagementMu.Lock()
	defer m.clockManagementMu.Unlock()
	if clk, ok := m.clocks[cfg].(*clock.TBC); ok {
		return clk.SourceQualification(cfg)
	}
	return event.SourceQualification{}, false
}

// EndSourceRun invalidates the old source before the process can restart.
func (m *ClockManager) EndSourceRun(cfg string, generation uint64, profileGeneration *event.ProfileGeneration) {
	// Removal and child exit must both finish hardware writes before pin reset.
	m.clockLifecycleMu.Lock()
	defer m.clockLifecycleMu.Unlock()
	if finish := m.endSourceRun(cfg, generation, profileGeneration); finish != nil {
		finish() // Blocking hardware must never hold clockManagementMu.
	}
}

func (m *ClockManager) endSourceRun(cfg string, generation uint64, profileGeneration *event.ProfileGeneration) func() {
	m.clockManagementMu.Lock()
	defer m.clockManagementMu.Unlock()
	if m.profileGeneration.ID() != profileGeneration.ID() {
		return nil
	}
	clk, ok := m.clocks[cfg].(*clock.TBC)
	if !ok || clk.ConfigName() != cfg {
		return nil
	}
	if !profileGeneration.Active() {
		return clk.DrainSourceActions
	}
	previous := clk.GetState()
	iface, terminal := clk.EndSourceRun(generation)
	if terminal == nil {
		return clk.WaitSourceActions
	}
	ev := event.Event{Source: event.PTP4l, CfgName: cfg, IFace: iface, Data: &event.PTPSourceObservation{SourceLost: true}}
	m.recordClockState(clk, cfg, ev, previous, clk.GetSyncState())
	m.publishStats()
	return terminal
}

type metricKey struct {
	cfgName  string
	process  string
	iface    string
	dataType event.ValueType
}

type metricEntry struct {
	gauge  *prometheus.GaugeVec
	labels prometheus.Labels
}

// clockConfigDataProvider lets composite clocks return member-specific data
// without adding config-specific behavior to every Clock implementation.
type clockConfigDataProvider interface {
	ProcessDataForConfig(cfgName string) []*event.Data
}

// SetHAMetric injects the openshift_ptp_ha_profile_status gauge. It is set
// separately from Init because the gauge is created and registered by the daemon
// package, which clockmgr cannot import.
func (m *ClockManager) SetHAMetric(g *prometheus.GaugeVec) {
	m.haMetric = g
}

// SetApplying tells the daemon to report not ready and skip routine sync status
// writes while profiles are being applied. The active generation still needs
// startup samples for source qualification; the generation check rejects stale events.
func (m *ClockManager) SetApplying(v bool) {
	m.applyingProfiles.Store(v)
}

// SetProfileGeneration binds the registered graph and new clock callbacks to a generation.
func (m *ClockManager) SetProfileGeneration(generation *event.ProfileGeneration) {
	// Clock registration and the event loop share the generation identity.
	m.clockManagementMu.Lock()
	defer m.clockManagementMu.Unlock()
	m.profileGeneration = generation
	m.publishStats()
}

// IsApplying reports whether PTP profiles are being applied.
func (m *ClockManager) IsApplying() bool {
	return m.applyingProfiles.Load()
}

// SyncStatusUpdateCh returns a channel that receives a signal (non-blocking send)
// whenever a clock state transitions. Missed signals are coalesced.
func (m *ClockManager) SyncStatusUpdateCh() <-chan struct{} {
	return m.syncStatusCh
}

func (m *ClockManager) signalSyncStatus() {
	select {
	case m.syncStatusCh <- struct{}{}:
	default:
	}
}

// StatsUpdatesCh returns the snapshot channel for the single ProcessManager
// consumer. It is not a subscription: the channel retains the latest snapshot
// even before the manager starts, and is never closed by ClockManager.
func (m *ClockManager) StatsUpdatesCh() <-chan process.EventStats {
	return m.statsUpdates
}

// publishStats pushes a detached snapshot after every evaluated sample/reset,
// including unchanged states. Call with clockManagementMu held (or during Init).
func (m *ClockManager) publishStats() {
	requests := make([]process.StatsRequest, 0, len(m.clocks)+len(m.osClockConfigs))
	for cfg := range m.clocks {
		requests = append(requests, process.StatsRequest{ClockID: cfg})
	}
	for cfg := range m.osClockConfigs {
		if _, exists := m.clocks[cfg]; !exists {
			requests = append(requests, process.StatsRequest{ClockID: cfg})
		}
	}
	stats := m.snapshotStats(requests)
	select {
	case m.statsUpdates <- stats:
	default:
		select {
		case <-m.statsUpdates:
		default:
		}
		// Only this lock-serialized publisher writes to the capacity-one
		// channel. After removing the old value, this send cannot block.
		m.statsUpdates <- stats
	}
}

// Init creates a clock manager.
func Init(nodeName string, events chan event.Event, offsetMetric *prometheus.GaugeVec, clockMetric *prometheus.GaugeVec, clockClassMetric *prometheus.GaugeVec, ipcCache *ipc.Cache) *ClockManager {
	m := &ClockManager{
		nodeName:         nodeName,
		events:           events,
		metricCache:      map[metricKey]metricEntry{},
		registeredGauges: map[string]*prometheus.GaugeVec{},
		clockMetric:      clockMetric,
		offsetMetric:     offsetMetric,
		clockClassMetric: clockClassMetric,
		clocks:           map[string]clock.Clock{},
		osClock:          clock.OsClock{State: event.PTP_FREERUN, E3State: event.PTP_NOTSET, IFace: parserconstants.ClockRealTime},
		ipcCache:         ipcCache,
		syncStatusCh:     make(chan struct{}, 1),
		statsUpdates:     make(chan process.EventStats, 1),
		osClockConfigs:   make(map[string]struct{}),
	}
	m.publishStats()
	return m
}

// ConfigureOSClockFilter applies the resolved phc2sys profile settings.
func (m *ClockManager) ConfigureOSClockFilter(cfg clock.OSClockFilterConfig) {
	m.clockManagementMu.Lock()
	defer m.clockManagementMu.Unlock()
	m.osClock.ConfigureFilter(cfg)
}

// AddClock takes ownership of a given Clock.
func (m *ClockManager) AddClock(clk clock.Clock) error {
	// Serialize registration with removal, which joins PMC work outside the state lock.
	m.clockLifecycleMu.Lock()
	defer m.clockLifecycleMu.Unlock()
	clk.SetIPC(m.sendIPC)
	// Clock replacement and the event loop share the registered clock map.
	m.clockManagementMu.Lock()
	defer m.clockManagementMu.Unlock()
	generation := m.profileGeneration
	clk.SetEventLoopbackFunc(func(ev event.Event) { generation.Send(m.events, ev) })
	clk.SetOsClock(&m.osClock)
	// Register the clock under every config name its events may arrive under. For a
	// ptp4l-based clock this includes the ts2phc alias; for a composite HA clock it
	// includes each member's config.
	for _, cfg := range clk.ConfigNames() {
		if prev, exists := m.clocks[cfg]; exists {
			glog.Warningf("AddClock: replacing existing %s clock for config %s", prev.ClockType(), cfg)
		}
		m.clocks[cfg] = clk
	}
	glog.Infof("AddClock: registered %s clock for config %s", clk.ClockType(), clk.ConfigName())
	m.publishStats()
	return nil
}

// snapshotStats builds a detached snapshot while clockManagementMu is held.
func (m *ClockManager) snapshotStats(requests []process.StatsRequest) process.EventStats {
	stats := process.EventStats{
		ProfileGenerationID: m.profileGeneration.ID(),
		Windows:             make(map[string]map[event.EventSource]utils.ROWindow),
		States:              make(map[string]map[event.EventSource]event.PTPState),
		ClockStates:         make(map[string]event.PTPState),
		OSClockState:        m.osClock.State,
		OSClockE3State:      m.osClock.E3State,
		SourceQualified:     make(map[string]bool),
	}
	for _, req := range requests {
		var data []*event.Data
		if clk := m.GetClock(req.ClockID); clk != nil {
			if tbc, ok := clk.(*clock.TBC); ok {
				if result, exists := tbc.SourceQualification(req.ClockID); exists && (req.Source == "" || req.Source == result.SourceType) {
					stats.SourceQualified[req.ClockID] = result.Qualified
				}
			}
			// HA member config names resolve to the HA composite in m.clocks.
			// Its inherited ProcessData contains only composite/OS data, not
			// the members' ptp4l states and windows. Preserve those per-member
			// samples so phc2sys startup can qualify any healthy HA member;
			// otherwise its offset-window conditions never become ready.
			if provider, ok := clk.(clockConfigDataProvider); ok {
				data = provider.ProcessDataForConfig(req.ClockID)
			} else {
				data = clk.ProcessData()
			}
			stats.ClockStates[req.ClockID] = clk.GetState()
		} else {
			data = m.osClock.ProcessData()
		}
		for _, d := range data {
			if d == nil || (req.Source != "" && d.ProcessName != req.Source) {
				continue
			}
			if stats.States[req.ClockID] == nil {
				stats.States[req.ClockID] = make(map[event.EventSource]event.PTPState)
				stats.Windows[req.ClockID] = make(map[event.EventSource]utils.ROWindow)
			}
			stats.States[req.ClockID][d.ProcessName] = d.State
			if d.Window != nil {
				stats.Windows[req.ClockID][d.ProcessName] = d.Window.Snapshot()
			}
		}
	}
	return stats
}

// RemoveAllClocks tears down all registered clocks and cleans up associated state.
func (m *ClockManager) RemoveAllClocks() {
	// Prevent registration until detached clock work has finished.
	m.clockLifecycleMu.Lock()
	defer m.clockLifecycleMu.Unlock()
	// Clock removal and the event loop share the registered clock map.
	m.clockManagementMu.Lock()
	var oldClocks []*clock.TBC
	for _, clk := range m.clocks {
		if tbc, ok := clk.(*clock.TBC); ok {
			oldClocks = append(oldClocks, tbc)
		}
	}
	m.osClock.Reset()

	for _, entry := range m.metricCache {
		if entry.gauge != nil {
			entry.gauge.Delete(entry.labels)
		}
	}
	clear(m.metricCache)
	for _, gauge := range m.registeredGauges {
		gauge.Reset()
	}
	m.clocks = map[string]clock.Clock{}
	m.osClockConfigs = make(map[string]struct{})
	if m.ipcCache != nil {
		m.ipcCache.Clear()
	}
	m.publishStats()
	m.clockManagementMu.Unlock()
	for _, tbc := range oldClocks {
		tbc.DrainSourceActions()
		tbc.WaitPMC()
	}

	debug.ClearState()
}

// GetClock returns the Clock registered for the given config name, or nil.
func (m *ClockManager) GetClock(cfgName string) clock.Clock {
	return m.clocks[cfgName]
}

// aliasIPCInterface maps kernel interface names to the PHC alias used by the
// event API. Ports of one NIC share a PHC, so consumers expect one clock
// resource per PHC instead of one per port.
func aliasIPCInterface(msgType, iface string) string {
	if iface == "" || iface == parserconstants.ClockRealTime {
		return iface
	}
	switch msgType {
	// SyncE clock quality is tracked per port, so its event keeps the kernel
	// name; aliasing it would collapse two ports of the same PHC into one
	// series and the last update would overwrite the other port's value.
	case ipc.TypeClockClass, ipc.TypePTPState, ipc.TypeGNSSState, ipc.TypeSyncEState:
		return alias.GetAlias(iface)
	default:
		return iface
	}
}

// sendIPC sends an IPC message
func (m *ClockManager) sendIPC(msg ipc.Message) {
	if m.ipcCache != nil {
		msg.IFace = aliasIPCInterface(msg.Type, msg.IFace)
		m.ipcCache.Send(msg)
	}
}

// GetUtcOffset returns the current UTC offset.
func (m *ClockManager) GetUtcOffset() int {
	return leap.GetUtcOffset()
}

// handleOSClockEvent lets OsClock accept its own events, derives E3, and notifies
// the registered clocks when the disciplining state changes. It returns whether
// the event was handled, independently of whether the state changed.
func (m *ClockManager) handleOSClockEvent(ev event.Event) bool {
	previous := m.osClock.State
	if !m.osClock.AddEvent(ev) {
		return false
	}
	m.osClockConfigs[ev.CfgName] = struct{}{}
	derived := m.emitOSClockState()
	if m.osClock.State == previous {
		return true
	}
	m.signalSyncStatus()
	glog.V(4).Infof("OS clock: disciplining %s -> E3 %s (e1 %s)", m.osClock.State, derived, m.worstClockState())
	for _, clk := range m.clocks {
		clk.SystemClockUpdate()
	}
	return true
}

// worstClockState returns the most degraded state across registered clocks
// (FREERUN > HOLDOVER > LOCKED), or NOTSET if all states are unset/unknown.
func (m *ClockManager) worstClockState() event.PTPState {
	worst := event.PTP_NOTSET
	for _, clk := range m.clocks {
		switch clk.GetState() {
		case event.PTP_FREERUN:
			return event.PTP_FREERUN // Nothing can be worse.
		case event.PTP_HOLDOVER:
			worst = event.PTP_HOLDOVER
		case event.PTP_LOCKED:
			if worst == event.PTP_NOTSET {
				worst = event.PTP_LOCKED
			}
		}
	}
	return worst
}

// emitOSClockState derives the node-wide E3 OS-clock state as worst-of(E1,
// phc2sys) and emits an os_clock_state IPC when it changes. Returns the derived
// state. Assumes clockManagementMu is held.
func (m *ClockManager) emitOSClockState() event.PTPState {
	e1 := m.worstClockState()
	derived := clock.DeriveOSClockState(e1, m.osClock.State)
	if len(m.clocks) == 0 {
		derived = m.osClock.State
	}
	if derived == event.PTP_NOTSET || derived == m.osClock.E3State {
		return derived
	}
	m.osClock.E3State = derived
	glog.V(4).Infof("OS clock E3: %s (e1 %s, phc2sys %s)", derived, e1, m.osClock.State)
	m.sendIPC(ipc.Message{
		Type:   ipc.TypeOSClockState,
		IFace:  m.osClock.IFace,
		Values: ipc.StateValue{State: event.PtpStateToIPCState(derived), Offset: m.osClock.Offset},
	})
	// Under HA, mirror the authoritative composite/E3 state to the
	// clock_state{process="phc2sys",iface="CLOCK_REALTIME"} gauge. On dual-down
	// phc2sys stops logging CLOCK_REALTIME samples, so the log parser (its only
	// other writer) goes silent and the gauge would keep its last value; the
	// ptp4l fault path updates only the offset, never the state. Making clockmgr
	// the single owner of this series for HA keeps the gauge in step with the
	// os_clock_state IPC. This assumes a single phc2sys disciplines CLOCK_REALTIME
	// (the HA topology); a coexisting non-HA phc2sys profile is unsupported, as it
	// would write the same series from the log parser. The log parser excludes the
	// HA (SysClock) phc2sys to avoid a second writer; see processParsedMetrics.
	if m.hasHAClock() {
		m.updateClockStateMetrics(derived, event.Phc2SysProcessName, parserconstants.ClockRealTime)
	}
	return derived
}

// hasHAClock reports whether any registered clock is an HA composite. Assumes
// clockManagementMu is held.
func (m *ClockManager) hasHAClock() bool {
	for _, clk := range m.clocks {
		if clk.ClockType() == event.HA {
			return true
		}
	}
	return false
}

// ProcessEvents loops until
func (m *ClockManager) ProcessEvents(ctx context.Context) {
	glog.Info("starting state monitoring...")
	for {
		select {
		case ev, ok := <-m.events:
			if !ok {
				return
			}
			m.ProcessEvent(ev)
		case <-ctx.Done():
			return
		}
	}
}

// ProcessEvent evaluates one event. Production callers forward events to the
// ProcessEvents channel; the resulting snapshot is pushed to ProcessManager.
// All clock mutation is serialized by clockManagementMu.
func (m *ClockManager) ProcessEvent(ev event.Event) {
	// Event processing and profile/clock changes share clock state.
	m.clockManagementMu.Lock()
	defer m.clockManagementMu.Unlock()
	if !m.profileGeneration.Accepts(ev.ProfileGenerationID) {
		return
	}
	if observation, ok := ev.Data.(*event.PTPSourceObservation); ok {
		m.processSourceObservationLocked(ev, observation)
		return
	}
	if ev.Reset {
		m.reset(ev)
		m.publishStats()
		return
	}

	// OsClock owns event acceptance. Other events continue to their clock by
	// config name, including HA source-selection events.
	if m.handleOSClockEvent(ev) {
		m.publishStats()
		return
	}

	// TODO: Move to better identifiers? Having to do this translation here is odd
	lookupName := ev.CfgName
	if ev.Source == event.SYNCE {
		lookupName = strings.Replace(ev.CfgName, "synce4l", event.Ptp4lProcessName, 1)
	}

	clk := m.GetClock(lookupName)
	if clk == nil {
		glog.Warningf("ProcessEvents: no clock registered for %s, skipping event", lookupName)
		return
	}

	if tbc, ok := clk.(*clock.TBC); ok && ev.Source == event.PTP4l {
		if _, isOffset := ev.Data.(*event.OffsetData); isOffset {
			if source, exists := tbc.SourceQualification(ev.CfgName); exists && source.IFace != "" {
				ev.IFace = source.IFace
			}
		}
	}

	if ev.WriteToLog {
		if logData := ev.GetLogData(); logData != "" {
			fmt.Printf("%s", logData)
		}
	}
	prevState := clk.GetState()
	clockState := clk.AddEvent(ev)
	m.recordClockState(clk, lookupName, ev, prevState, clockState)
	m.publishStats()
}

// processSourceObservationLocked evaluates observations with the manager lock held.
func (m *ClockManager) processSourceObservationLocked(ev event.Event, observation *event.PTPSourceObservation) {
	clk, ok := m.clocks[ev.CfgName].(*clock.TBC)
	if !ok || ev.Source != event.PTP4l {
		m.publishStats()
		return
	}
	source, exists := clk.SourceQualification(ev.CfgName)
	if !exists || source.Generation != observation.Generation {
		m.publishStats()
		return
	}
	previous := clk.GetState()
	result := clk.ObserveSource(ev, observation)
	if result.SourceType != "" {
		if result.IFace != source.IFace {
			m.deleteProcessClockStateMetric(ev.CfgName, ev.Source, source.IFace)
		}
		ev.IFace = result.IFace
		m.recordClockState(clk, ev.CfgName, ev, previous, clk.GetSyncState())
	}
	m.publishStats()
}

func (m *ClockManager) recordClockState(clk clock.Clock, cfgName string, ev event.Event, prevState event.PTPState, clockState clock.SyncState) {
	m.updateProcessClockStateMetrics(clk, ev)
	if prevState != event.PTP_NOTSET && prevState != clockState.State {
		m.signalSyncStatus()
	}
	sample, available := clk.ClockOffsetMetric()
	m.updateClockOffsetMetric(clk.ConfigName(), string(clk.ClockType()), sample, available)
	if clockState.LeadingIFace != "" && clockState.LeadingIFace != event.LEADING_INTERFACE_UNKNOWN {
		// BC/OC clock_state is scraped as process="ptp4l" (ptp4l is the
		// servo), whereas GM/T-BC report under their clock-type label. The
		// event's clock type is checked too: an HA clock is a composite whose
		// member events carry ClockType=BC, and those must still report as
		// ptp4l like a standalone BC follower.
		process := clockStateMetricProcess(clk.ClockType(), ev.ClockType)
		m.updateClockStateMetrics(clockState.State, process, alias.GetAlias(clockState.LeadingIFace))
	}
	// Use the clock class from the event's returned state, not clk.ClockClass().
	// For a composite HA clock, clk.ClockClass() is the active member's class,
	// but the metric is keyed per member config (cfgName), so each member
	// must report its own class. For GM/TBC/BC the returned state carries the
	// same class clk.ClockClass() would, so this is equivalent for them.
	m.updateClockClassMetrics(cfgName, clockState.ClockClass)
	m.updateHAProfileMetrics(clockState.HAProfileStatus)
	m.updateMetrics(ev)
	// A clock (E1) transition may move the derived E3 os_clock_state.
	m.emitOSClockState()
}

// clockStateMetricProcess selects the process label for a clock-state metric.
// Synthetic events such as asynchronous T-BC PMC completions may omit
// ClockType, so fall back to the clock that accepted the event. HA member
// events retain their member type so BC/OC continue to report as ptp4l.
func clockStateMetricProcess(clockType, eventClockType event.ClockType) string {
	if eventClockType == event.ClockUnset {
		eventClockType = clockType
	}
	if clockType == event.BC || clockType == event.OC ||
		eventClockType == event.BC || eventClockType == event.OC {
		return string(event.PTP4l)
	}
	return string(eventClockType)
}

// reset handles a reset event
func (m *ClockManager) reset(ev event.Event) {
	debug.ClearState()
	if m.ipcCache != nil {
		m.ipcCache.Clear()
	}
	if clk := m.GetClock(ev.CfgName); clk != nil {
		if tbc, ok := clk.(*clock.TBC); ok {
			tbc.ResetSource(ev.Source)
		} else {
			clk.Reset()
		}
		m.deleteClockOffsetMetrics(clk.ConfigName(), string(clk.ClockType()))
	}
	m.osClock.E3State = event.PTP_NOTSET
	if ev.Source == event.TS2PHC {
		m.unregisterMetrics(ev.CfgName, "")
	} else {
		m.unregisterMetrics(ev.CfgName, string(ev.Source))
	}
}

// updateProcessClockStateMetrics exports per-interface source state separately
// from the aggregate clock state. Read accepted GNSS/DPLL state from the clock
// so a stale event cannot roll a process metric back to an older state. SyncE
// state is carried in its payload; T-BC forwards it without storing process data.
func (m *ClockManager) updateProcessClockStateMetrics(clk clock.Clock, ev event.Event) {
	if m.clockMetric == nil || ev.IFace == "" || ev.IFace == event.LEADING_INTERFACE_UNKNOWN {
		return
	}
	var state event.PTPState
	switch payload := ev.Data.(type) {
	case *event.PTPSourceObservation:
		if tbc, ok := clk.(*clock.TBC); ok {
			if source, exists := tbc.SourceQualification(ev.CfgName); exists {
				state = event.PTP_FREERUN
				if source.Qualified {
					state = event.PTP_LOCKED
				}
			}
		}
	case *event.SyncEData:
		state = payload.State
	case *event.GNSSData, *event.DPLLData:
		for _, data := range clk.ProcessData() {
			if data.ProcessName == ev.Source {
				if detail := data.GetDataDetails(ev.IFace); detail != nil {
					state = detail.State
				}
				break
			}
		}
	default:
		return
	}
	// A quality-only SyncE event may arrive before the first EEC state. It
	// must not create a spurious FREERUN series or overwrite a known state.
	if state != event.PTP_LOCKED && state != event.PTP_HOLDOVER && state != event.PTP_FREERUN {
		return
	}
	iface := alias.GetAlias(ev.IFace)
	process := string(ev.Source)
	m.updateClockStateMetrics(state, process, iface)
	key := metricKey{cfgName: ev.CfgName, process: process, iface: iface, dataType: "clock_state"}
	m.metricCache[key] = metricEntry{gauge: m.clockMetric, labels: prometheus.Labels{
		processLabel: process, nodeLabel: m.nodeName, ifaceLabel: iface,
	}}
}

// deleteProcessClockStateMetric retires a source's previous interface label.
func (m *ClockManager) deleteProcessClockStateMetric(cfgName string, source event.EventSource, iface string) {
	key := metricKey{cfgName: cfgName, process: string(source), iface: alias.GetAlias(iface), dataType: "clock_state"}
	if entry, exists := m.metricCache[key]; exists {
		if entry.gauge != nil {
			entry.gauge.Delete(entry.labels)
		}
		delete(m.metricCache, key)
	}
}

// updateClockStateMetrics should be used to update metrics when a clock changes state
func (m *ClockManager) updateClockStateMetrics(state event.PTPState, process, iFace string) {
	if m.clockMetric == nil {
		return
	}
	if !utils.CheckMetricSanity("ClockState", process, iFace) {
		return
	}
	labels := prometheus.Labels{
		processLabel: process, nodeLabel: m.nodeName, ifaceLabel: iFace}
	switch state {
	case event.PTP_LOCKED:
		m.clockMetric.With(labels).Set(event.ClockStateLocked)
	case event.PTP_HOLDOVER:
		m.clockMetric.With(labels).Set(event.ClockStateHoldover)
	default:
		m.clockMetric.With(labels).Set(event.ClockStateFreerun)
	}
}

// updateClockOffsetMetric exports an optional clock-provided aggregate offset.
// It is separate from raw process samples emitted by updateMetrics.
func (m *ClockManager) updateClockOffsetMetric(cfgName, process string, sample clock.OffsetSample, available bool) {
	if !available || sample.IFace == "" || sample.IFace == event.LEADING_INTERFACE_UNKNOWN {
		m.deleteClockOffsetMetrics(cfgName, process)
		return
	}
	if m.offsetMetric == nil {
		return
	}

	iface := alias.GetAlias(sample.IFace)
	if !utils.CheckMetricSanity("PTPMetrics", process, iface) {
		m.deleteClockOffsetMetrics(cfgName, process)
		return
	}

	key := metricKey{cfgName: cfgName, process: process, iface: iface, dataType: event.OFFSET}
	labels := prometheus.Labels{fromLabel: process, nodeLabel: m.nodeName, processLabel: process, ifaceLabel: iface}
	if entry, found := m.metricCache[key]; found {
		entry.labels = labels
		entry.gauge.With(labels).Set(float64(sample.Offset))
		m.metricCache[key] = entry
		return
	}

	m.offsetMetric.With(labels).Set(float64(sample.Offset))
	m.metricCache[key] = metricEntry{gauge: m.offsetMetric, labels: labels}
}

// deleteClockOffsetMetrics removes cached aggregate offset series for cfgName
// and process.
func (m *ClockManager) deleteClockOffsetMetrics(cfgName, process string) {
	for key, entry := range m.metricCache {
		if key.cfgName != cfgName || key.process != process || key.dataType != event.OFFSET {
			continue
		}
		if entry.gauge != nil {
			entry.gauge.Delete(entry.labels)
		}
		delete(m.metricCache, key)
	}
}

// updateHAProfileMetrics sets the openshift_ptp_ha_profile_status gauge for each
// HA member profile (1 = ACTIVE, 0 = INACTIVE). status is nil for every non-HA
// clock, in which case this is a no-op. The label set matches the legacy metric:
// process="phc2sys", node, profile.
func (m *ClockManager) updateHAProfileMetrics(status map[string]bool) {
	if m.haMetric == nil || status == nil {
		return
	}
	for profile, active := range status {
		value := 0.0
		if active {
			value = 1.0
		}
		m.haMetric.With(prometheus.Labels{
			processLabel: string(event.PHC2SYS), nodeLabel: m.nodeName, "profile": profile,
		}).Set(value)
	}
}

// updateClockClassMetrics updates the clock class gauge for a config. The class
// is emitted under the ptp4l config name and process (matching downstream
// consumers regardless of the source event); an uninitialized (0) class is
// skipped since it means the clock has not yet determined its class.
func (m *ClockManager) updateClockClassMetrics(cfgName string, clockClass fbprotocol.ClockClass) {
	if m.clockClassMetric == nil {
		return
	}
	if clockClass == protocol.ClockClassUninitialized {
		return
	}
	profile := strings.Replace(cfgName, "ts2phc", event.Ptp4lProcessName, 1)
	m.clockClassMetric.With(prometheus.Labels{
		processLabel: event.Ptp4lProcessName, nodeLabel: m.nodeName, configLabel: profile}).Set(float64(clockClass))
}

// convertToFloat converts an event field to float64.
// Bool values map to 1 (true) and 0 (false).
func convertToFloat(value interface{}) (float64, bool) {
	switch val := value.(type) {
	case int64:
		return float64(val), true
	case float64:
		return val, true
	case bool:
		if val {
			return 1, true
		}
		return 0, true
	default:
		return 0, false
	}
}

// updateMetrics extracts numeric values from PTP events and updates Prometheus metrics.
// Metrics are cached by (cfgName, process, iface, dataType) to avoid re-registering.
func (m *ClockManager) updateMetrics(ev event.Event) {
	if m.offsetMetric == nil {
		return
	}
	iface := alias.GetAlias(ev.IFace)

	var processData map[event.ValueType]interface{}
	switch data := ev.Data.(type) {
	case *event.GNSSData:
		processData = map[event.ValueType]interface{}{
			event.GPS_STATUS: data.GPSStatus,
			event.OFFSET:     data.Offset,
		}
	case *event.OffsetData:
		processData = map[event.ValueType]interface{}{
			event.OFFSET: data.Offset,
		}
		if data.NMEALocked != nil {
			processData[event.NMEA_STATUS] = *data.NMEALocked
		}
	case *event.DPLLData:
		processData = map[event.ValueType]interface{}{
			event.PPS_STATUS: int64(data.PPSStatus),
		}
		if data.Offset != nil {
			processData[event.OFFSET] = *data.Offset
		}
		if data.PhaseStatus != nil {
			processData[event.PHASE_STATUS] = *data.PhaseStatus
		}
		if data.FrequencyStatus != nil {
			processData[event.FREQUENCY_STATUS] = *data.FrequencyStatus
		}
	default:
		return
	}

	for dataType, value := range processData {
		dataValue, ok := convertToFloat(value)
		if !ok {
			continue
		}

		pName := string(ev.Source)
		if dataType == event.OFFSET && ev.Source == event.Ts2PhcProcessName {
			pName = "master"
		}

		key := metricKey{
			cfgName:  ev.CfgName,
			process:  string(ev.Source),
			iface:    iface,
			dataType: dataType,
		}

		labels := prometheus.Labels{fromLabel: pName, nodeLabel: m.nodeName,
			processLabel: string(ev.Source), ifaceLabel: iface}

		if entry, found := m.metricCache[key]; found {
			entry.labels = labels
			entry.gauge.With(labels).Set(dataValue)
			m.metricCache[key] = entry
		} else {
			var gauge *prometheus.GaugeVec
			metricName := getMetricName(dataType)

			if dataType == event.OFFSET {
				gauge = m.offsetMetric
			} else if existing, exists := m.registeredGauges[metricName]; exists {
				gauge = existing
			} else {
				gauge = prometheus.NewGaugeVec(
					prometheus.GaugeOpts{
						Namespace: event.PTPNamespace,
						Subsystem: event.PTPSubsystem,
						Name:      metricName,
						Help:      event.ValueTypeHelpTxt[dataType],
					}, []string{fromLabel, nodeLabel, processLabel, ifaceLabel})
				glog.Infof("trying to register metrics %s for %s", metricName, dataType)
				registerMetrics(gauge)
				m.registeredGauges[metricName] = gauge
			}

			gauge.With(labels).Set(dataValue)
			m.metricCache[key] = metricEntry{gauge: gauge, labels: labels}
		}
	}
}

func registerMetrics(m *prometheus.GaugeVec) {
	defer func() {
		if err := recover(); err != nil {
			glog.Errorf("restored from registering metrics: %s", err)
		}
	}()
	prometheus.MustRegister(m)
}

func (m *ClockManager) unregisterMetrics(configName string, processName string) {
	for key, entry := range m.metricCache {
		if key.cfgName == configName && (processName == "" || key.process == processName) {
			if entry.gauge != nil {
				entry.gauge.Delete(entry.labels)
			}
			delete(m.metricCache, key)
		}
	}
}

func getMetricName(valueType event.ValueType) string {
	if strings.HasSuffix(string(valueType), string(event.OFFSET)) {
		return fmt.Sprintf("%s_%s", valueType, "ns")
	}
	return string(valueType)
}
