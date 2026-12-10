package dpll

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"

	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"

	"github.com/golang/glog"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	nl "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/dpll-netlink"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	"github.com/mdlayher/genetlink"
	"golang.org/x/sync/errgroup"
)

const (
	DPLL_UNKNOWN       = -1
	DPLL_INVALID       = 0
	DPLL_FREERUN       = 1
	DPLL_LOCKED        = 2
	DPLL_LOCKED_HO_ACQ = 3
	DPLL_HOLDOVER      = 4

	LocalMaxHoldoverOffSet = 1500  // ns
	LocalHoldoverTimeout   = 14400 // secs
	MaxInSpecOffset        = 1500  // ns
	monitoringInterval     = 1 * time.Second

	LocalMaxHoldoverOffSetStr = "LocalMaxHoldoverOffSet"
	LocalHoldoverTimeoutStr   = "LocalHoldoverTimeout"
	MaxInSpecOffsetStr        = "MaxInSpecOffset"
	ClockIdStr                = "clockId"
	FaultyPhaseOffset         = 99999999999

	// The PPS pin index in the pin-parent-device structure
	PPS_PIN_INDEX = 1
)

// Flag is a bitmask which changes the default DPLL monitoeing  behavior
type Flag uint64

const (
	// FlagNoPhaseOffset allows skipping phase offset monitoring
	FlagNoPhaseOffset Flag = (1 << 0)
	// FlagNoPhaseStatus allows skipping phase status (pps lock/unlock) monitoring
	FlagNoPhaseStatus Flag = (1 << 1)
	// FlagNoFreqencyStatus allows skipping frequency status (eec lock/unlock) monitoring
	FlagNoFreqencyStatus Flag = (1 << 2)

	// FlagOnlyPhaseStatus represents a DPll with only phase status (pps lock/unlock)
	FlagOnlyPhaseStatus Flag = FlagNoFreqencyStatus | FlagNoPhaseOffset
)

func stateName(state int64) string {
	switch state {
	case DPLL_INVALID:
		return "INVALID"
	case DPLL_FREERUN:
		return "FREERUN"
	case DPLL_LOCKED:
		return "LOCKED"
	case DPLL_LOCKED_HO_ACQ:
		return "LOCKED_HO_ACQ"
	case DPLL_HOLDOVER:
		return "HOLDOVER"
	default:
		return "UNKNOWN"
	}
}

type dpllApiType string

var MockDpllReplies chan *nl.DoDeviceGetReply

const (
	NETLINK dpllApiType = "netlink"
	MOCK    dpllApiType = "mock"
	NONE    dpllApiType = "none"
)

// DpllConfig ... DPLL configuration
type DpllConfig struct {
	LocalMaxHoldoverOffSet uint64
	LocalHoldoverTimeout   uint64
	MaxInSpecOffset        uint64
	iface                  string
	name                   string
	slope                  float64
	holdoverModel          HoldoverModel
	timer                  int64 // secs
	inSpec                 bool
	frequencyTraceable     bool
	state                  event.PTPState
	processState           process.State
	hasMonitored           bool // reached Running since the last intentional start
	onRestart              func()
	holdoverEstimate       int64
	closing                bool
	sourceLost             bool
	processConfig          config.ProcessConfig
	profile                *ptpv1.PtpProfile
	dependsOn              []event.EventSource
	stopCh                 chan struct{}
	holdoverStop           chan struct{} // identity of the active holdover, or nil
	ticker                 *time.Ticker
	apiType                dpllApiType
	// We need to keep latest DPLL status values, since Netlink device
	// change indications don't contain all the status fields, but
	// only the changed one(s)
	phaseStatus     int64
	frequencyStatus int64
	phaseOffset     int64

	// clockId is needed to distinguish between DPLL associated with the particular
	// iface from other DPLL units that might be present on the system. Clock ID implementation
	// is driver-specific and vendor-specific.
	clockId uint64

	// Netlink, holdover, and readers share the lifetime and timing state.
	sync.RWMutex
	wg                       sync.WaitGroup
	workers                  sync.WaitGroup // holdover workers
	phaseOffsetPinFilter     map[string]map[string]string
	inSyncConditionThreshold uint64
	inSyncConditionTimes     uint64
	// hardwareConfigHandler is called when device notifications are received
	// All logic for processing device notifications is handled by the hardwareconfig layer
	hardwareConfigHandler func(devices []*nl.DoDeviceGetReply) error

	// Some DPLLs (Carter Flats, for one) do not have both pps (phase) and eec (frequency) states.
	flags Flag

	// devices holds the cache of DPLL device replies
	devices []*nl.DoDeviceGetReply
}

func (d *DpllConfig) InSpec() bool {
	d.RLock()
	defer d.RUnlock()
	return d.inSpec
}

// DependsOn ...  depends on other events
func (d *DpllConfig) DependsOn() []event.EventSource {
	d.RLock()
	defer d.RUnlock()
	return d.dependsOn
}

// SetDependsOn ... set depends on ..
func (d *DpllConfig) SetDependsOn(dependsOn []event.EventSource) {
	d.Lock()
	defer d.Unlock()
	d.dependsOn = dependsOn
}

// PTPState returns the DPLL clock lock state (FREERUN/LOCKED/HOLDOVER).
func (d *DpllConfig) PTPState() event.PTPState {
	d.RLock()
	defer d.RUnlock()
	return d.state
}

