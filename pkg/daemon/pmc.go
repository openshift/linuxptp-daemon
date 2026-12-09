package daemon

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/golang/glog"
	expect "github.com/google/goexpect"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	pmcPkg "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/pmc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/protocol"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
)

const (
	// defaultMonitorWaitInterval bounds how long the monitor loop will block waiting for a NOTIFY_PARENT_DATA_SET push
	// before it re-polls the parent data set on its own.
	defaultMonitorWaitInterval = 30 * time.Second
	monitorSubscribeTimeout    = 5 * time.Second
)

// NewPMCProcess creates a new PMC process instance for monitoring PTP events.
func NewPMCProcess(runID int, eventCh chan<- event.Event, clockType event.ClockType, nodeProfile *ptpv1.PtpProfile, waitInterval time.Duration) *PMCProcess {
	return &PMCProcess{
		configFileName:    fmt.Sprintf("ptp4l.%d.config", runID),
		messageTag:        fmt.Sprintf("[ptp4l.%d.config:{level}]", runID),
		monitorParentData: true,
		parentDSCh:        make(chan protocol.ParentDataSet, 10),
		eventCh:           eventCh,
		clockType:         clockType,
		waitInterval:      waitInterval,
		profile:           nodeProfile,
		conditions: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{
				Source:     event.PTP4l,
				ConfigName: fmt.Sprintf("ptp4l.%d.config", runID),
			},
		},
	}
}

// PMCProcess manages a PMC (PTP Management Client) process for monitoring PTP events.
type PMCProcess struct {
	lock              sync.RWMutex
	configFileName    string
	monitorPortState  bool
	monitorTimeSync   bool
	monitorParentData bool
	monitorCMLDS      bool
	parentDS          *protocol.ParentDataSet
	parentDSCh        chan protocol.ParentDataSet
	// waitInterval bounds how long expectWorker blocks on Expect before it re-polls the parent data set. This
	// guarantees the clock class metric recovers within one interval even if a NOTIFY_PARENT_DATA_SET push is never
	// delivered (observed on netdevsim after a link outage recovers).
	waitInterval      time.Duration
	stopCh            chan struct{}
	clockType         event.ClockType
	messageTag        string
	eventCh           chan<- event.Event
	profileGeneration *event.ProfileGeneration
	profile           *ptpv1.PtpProfile

	getMonitorFn func(string) (*expect.GExpect, <-chan error, error)
	processState process.State
	hasRun       bool // reached Running since the last intentional start
	conditions   map[process.Action]process.Condition
	wg           sync.WaitGroup
}

// Name returns the process name.
func (pmc *PMCProcess) Name() string {
	return event.PMCProcessName
}

// ConfigName ...
func (pmc *PMCProcess) ConfigName() string {
	return pmc.configFileName
}

// SyncInitialState ...
func (pmc *PMCProcess) SyncInitialState() {}

// Conditions returns the action conditions for the PMCProcess.
func (pmc *PMCProcess) Conditions() map[process.Action]process.Condition {
	return pmc.conditions
}

// State returns the current process state of PMCProcess.
func (pmc *PMCProcess) State() process.State {
	pmc.lock.RLock()
	defer pmc.lock.RUnlock()
	return pmc.processState
}

// Profile returns the PTP profile associated with PMCProcess.
func (pmc *PMCProcess) Profile() *ptpv1.PtpProfile {
	return pmc.profile
}

// ClockType returns the clock type of PMCProcess.
func (pmc *PMCProcess) ClockType() event.ClockType {
	return pmc.clockType
}

// MarkDead records a failed start without overriding a running or stopping process.
func (pmc *PMCProcess) MarkDead() {
	process.MarkDead(&pmc.lock, &pmc.processState)
}

// Stopped returns whether the process has not been started or has already exited.
func (pmc *PMCProcess) Stopped() bool {
	st := pmc.State()
	return st == process.Created || st == process.Stopped || st == process.Dead
}