// SetPhaseOffset ...  set phaseOffset
// Measured phase offset values are fractional with 3-digit decimal places and shall be
// divided by DPLL_PIN_PHASE_OFFSET_DIVIDER to get integer part
// The units are picoseconds.
// We further divide it by 1000 to report nanoseconds
func (d *DpllConfig) SetPhaseOffset(phaseOffset int64) {
	d.Lock()
	defer d.Unlock()
	d.phaseOffset = phaseOffsetNanos(phaseOffset)
}

func phaseOffsetNanos(offset int64) int64 {
	return int64(math.Round(float64(offset / nl.DpllPhaseOffsetDivider / 1000)))
}

// SourceLost ... get source status
func (d *DpllConfig) SourceLost() bool {
	d.RLock()
	defer d.RUnlock()
	return d.sourceLost
}

// SetSourceLost ... set source status
func (d *DpllConfig) SetSourceLost(sourceLost bool) {
	d.Lock()
	defer d.Unlock()
	d.sourceLost = sourceLost
}

// SetHardwareConfigHandler sets the callback function to be invoked when device notifications are received.
// The handler receives all device notifications and is responsible for all matching logic.
func (d *DpllConfig) SetHardwareConfigHandler(handler func(devices []*nl.DoDeviceGetReply) error) {
	d.hardwareConfigHandler = handler
}

// PhaseOffset ... get phase offset
func (d *DpllConfig) PhaseOffset() int64 {
	d.RLock()
	defer d.RUnlock()
	return d.phaseOffset
}

func (d *DpllConfig) hasFlag(flag Flag) bool {
	return (d.flags & flag) == flag
}

func (d *DpllConfig) flagsToStrings() []string {
	result := make([]string, 0)
	if d.hasFlag(FlagNoFreqencyStatus) {
		result = append(result, "NoFrequencyStatus")
	}
	if d.hasFlag(FlagNoPhaseStatus) {
		result = append(result, "NoPhaseStatus")
	}
	if d.hasFlag(FlagNoPhaseOffset) {
		result = append(result, "NoPhaseOffset")
	}
	return result
}

func (d *DpllConfig) phaseOffsetStr() string {
	if d.hasFlag(FlagNoPhaseOffset) {
		return "UNKNOWN"
	}
	return fmt.Sprintf("%d", d.phaseOffset)
}

// FrequencyStatus ... get frequency status
func (d *DpllConfig) FrequencyStatus() int64 {
	d.RLock()
	defer d.RUnlock()
	return d.frequencyStatus
}

// PhaseStatus get phase status
func (d *DpllConfig) PhaseStatus() int64 {
	d.RLock()
	defer d.RUnlock()
	return d.phaseStatus
}

// Name ... name of the process
func (d *DpllConfig) Name() string {
	return event.DpllProcessName
}

// ConfigName ...
func (d *DpllConfig) ConfigName() string {
	return d.processConfig.ConfigName
}

// Conditions returns the action conditions for the DpllConfig process.
func (d *DpllConfig) Conditions() map[process.Action]process.Condition {
	return map[process.Action]process.Condition{}
}

// State returns the current process state of DpllConfig.
func (d *DpllConfig) State() process.State {
	d.RLock()
	defer d.RUnlock()
	return d.processState
}

// MarkDead records a failed start without overriding a running or stopping process.
func (d *DpllConfig) MarkDead() {
	process.MarkDead(&d.RWMutex, &d.processState)
}

// Profile returns the PTP profile associated with DpllConfig.
func (d *DpllConfig) Profile() *ptpv1.PtpProfile {
	return d.profile
}

// ClockType returns the clock type of DpllConfig.
func (d *DpllConfig) ClockType() event.ClockType {
	return d.processConfig.ClockType
}

// Stopped ... stopped
func (d *DpllConfig) Stopped() bool {
	st := d.State()
	return st == process.Stopped || st == process.Dead
}

// ExitCh ... exit channel
func (d *DpllConfig) ExitCh() chan struct{} {
	return d.stopCh
}

// hasGNSSSAsSource returns whether or not DPLL has GNSS as a source
func (d *DpllConfig) hasGNSSAsSource() bool {
	if d.dependsOn[0] == event.GNSS {
		return true
	}
	return false
}

// hasPPSAsSource returns whether or not DPLL has PPS as a source
func (d *DpllConfig) hasPPSAsSource() bool {
	return d.dependsOn[0] == event.PPS
}

// hasPTPAsSource returns whether or not DPLL has PTP as a source
func (d *DpllConfig) hasPTPAsSource() bool {
	return d.dependsOn[0] == event.PTP4l
}

// hasLeadingSource returns whether or not DPLL is a leading source
func (d *DpllConfig) hasLeadingSource() bool {
	return d.hasPTPAsSource() || d.hasGNSSAsSource()
}

// IFace returns the network interface associated with DpllConfig.
func (d *DpllConfig) IFace() string {
	d.RLock()
	defer d.RUnlock()
	return d.iface
}

// Stop stops DPLL monitoring.
func (d *DpllConfig) Stop() error {
	glog.Infof("stopping %s", d.Name())
	if d.requestStop() {
		d.wg.Wait()
		glog.Infof("Process %s terminated", d.Name())
	}
	return nil
}

func (d *DpllConfig) requestStop() bool {
	d.Lock()
	defer d.Unlock()
	// A dead process is intentionally stopped; the next start is not a recovery.
	if d.processState == process.Dead {
		d.processState = process.Stopped
	}
	if d.processState == process.Created || d.processState == process.Stopping || d.processState == process.Stopped || d.processState == process.Dead {
		return false
	}
	d.processState = process.Stopping
	d.closing = true
	d.stopHoldover()
	if d.stopCh != nil {
		close(d.stopCh)
	}
	if d.ticker != nil {
		d.ticker.Stop()
		glog.Infof("Ticker stopped %s", d.Name())
	}
	return true
}

// Wait joins the monitor, including its final publication, after starts are stopped.
func (d *DpllConfig) Wait() { d.wg.Wait() }

// SyncInitialState does a one-shot synchronous DPLL device dump and sends an
// initial state event. It must be called after NewDpll has set up the
// EventChannel. This closes the race window between profile application
// (which sends a Reset that wipes all DPLL event data) and the asynchronous
// MonitorDpllNetlink goroutine completing its own initial dump. Without this,
// hardware-slaved DPLLs (e.g. E830 CF cards) may be absent from the event
// data when the first SourceLost event from the leader DPLL arrives.
func (d *DpllConfig) SyncInitialState() {
	if d.apiType != NETLINK {
		return
	}
	if d.processConfig.EventChannel == nil {
		glog.Infof("SyncInitialState: EventChannel not set for %s, skipping", d.iface)
		return
	}
	conn, err := nl.Dial(nil)
	if err != nil {
		glog.Infof("SyncInitialState: failed to dial netlink for %s: %v", d.iface, err)
		return
	}
	defer conn.Close()
	replies, err := conn.DumpDeviceGet()
	if err != nil {
		glog.Infof("SyncInitialState: failed to dump DPLL devices for %s: %v", d.iface, err)
		return
	}
	glog.Infof("SyncInitialState: pre-populating DPLL state for %s (%d devices)", d.iface, len(replies))
	d.applyStateUpdate(replies, nil)
}

// ProcessStatus ... process status
func (d *DpllConfig) ProcessStatus(_ int64) {
}

func (d *DpllConfig) emitProcessStatus(status int64) {
	if d.processConfig.EventChannel == nil {
		return
	}
	d.processConfig.ProfileGeneration.Send(d.processConfig.EventChannel, event.ProcessStatusEvent(event.DPLL, d.processConfig.ConfigName, d.processConfig.ClockType, d.iface, status))
}

// Start begins DPLL monitoring.
func (d *DpllConfig) Start(_ context.Context) error {
	d.Lock()
	st := d.processState
	switch st {
	case process.Starting, process.Running:
		d.Unlock()
		return nil
	case process.Stopping:
		d.Unlock()
		return fmt.Errorf("%s is stopping", d.Name())
	case process.Stopped:
		d.hasMonitored = false
	}
	d.stopCh = make(chan struct{})
	d.closing = false
	d.processState = process.Starting
	d.wg.Add(1)
	d.Unlock()

	d.run()
	return nil
}

func (d *DpllConfig) run() {
	go func() {
		defer d.wg.Done()
		defer func() {
			if !d.processConfig.ProfileGeneration.Active() {
				d.requestStop() // Release any holdover worker even before ProcessManager calls Stop.
			}
			d.workers.Wait() // netlink has closed, so no new holdover work can be added
			// Decide the terminal state under one lock hold so Stop cannot interleave.
			d.Lock()
			if d.processState == process.Stopping {
				d.processState = process.Stopped
			} else {
				d.processState = process.Dead
			}
			d.Unlock()
			d.emitProcessStatus(0)
		}()
		d.MonitorDpll()
	}()
}

func (d *DpllConfig) monitorStarted() {
	d.Lock()
	if d.processState != process.Starting || !d.processConfig.ProfileGeneration.Active() {
		d.Unlock()
		return
	}
	recovered := d.hasMonitored
	d.processState = process.Running
	d.hasMonitored = true
	d.Unlock()
	if recovered && d.onRestart != nil {
		d.onRestart()
	}
	d.emitProcessStatus(1)
}

// WithRestartCallback reports when monitoring resumes after an unexpected exit.
func WithRestartCallback(callback func()) Option {
	return func(d *DpllConfig) { d.onRestart = callback }
}