// Stop signals the process to stop.
func (pmc *PMCProcess) Stop() error {
	pmc.lock.Lock()
	st := pmc.processState
	// A dead process is intentionally stopped; the next start is not a recovery.
	if st == process.Dead {
		pmc.processState = process.Stopped
	}
	if st == process.Created || st == process.Stopping || st == process.Stopped || st == process.Dead {
		pmc.lock.Unlock()
		return nil
	}
	pmc.processState = process.Stopping
	stopCh := pmc.stopCh
	pmc.lock.Unlock()
	if stopCh != nil {
		close(stopCh)
	}
	pmc.wg.Wait()
	return nil
}

// ProcessStatus processes status updates for the PMC process.
func (pmc *PMCProcess) ProcessStatus(status int64) {
	processStatus(event.PMCProcessName, pmc.messageTag, status)
}

// Start starts the PMC monitoring process.
func (pmc *PMCProcess) Start(_ context.Context) error {
	pmc.lock.Lock()
	st := pmc.processState
	switch st {
	case process.Starting, process.Running:
		pmc.lock.Unlock()
		return nil
	case process.Stopping:
		pmc.lock.Unlock()
		return fmt.Errorf("%s is stopping", pmc.Name())
	case process.Stopped:
		pmc.hasRun = false
	}
	pmc.stopCh = make(chan struct{})
	pmc.processState = process.Starting
	pmc.wg.Add(1)
	pmc.lock.Unlock()

	pmc.run()
	return nil
}

func (pmc *PMCProcess) run() {
	go func() {
		defer pmc.wg.Done()
		defer func() {
			// Decide the terminal state under one lock hold so Stop cannot interleave.
			pmc.lock.Lock()
			if pmc.processState == process.Stopping {
				pmc.processState = process.Stopped
			} else {
				pmc.processState = process.Dead
			}
			pmc.lock.Unlock()
			pmc.ProcessStatus(PtpProcessDown)
			sendProcessStatusEvent(pmc.profileGeneration, pmc.eventCh, event.PMC, pmc.configFileName, pmc.clockType, "", PtpProcessDown)
		}()
		if pmc.State() != process.Starting || !pmc.profileGeneration.Active() {
			return
		}
		_ = pmc.Monitor()
	}()
}

// workerSignal represents a signal from the expectWorker to the main monitor loop
type workerSignal struct {
	err            error
	restartProcess bool
}

func (pmc *PMCProcess) poll(doneCh <-chan struct{}) {
	select {
	case <-pmc.stopCh:
		return
	case <-doneCh:
		return
	default:
	}

	parentDS, err := pmcPkg.GetParentDS(pmc.configFileName)
	if err != nil {
		glog.Error("pmc poll failure ", err)
		return
	}

	select {
	case pmc.parentDSCh <- parentDS:
	case <-doneCh:
	}
}

func (pmc *PMCProcess) monitor() error {
	var exp *expect.GExpect
	var r <-chan error
	var err error
	if pmc.getMonitorFn != nil {
		exp, r, err = pmc.getMonitorFn(pmc.configFileName)
		r = utils.ExpectCompletion(r)
	} else {
		exp, r, err = pmcPkg.GetPMCMontior(pmc.configFileName, pmc.stopCh)
	}
	if err != nil {
		if exp != nil {
			utils.CloseExpect(exp, r)
		}
		return err
	}

	doneCh := make(chan struct{})
	workerCh := make(chan workerSignal, 5)
	var workers sync.WaitGroup
	defer func() {
		close(doneCh)
		utils.CloseExpect(exp, r)
		workers.Wait()
	}()

	subscription := protocol.SubscribedEvents{
		Duration:            -1,
		NotifyPortState:     pmc.monitorPortState,
		NotifyTimeSync:      pmc.monitorTimeSync,
		NotifyParentDataSet: pmc.monitorParentData,
		NotifyCmlds:         pmc.monitorCMLDS,
	}
	subscribed := make(chan error, 1)
	workers.Go(func() { subscribed <- pmcPkg.SetSubscribedEvents(exp, subscription) })
	select {
	case err = <-subscribed:
		if err != nil {
			return fmt.Errorf("subscribing to PMC events: %w", err)
		}
	case <-pmc.stopCh:
		return nil
	case <-r:
		return fmt.Errorf("PMC exited before confirming its subscription")
	case <-time.After(monitorSubscribeTimeout):
		return fmt.Errorf("timed out confirming PMC subscription")
	}
	pmc.lock.Lock()
	if pmc.processState == process.Stopping || !pmc.profileGeneration.Active() {
		pmc.lock.Unlock()
		return nil
	}
	pmc.processState = process.Running
	if pmc.hasRun {
		processRestartCounter(pmc.Name(), pmc.ConfigName()).Inc()
	}
	pmc.hasRun = true
	pmc.lock.Unlock()
	pmc.ProcessStatus(PtpProcessUp)
	sendProcessStatusEvent(pmc.profileGeneration, pmc.eventCh, event.PMC, pmc.configFileName, pmc.clockType, "", PtpProcessUp)
	workers.Go(func() { pmc.expectWorker(exp, pmc.parentDSCh, workerCh, doneCh, &workers) })

	for {
		select {
		case <-r:
			glog.Warningf("PMC monitoring process exited")
			return fmt.Errorf("PMC needs to restart")
		case <-pmc.stopCh:
			return nil
		case parentDS := <-pmc.parentDSCh:
			pmc.handleParentDS(parentDS)
		case signal := <-workerCh:
			if signal.restartProcess {
				glog.Warningf("PMC process exited (%v)", signal.err)
				return fmt.Errorf("PMC needs to restart")
			}
		}
	}
}