// NewDpll ... create new DPLL process
func NewDpll(clockId uint64, localMaxHoldoverOffSet, localHoldoverTimeout, maxInSpecOffset uint64,
	iface string, dependsOn []event.EventSource, apiType dpllApiType, phaseOffsetPinFilter map[string]map[string]string,
	inSyncConditionTh uint64, inSyncConditionTimes uint64, dpllFlags Flag,
	processCfg config.ProcessConfig, nodeProfile *ptpv1.PtpProfile, options ...Option,
) *DpllConfig {
	glog.Infof("Calling NewDpll with clockId %x, localMaxHoldoverOffSet=%d, localHoldoverTimeout=%d, maxInSpecOffset=%d, iface=%s, phase offset pin filter=%v", clockId, localMaxHoldoverOffSet, localHoldoverTimeout, maxInSpecOffset, iface, phaseOffsetPinFilter)
	d := &DpllConfig{
		clockId:                clockId,
		LocalMaxHoldoverOffSet: localMaxHoldoverOffSet,
		LocalHoldoverTimeout:   localHoldoverTimeout,
		MaxInSpecOffset:        maxInSpecOffset,
		slope: func() float64 {
			return float64(localMaxHoldoverOffSet) / float64(localHoldoverTimeout)
		}(),
		timer:                    0,
		state:                    event.PTP_FREERUN,
		iface:                    iface,
		closing:                  false,
		sourceLost:               false,
		frequencyTraceable:       false,
		dependsOn:                dependsOn,
		ticker:                   time.NewTicker(monitoringInterval),
		apiType:                  apiType,
		phaseOffsetPinFilter:     phaseOffsetPinFilter,
		phaseOffset:              FaultyPhaseOffset,
		inSyncConditionThreshold: inSyncConditionTh,
		inSyncConditionTimes:     inSyncConditionTimes,
		flags:                    dpllFlags,
		processConfig:            processCfg,
		profile:                  nodeProfile,
	}

	for _, option := range options {
		if option != nil {
			option(d)
		}
	}
	if d.holdoverModel == nil {
		d.holdoverModel = defaultHoldoverModel(d.LocalMaxHoldoverOffSet, d.LocalHoldoverTimeout)
	}

	if d.flags != 0 {
		flagStrings := d.flagsToStrings()
		glog.Warningf("Partial monitoring detected for %s clockId %#x: %v", iface, clockId, flagStrings)
	}

	// time to reach maxnInSpecOffset
	d.timer = int64(math.Round(float64(d.MaxInSpecOffset) / d.slope))
	glog.Infof("slope %f ns/s, in spec offset %d ns, in spec timer %d /sec Max timer %d /s",
		d.slope, d.MaxInSpecOffset, d.timer, d.LocalHoldoverTimeout)
	if d.apiType != MOCK { // use mock type unit test DPLL
		d.setAPIType()
	}
	glog.Infof("api type %v", d.apiType)
	return d
}

func (d *DpllConfig) Slope() float64 {
	return d.slope
}

func (d *DpllConfig) Timer() int64 {
	return d.timer
}

// ActivePhaseOffsetPin checks whether the given pin is actively connected
// and feeds the relevant PPS DPLL matched by clock ID
func (d *DpllConfig) ActivePhaseOffsetPin(pin *nl.PinInfo) (int, bool) {
	if pin.ClockID != d.clockId {
		return -1, false
	}
	for i, p := range pin.ParentDevice {
		// Legacy behavior: An input pin was considered "connected" if it acted as a source.
		// New behavior: An input pin is the device synchronization source when its OperState is "active".
		// Note: In this scenario, the administrative state never exceeds "selectable".
		if (p.State != nl.PinStateConnected && p.Operstate != nl.PinOperstateActive) || p.Direction != nl.PinDirectionInput {
			glog.V(14).Infof("pin id %d parentID=%d skipped: direction=%s adminState=%s operstate=%s",
				pin.ID, p.ParentID, nl.GetPinDirection(p.Direction), nl.GetPinState(p.State), nl.GetPinOperstate(p.Operstate))
			continue
		}
		for _, dev := range d.devices {
			if dev.ID == p.ParentID && dev.ClockID == d.clockId && nl.GetDpllType(dev.Type) == "pps" {
				return i, true
			}
		}
	}
	return -1, false
}

// nlUpdateState updates DPLL state in the DpllConfig structure.
func (d *DpllConfig) nlUpdateState(devices []*nl.DoDeviceGetReply, pins []*nl.PinInfo) bool {
	valid := false

	for _, reply := range devices {
		if reply.ClockID == d.clockId {
			replyHr, err := nl.GetDpllStatusHR(reply, time.Now())
			if err != nil || reply.LockStatus == DPLL_INVALID {
				glog.Info("discarding on invalid lock status: ", replyHr)
				continue
			}
			glog.Info(string(replyHr), " ", d.iface)
			dpllType := nl.GetDpllType(reply.Type)
			lockChanged := false
			switch dpllType {
			case "eec":
				lockChanged = d.frequencyStatus != int64(reply.LockStatus)
				d.frequencyStatus = int64(reply.LockStatus)
				glog.Infof("%s (%#x) updating eec to %s (%d)", d.iface, d.clockId, stateName(d.frequencyStatus), d.frequencyStatus)
				valid = true
			case "pps":
				lockChanged = d.phaseStatus != int64(reply.LockStatus)
				d.phaseStatus = int64(reply.LockStatus)
				glog.Infof("%s (%#x) updating pps to %s (%d)", d.iface, d.clockId, stateName(d.phaseStatus), d.phaseStatus)
				valid = true
			default:
				glog.Infof("discarding irrelevant dpll type: %s, id %#x", dpllType, d.clockId)
			}
			// Log only the parents of the DPLL that changed (reply.ID), and only
			// when lock status actually changes. Otherwise SyncInitialState and
			// MonitorDpllNetlink's initial dump reprint the same EEC+PPS tables.
			if lockChanged {
				nl.LogPinTable(fmt.Sprintf("%s %s->%s", d.iface, dpllType, stateName(int64(reply.LockStatus))),
					reply.ClockID, reply.ID, reply.LockStatus)
			}
		}
	}
	for _, pin := range pins {
		if index, ok := d.ActivePhaseOffsetPin(pin); ok {
			d.phaseOffset = phaseOffsetNanos(pin.ParentDevice[index].PhaseOffset)
			glog.Info("setting phase offset to ", d.phaseOffset, " ns for clock id ", d.clockId, " iface ", d.iface)
			valid = true
		}
	}
	return valid
}

// applyStateUpdate atomically updates DPLL state from device/pin data and
// re-evaluates the state machine. The lock ensures no concurrent goroutine
// can observe or mutate a partially-updated DpllConfig.
func (d *DpllConfig) applyStateUpdate(devices []*nl.DoDeviceGetReply, pins []*nl.PinInfo) {
	d.Lock()
	defer d.Unlock()
	if !d.closing && d.processConfig.ProfileGeneration.Active() && d.nlUpdateState(devices, pins) {
		d.stateDecision()
	}
}

// monitorNtf receives a multicast unsolicited notification and
// calls dpll state updating function.
func (d *DpllConfig) monitorNtf(c *genetlink.Conn) error {
	for {
		msgs, _, err := c.Receive()
		if d.monitorStopping() {
			return nil
		}
		if err != nil {
			return err
		}
		devices, pins := []*nl.DoDeviceGetReply{}, []*nl.PinInfo{}
		for _, msg := range msgs {
			devices, pins = []*nl.DoDeviceGetReply{}, []*nl.PinInfo{}
			switch msg.Header.Command {
			case nl.DpllCmdDeviceChangeNtf:
				devices, err = nl.ParseDeviceReplies([]genetlink.Message{msg})
			case nl.DpllCmdPinChangeNtf:
				pins, err = nl.ParsePinReplies([]genetlink.Message{msg})
			default:
				glog.Info("unhandled dpll message", msg.Header.Command, msg.Data)
			}
			if err != nil {
				return err
			}
		}
		// Pass device notifications to hardwareconfig handler if present
		// All logic (clock ID matching, lock status checking) happens in hardwareconfig layer
		if d.monitorStopping() {
			return nil
		}
		if len(devices) > 0 && d.hardwareConfigHandler != nil {
			if err = d.hardwareConfigHandler(devices); err != nil {
				glog.Errorf("hardwareconfig handler error: %v", err)
			}
		}
		d.applyStateUpdate(devices, pins)
	}
}

func (d *DpllConfig) isNetLinkPresent() bool {
	conn, err := nl.Dial(nil)
	if err != nil {
		glog.Infof("failed to establish dpll netlink connection (%s): %s", d.iface, err)
		return false
	}
	conn.Close()
	return true
}

func (d *DpllConfig) setAPIType() {
	if d.isNetLinkPresent() {
		d.apiType = NETLINK
	} else {
		d.apiType = NONE
	}
}

func (d *DpllConfig) MonitorDpllMock() {
	glog.Info("starting dpll mock monitoring")

	d.applyStateUpdate([]*nl.DoDeviceGetReply{<-MockDpllReplies}, []*nl.PinInfo{})

	glog.Infof("closing dpll mock ")
}

// MonitorDpllNetlink monitors DPLL through netlink
func (d *DpllConfig) MonitorDpllNetlink() {
	generation := d.processConfig.ProfileGeneration
	ctx := context.Background()
	if generation != nil {
		ctx = generation.Context
	}
	for !d.monitorStopping() {
		retryDelay := 250 * time.Millisecond
		c, err := d.connectNetlinkMonitor()
		if err != nil {
			if d.monitorStopping() {
				break
			}
			glog.Warningf("failed to establish dpll netlink monitoring (%s): %v", d.iface, err)
			retryDelay = 2 * time.Second
		} else if d.monitorNetlinkConn(ctx, c) {
			glog.Infof("dpll monitoring exited, initiating redial (%s)", d.iface)
		} else {
			break
		}
		select {
		case <-d.stopCh:
		case <-ctx.Done():
		case <-time.After(retryDelay):
		}
	}
	glog.Infof("terminating netlink dpll monitoring (%s)", d.iface)
	if !generation.Active() || d.processConfig.EventChannel == nil {
		return
	}
	select {
	case d.processConfig.EventChannel <- generation.Stamp(event.Event{
		Source: event.DPLL, IFace: d.iface, CfgName: d.processConfig.ConfigName,
		ClockType: d.processConfig.ClockType, Time: time.Now().UnixMilli(), Reset: true,
	}):
	default:
		glog.Error("failed to send dpll event terminated event")
	}
}

func (d *DpllConfig) monitorStopping() bool {
	select {
	case <-d.stopCh:
		return true
	default:
		return !d.processConfig.ProfileGeneration.Active()
	}
}

func (d *DpllConfig) connectNetlinkMonitor() (_ *genetlink.Conn, err error) {
	// shortcut: setup calls must return before exit; make them cancelable if they stall retirement.
	conn, err := nl.Dial(nil)
	if err != nil {
		return nil, err
	}
	c := conn.GetGenetlinkConn()
	defer func() {
		if err != nil {
			d.closeNetlinkMonitor(c)
		}
	}()
	if d.monitorStopping() {
		return nil, context.Canceled
	}
	mcastID, found := conn.GetMcastGroupID(nl.DpllMCGRPMonitor)
	if !found {
		return nil, fmt.Errorf("multicast group %s not found", nl.DpllMCGRPMonitor)
	}
	replies, err := conn.DumpDeviceGet()
	if err != nil {
		return nil, err
	}
	if d.monitorStopping() {
		return nil, context.Canceled
	}
	d.devices = replies
	d.applyStateUpdate(replies, nil)
	if err = c.JoinGroup(mcastID); err != nil {
		return nil, err
	}
	d.monitorStarted()
	return c, nil
}