func (pmc *PMCProcess) expectWorker(exp *expect.GExpect, parentDSCh chan<- protocol.ParentDataSet, signalCh chan<- workerSignal, doneCh <-chan struct{}, workers *sync.WaitGroup) {
	expectTimeout := pmc.waitInterval
	if expectTimeout <= 0 {
		expectTimeout = defaultMonitorWaitInterval
	}

	for {
		select {
		case <-pmc.stopCh:
			return
		case <-doneCh:
			return
		default:
		}

		workers.Go(func() { pmc.poll(doneCh) }) // Check if anything changed while handling the last message
		_, matches, expectErr := exp.Expect(pmcPkg.GetMonitorRegex(pmc.monitorParentData), expectTimeout)

		if expectErr != nil {
			if _, ok := expectErr.(expect.TimeoutError); ok {
				continue
			} else if strings.Contains(expectErr.Error(), "EOF") || strings.Contains(expectErr.Error(), "exit") {
				signalCh <- workerSignal{err: expectErr, restartProcess: true}
				return
			}
			glog.Warningf("expectWorker: unexpected error from Expect: %v", expectErr)
			continue
		}

		if len(matches) > 0 && strings.Contains(matches[0], "PARENT_DATA_SET") {
			processedMessage, procErr := protocol.ProcessMessage[protocol.ParentDataSet](matches)
			if procErr != nil {
				glog.Warningf("failed to process message for PARENT_DATA_SET: %s", procErr)
			} else {
				select {
				case parentDSCh <- *processedMessage:
				case <-doneCh:
					return
				}
			}
		}

	}
}

func (pmc *PMCProcess) handleParentDS(parentDS protocol.ParentDataSet) {
	if pmc.parentDS != nil && pmc.parentDS.Equal(&parentDS) {
		glog.V(14).Infof("ParentDataSet unchanged, skipping processing for %s", pmc.configFileName)
		return
	}
	glog.Info(parentDS.String())
	pmc.parentDS = &parentDS

	select {
	case pmc.eventCh <- pmc.profileGeneration.Stamp(event.Event{
		Source:    event.PMC,
		CfgName:   pmc.configFileName,
		ClockType: pmc.clockType,
		Time:      time.Now().UnixMilli(),
		Data:      &event.ParentDSData{ParentDataSet: parentDS},
	}):
	default:
		glog.Warning("event channel full, dropping ParentDS update")
	}
}

// Monitor continuously monitors the PMC process and handles restarts.
func (pmc *PMCProcess) Monitor() error {
	err := pmc.monitor()
	if err != nil {
		select {
		case <-pmc.stopCh:
			glog.Info("PMC Monitor stopping gracefully")
			return nil
		default:
			glog.Infof("pmc process hit an issue (%s)", err)
			return err
		}
	}
	return err
}

// ExitCh returns the exit channel for the process.
func (pmc *PMCProcess) ExitCh() chan struct{} {
	return pmc.stopCh
}