func (d *DpllConfig) monitorNetlinkConn(ctx context.Context, c *genetlink.Conn) bool {
	receiver, ctx := errgroup.WithContext(ctx)
	receiver.Go(func() error { return d.monitorNtf(c) })
	select {
	case <-d.stopCh:
	case <-ctx.Done(): // Profile generation canceled or receiver failed.
	}
	d.closeNetlinkMonitor(c) // Unblock Receive before joining the listener.
	err := receiver.Wait()
	if d.monitorStopping() {
		return false
	}
	if err != nil {
		glog.Error(err)
	}
	return true
}

func (d *DpllConfig) closeNetlinkMonitor(c *genetlink.Conn) {
	if err := c.Close(); err != nil {
		glog.Errorf("error closing DPLL netlink connection (%s): %v", d.iface, err)
	}
}

// MonitorDpll monitors DPLL on the discovered API, if any
func (d *DpllConfig) MonitorDpll() {
	fmt.Println(d.apiType)
	if d.apiType == MOCK {
		d.RLock()
		stopCh := d.stopCh
		d.RUnlock()
		if stopCh != nil {
			d.monitorStarted()
			<-stopCh
		}
		return
	} else if d.apiType == NETLINK {
		d.MonitorDpllNetlink()
	} else {
		glog.Errorf("dpll monitoring is not possible, netlink implementation is not present")
		return
	}
}

// tgmHoldover identifies the GNSS-leading clocks with a usable phase estimate.
func (d *DpllConfig) tgmHoldover() bool {
	return d.processConfig.ClockType == event.GM && d.hasGNSSAsSource() && !d.hasFlag(FlagNoPhaseOffset)
}

// stateDecision updates timing state with the DPLL mutex held.
func (d *DpllConfig) stateDecision() {
	dpllStatus := d.getDpllState()

	switch dpllStatus {
	case DPLL_FREERUN, DPLL_INVALID, DPLL_UNKNOWN:
		d.inSpec = false
		d.sourceLost = true
		glog.Infof("%s dpll with %s source is in FREERUN", d.iface, d.dependsOn[0])
		d.state = event.PTP_FREERUN
		d.phaseOffset = FaultyPhaseOffset

	case DPLL_HOLDOVER:
		switch {
		case !d.hasLeadingSource():
			d.state = event.PTP_FREERUN
			d.phaseOffset = FaultyPhaseOffset
			glog.Infof("non-leading DPLL %s is in holdover, reporting FREERUN", d.iface)
		case (!d.inSpec && (!d.tgmHoldover() || d.state != event.PTP_HOLDOVER)) ||
			(d.tgmHoldover() && d.LocalHoldoverTimeout == 0) ||
			(d.hasPTPAsSource() && math.Abs(float64(d.phaseOffset)) > float64(d.LocalMaxHoldoverOffSet)):
			glog.Infof("leading DPLL %s holdover out of spec (inSpec=%v, offset=%d, max=%d), state is FREERUN",
				d.iface, d.inSpec, d.phaseOffset, d.LocalMaxHoldoverOffSet)
			d.state = event.PTP_FREERUN
			d.phaseOffset = FaultyPhaseOffset
			d.sourceLost = true
		case d.holdoverStop == nil && !d.closing:
			stop := make(chan struct{})
			d.holdoverStop = stop
			d.state = event.PTP_HOLDOVER
			d.holdoverEstimate = d.phaseOffset
			glog.Infof("starting holdover (%s)", d.iface)
			d.workers.Go(func() { d.holdover(stop) })
		}
		if d.tgmHoldover() && d.state == event.PTP_HOLDOVER {
			d.sourceLost = true
			d.phaseOffset = d.holdoverEstimate
		}

	case DPLL_LOCKED_HO_ACQ, DPLL_LOCKED:
		if d.isOffsetInRange() {
			glog.Infof("%s dpll is locked, source is not lost, offset is in range, state is DPLL_%s", d.iface, stateName(dpllStatus))
			d.inSpec = true
			d.sourceLost = false
			d.state = event.PTP_LOCKED
		} else {
			glog.Infof("%s dpll is not in spec, state is DPLL_%s, offset is out of range, state is FREERUN", d.iface, stateName(dpllStatus))
			d.state = event.PTP_FREERUN
			d.inSpec = false
			d.phaseOffset = FaultyPhaseOffset
		}
	}
	if d.state != event.PTP_HOLDOVER {
		d.stopHoldover()
	}
	d.sendDpllEvent()
}

// sendDpllEvent snapshots DPLL state with the DPLL mutex held.
func (d *DpllConfig) sendDpllEvent() {
	if d.processConfig.EventChannel == nil {
		glog.Info("Skip event - dpll is not yet initialized")
		return
	}
	ppsStatus := 1
	if d.sourceLost {
		ppsStatus = 0
	}
	dpllData := &event.DPLLData{
		State:                    d.state,
		OutOfSpec:                !d.inSpec,
		SourceLost:               d.sourceLost, // Here source lost is either GNSS or PPS , nmea string lost is captured by ts2phc
		FrequencyTraceable:       d.frequencyTraceable,
		LeadingSource:            d.hasLeadingSource(),
		PPSStatus:                ppsStatus,
		InSyncConditionThreshold: d.inSyncConditionThreshold,
		InSyncConditionTimes:     d.inSyncConditionTimes,
		ToFreeRunThreshold:       d.LocalMaxHoldoverOffSet,
		MaxInSpecOffset:          d.MaxInSpecOffset,
		HoldoverDisabled:         d.LocalHoldoverTimeout == 0,
	}
	if !d.hasFlag(FlagNoFreqencyStatus) {
		dpllData.FrequencyStatus = utils.ToPtr[int64](d.frequencyStatus)
	}
	if !d.hasFlag(FlagNoPhaseStatus) {
		dpllData.PhaseStatus = utils.ToPtr[int64](d.phaseStatus)
	}
	if !d.hasFlag(FlagNoPhaseOffset) {
		dpllData.Offset = utils.ToPtr[int64](d.phaseOffset)
	}
	eventData := event.Event{
		Source:     event.DPLL,
		IFace:      d.iface,
		CfgName:    d.processConfig.ConfigName,
		ClockType:  d.processConfig.ClockType,
		Time:       time.Now().UnixMilli(),
		WriteToLog: true,
		Reset:      false,
		Data:       dpllData,
	}
	select {
	case d.processConfig.EventChannel <- d.processConfig.ProfileGeneration.Stamp(eventData):
		glog.Infof("dpll event sent for (%s): state %v, Offset %s, In spec %v, Source %v lost %v, On holdover %v",
			d.iface, d.state, d.phaseOffsetStr(), d.inSpec, d.dependsOn[0], d.sourceLost, d.holdoverStop != nil)
	default:
		glog.Errorf("DPLL EVENT CHANNEL FULL for %s[%s]: DROPPING event", d.iface, d.ConfigName())
	}
}

func (d *DpllConfig) getDpllState() int64 {
	switch {
	case d.hasPTPAsSource(), d.hasPPSAsSource():
		// 1PPS and T-BC time the PPS DPLL. EEC lock is independent and is
		// often unlocked on follower cards that take 1PPS from the leading NIC.
		return d.phaseStatus
	case d.hasFlag(FlagNoPhaseStatus):
		// Special case if there is no Phase Status (pps) for this DPLL
		return d.frequencyStatus
	case d.hasFlag(FlagNoFreqencyStatus):
		// Special case if there is no Frequency Status (eec) for this DPLL
		return d.phaseStatus
	default:
		// Normal case: Worst state of phase or frequency status
		return d.getWorseState(d.phaseStatus, d.frequencyStatus)
	}
}

// getStateQuality maps the state with relatively worse signal quality with
// a lower number for easy comparison
// Ref: ITU-T G.781 section 6.3.1 Auto selection operation
func (d *DpllConfig) getStateQuality() map[int64]float64 {
	return map[int64]float64{
		DPLL_UNKNOWN:       -1,
		DPLL_INVALID:       0,
		DPLL_FREERUN:       1,
		DPLL_HOLDOVER:      2,
		DPLL_LOCKED:        3,
		DPLL_LOCKED_HO_ACQ: 4,
	}
}

// getWorseState returns the state with worse signal quality
func (d *DpllConfig) getWorseState(pstate, fstate int64) int64 {
	sq := d.getStateQuality()
	if sq[pstate] < sq[fstate] {
		return pstate
	}
	return fstate
}

func (d *DpllConfig) stopHoldover() {
	if d.holdoverStop != nil {
		close(d.holdoverStop)
		d.holdoverStop = nil
	}
}

func (d *DpllConfig) expireHoldover() {
	d.inSpec = false
	d.state = event.PTP_FREERUN
	d.phaseOffset = FaultyPhaseOffset
	d.stopHoldover()
	d.sendDpllEvent()
}

func (d *DpllConfig) holdover(stop <-chan struct{}) {
	start := time.Now()
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	timeout := time.NewTimer(time.Duration(d.LocalHoldoverTimeout) * time.Second)
	defer timeout.Stop()
	glog.Infof("setting dpll holdover for max holdover %v", d.LocalHoldoverTimeout)
	for {
		select {
		case <-ticker.C:
			if d.advanceHoldover(stop, time.Since(start)) {
				return
			}
		case <-timeout.C:
			d.Lock()
			if d.holdoverStop != stop || !d.processConfig.ProfileGeneration.Active() {
				d.Unlock()
				return
			}
			if d.tgmHoldover() && d.LocalHoldoverTimeout != 0 {
				d.Unlock()
				if d.advanceHoldover(stop, time.Since(start)) {
					return
				}
				continue
			}
			glog.Infof("holdover timer %d expired", d.timer)
			d.expireHoldover()
			d.Unlock()
			return
		case <-stop:
			return
		}
	}
}

// advanceHoldover updates and reports one holdover sample.
// It returns true when the caller should stop the holdover loop, or false to continue.
func (d *DpllConfig) advanceHoldover(stop <-chan struct{}, elapsed time.Duration) bool {
	d.RLock()
	active := d.holdoverStop == stop && d.processConfig.ProfileGeneration.Active()
	d.RUnlock()
	if !active {
		return true
	}
	offset, err := d.holdoverModel.Estimate(elapsed)
	d.Lock()
	defer d.Unlock()
	// Relock (and even a new holdover) can occur during the estimate.
	if d.holdoverStop != stop || !d.processConfig.ProfileGeneration.Active() {
		return true
	}
	if err != nil || offset < 0 {
		d.expireHoldover()
		return true
	}
	d.phaseOffset = offset
	glog.Infof("(%s) time since holdover start %f, offset %d nanosecond", d.iface, elapsed.Seconds(), d.phaseOffset)
	if d.tgmHoldover() {
		if uint64(offset) > d.LocalMaxHoldoverOffSet {
			d.expireHoldover()
			return true
		}
		d.holdoverEstimate = offset
		d.inSpec = d.inSpec && uint64(offset) <= d.MaxInSpecOffset && elapsed.Seconds() <= float64(d.LocalHoldoverTimeout)
		d.state = event.PTP_HOLDOVER
	} else if d.hasGNSSAsSource() {
		if !d.frequencyTraceable && !d.isInSpecOffsetInRange() {
			d.expireHoldover()
			return true
		}
	} else {
		if !d.isInSpecOffsetInRange() {
			d.inSpec = false
		}
		d.state = event.PTP_HOLDOVER
	}
	d.sendDpllEvent()
	return false
}

func (d *DpllConfig) isMaxHoldoverOffsetInRange() bool {
	if d.hasFlag(FlagNoPhaseOffset) {
		// Special case when the DPLL has no reported phase offset
		return true
	}
	if d.phaseOffset <= int64(d.LocalMaxHoldoverOffSet) {
		return true
	}
	glog.Infof("in holdover- dpll offset is out of range:  max %d, current %d",
		d.LocalMaxHoldoverOffSet, d.phaseOffset)
	return false
}

func (d *DpllConfig) isInSpecOffsetInRange() bool {
	if d.hasFlag(FlagNoPhaseOffset) {
		// Special case when the DPLL has no reported phase offset
		return true
	}
	if d.phaseOffset <= int64(d.MaxInSpecOffset) {
		return true
	}
	glog.Infof("in holdover- dpll inspec offset is out of range:  max %d, current %d",
		d.MaxInSpecOffset, d.phaseOffset)
	return false
}

// isOffsetInRange returns true when the qualifying phase offset is within the
// DPLL holdover free-run bound: abs(phaseOffset) <= LocalMaxHoldoverOffSet,
// with an inclusive (<=) boundary consistent with isMaxHoldoverOffsetInRange.
// DPLL monitoring is used only by T-BC and T-GM clocks, whose locked/unlocked
// and in-spec/out-of-spec qualification is defined by the holdover parameters;
// the legacy maxOffsetThreshold window therefore contributes nothing here.
// GMThreshold.Min is deprecated and intentionally ignored.
func (d *DpllConfig) isOffsetInRange() bool {
	if d.hasFlag(FlagNoPhaseOffset) {
		// Special case when the DPLL has no reported phase offset
		return true
	}
	if math.Abs(float64(d.phaseOffset)) <= float64(d.LocalMaxHoldoverOffSet) {
		return true
	}
	glog.Infof("dpll offset out of range (holdover bound): max %d, current %d",
		d.LocalMaxHoldoverOffSet, d.phaseOffset)
	return false
}

// Index of DPLL being configured [0:EEC (DPLL0), 1:PPS (DPLL1)]
// Frequency State (EEC_DPLL)
// cat /sys/class/net/interface_name/device/dpll_0_state

func CalculateTimer(nodeProfile *ptpv1.PtpProfile) (int64, int64, int64, int64, bool) {
	var localMaxHoldoverOffSet uint64 = LocalMaxHoldoverOffSet
	var localHoldoverTimeout uint64 = LocalHoldoverTimeout
	var maxInSpecOffset uint64 = MaxInSpecOffset

	for k, v := range (*nodeProfile).PtpSettings {
		i, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			continue
		}
		if k == LocalMaxHoldoverOffSetStr {
			localMaxHoldoverOffSet = i
		}
		if k == LocalHoldoverTimeoutStr {
			localHoldoverTimeout = i
		}
		if k == MaxInSpecOffsetStr {
			maxInSpecOffset = i
		}
	}
	slope := float64(localMaxHoldoverOffSet) / float64(localHoldoverTimeout)
	inSpecTimer := int64(math.Round(float64(maxInSpecOffset) / slope))
	return int64(maxInSpecOffset), int64(localMaxHoldoverOffSet), int64(localHoldoverTimeout), inSpecTimer, false
}

// PtpSettingsDpllIgnoreKey returns the PtpSettings key to ignore DPLL for the given interface name:
func PtpSettingsDpllIgnoreKey(iface string) string {
	return fmt.Sprintf("dpll.%s.ignore", iface)
}

// PtpSettingsDpllFlagsKey returns the PtpSettings key to set DPLL behavioral flags for the given interface name:
func PtpSettingsDpllFlagsKey(iface string) string {
	return fmt.Sprintf("dpll.%s.flags", iface)
}
