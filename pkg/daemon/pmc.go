package daemon

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	fbprotocol "github.com/facebook/time/ptp/protocol"
	"github.com/golang/glog"
	expect "github.com/google/goexpect"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	pmcPkg "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/pmc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/protocol"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
)

const (
	// PMCProcessName is the name identifier for PMC processes
	PMCProcessName = "pmc"
	pollTimeout    = 5 * time.Minute
)

// NewPMCProcess creates a new PMC process instance for monitoring PTP events.
func NewPMCProcess(runID int, eventHandler *event.EventHandler, clockType string) *PMCProcess {
	return &PMCProcess{
		configFileName:    fmt.Sprintf("ptp4l.%d.config", runID),
		messageTag:        fmt.Sprintf("[ptp4l.%d.config:{level}]", runID),
		monitorParentData: true,
		parentDSCh:        make(chan protocol.ParentDataSet, 10),
		exitCh:            make(chan struct{}),
		eventHandler:      eventHandler,
		clockType:         clockType,
		getMonitorFn:      pmcPkg.GetPMCMontior,
	}
}

// PMCProcess manages a PMC (PTP Management Client) process for monitoring PTP events.
type PMCProcess struct {
	lock              sync.Mutex
	configFileName    string
	stopped           bool
	started           bool
	work              sync.WaitGroup
	monitorPortState  bool
	monitorTimeSync   bool
	monitorParentData bool
	monitorCMLDS      bool
	parentDS          *protocol.ParentDataSet
	parentDSCh        chan protocol.ParentDataSet
	exitCh            chan struct{}
	clockType         string
	c                 net.Conn // guarded by lock
	messageTag        string
	eventHandler      *event.EventHandler

	getMonitorFn func(string, <-chan struct{}) (*expect.GExpect, <-chan error, error)
}

// setConn sets the socket connection under lock, closing the previous one if it exists.
func (pmc *PMCProcess) setConn(c net.Conn) {
	pmc.lock.Lock()
	oldConn := pmc.c
	pmc.c = c
	pmc.lock.Unlock()
	if oldConn != nil && oldConn != c {
		if err := oldConn.Close(); err != nil {
			glog.Warningf("failed to close old pmc connection: %v", err)
		}
	}
}

// Name returns the process name.
func (pmc *PMCProcess) Name() string {
	return PMCProcessName
}

// Stopped returns whether the process has been stopped.
func (pmc *PMCProcess) Stopped() bool {
	pmc.lock.Lock()
	defer pmc.lock.Unlock()
	return pmc.stopped
}

// CmdStop signals the process to stop.
func (pmc *PMCProcess) CmdStop() {
	pmc.lock.Lock()
	defer pmc.lock.Unlock()
	if !pmc.stopped {
		pmc.stopped = true
		close(pmc.exitCh)
	}
}

// Wait joins the monitor and all PMC polls from its last session.
func (pmc *PMCProcess) Wait() { pmc.work.Wait() }

// CmdInit initializes the process state.
func (pmc *PMCProcess) CmdInit() {
}

// ProcessStatus processes status updates for the PMC process.
func (pmc *PMCProcess) ProcessStatus(c net.Conn, status int64) {
	processStatus(c, PMCProcessName, pmc.messageTag, status)
}

func btof(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func (pmc *PMCProcess) getMonitorSubcribeCommand() string {
	return fmt.Sprintf(
		"SET SUBSCRIBE_EVENTS_NP duration -1 "+
			"NOTIFY_PORT_STATE %s "+
			"NOTIFY_TIME_SYNC %s "+
			"NOTIFY_PARENT_DATA_SET %s "+
			"NOTIFY_CMLDS %s",
		btof(pmc.monitorPortState),
		btof(pmc.monitorTimeSync),
		btof(pmc.monitorParentData),
		btof(pmc.monitorCMLDS),
	)
}

// EmitClockClassLogs emits clock class change logs via the EventHandler's connection.
func (pmc *PMCProcess) EmitClockClassLogs() {
	pmc.eventHandler.EmitClockClass(pmc.configFileName)
}

// CmdRun starts the PMC monitoring process.
func (pmc *PMCProcess) CmdRun(stdToSocket bool) {
	pmc.lock.Lock()
	defer pmc.lock.Unlock()
	if pmc.stopped || pmc.started {
		return
	}
	pmc.started = true
	pmc.work.Go(func() {
		defer pmc.setConn(nil)
		var c net.Conn
		if stdToSocket {
			for !pmc.Stopped() {
				var err error
				if c, err = dialSocket(); err == nil {
					break
				}
			}
		}
		_ = pmc.Monitor(c)
	})
}

// workerSignal represents a signal from the expectWorker to the main monitor loop
type workerSignal struct {
	err            error
	restartProcess bool
}

func (pmc *PMCProcess) poll(done <-chan struct{}) {
	select {
	case <-pmc.exitCh:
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
	case <-done:
	}
}

func (pmc *PMCProcess) monitor(conn net.Conn) error {
	if conn != nil {
		pmc.setConn(conn)
	}

	exp, r, err := pmc.getMonitorFn(pmc.configFileName, pmc.exitCh)
	if err != nil {
		if exp != nil {
			utils.CloseExpect(exp, r)
		}
		return err
	}

	doneCh := make(chan struct{})
	workerDone := make(chan struct{})
	defer func() {
		close(doneCh)
		utils.CloseExpect(exp, r)
		<-workerDone
	}()

	subscribeCmd := pmc.getMonitorSubcribeCommand()
	glog.Infof("Sending '%s' to pmc", subscribeCmd)
	exp.Send(subscribeCmd + "\n")

	workerCh := make(chan workerSignal, 5)

	go func() {
		defer close(workerDone)
		pmc.expectWorker(exp, pmc.parentDSCh, workerCh, doneCh)
	}()

	for {
		select {
		case <-r:
			glog.Warningf("PMC monitoring process exited")
			return fmt.Errorf("PMC needs to restart")
		case <-pmc.exitCh:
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

func (pmc *PMCProcess) expectWorker(exp *expect.GExpect, parentDSCh chan<- protocol.ParentDataSet, signalCh chan<- workerSignal, doneCh <-chan struct{}) {
	for {
		select {
		case <-pmc.exitCh:
			return
		case <-doneCh:
			return
		default:
		}

		pmc.poll(doneCh)
		_, matches, expectErr := exp.Expect(pmcPkg.GetMonitorRegex(pmc.monitorParentData), -1)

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
		glog.Infof("ParentDataSet unchanged, skipping processing for %s", pmc.configFileName)
		return
	}

	glog.Info(parentDS.String())
	oldParentDS := pmc.parentDS
	pmc.parentDS = &parentDS

	if pmc.eventHandler == nil {
		return
	}
	if pmc.clockType == TBC {
		pmc.eventHandler.UpdateUpstreamParentDataSet(parentDS)
	} else if oldParentDS == nil || oldParentDS.GrandmasterClockClass != parentDS.GrandmasterClockClass {
		pmc.eventHandler.AnnounceClockClass(
			fbprotocol.ClockClass(parentDS.GrandmasterClockClass),
			fbprotocol.ClockAccuracy(parentDS.GrandmasterClockAccuracy),
			pmc.configFileName,
			event.ClockType(pmc.clockType),
		)
	}
}

// Monitor continuously monitors the PMC process and handles restarts.
func (pmc *PMCProcess) Monitor(c net.Conn) error {
	for !pmc.Stopped() {
		err := pmc.monitor(c)
		if err != nil {
			select {
			case <-pmc.exitCh:
				glog.Info("PMC Monitor stopping gracefully")
				return nil
			default:
				glog.Info("pmc process hit an issue (%s). restarting...", err)
				continue
			}
		}
		return err
	}
	return nil
}

// ExitCh returns the exit channel for the process.
func (pmc *PMCProcess) ExitCh() chan struct{} {
	return pmc.exitCh
}

// MonitorProcess is a placeholder for process monitoring configuration.
func (pmc *PMCProcess) MonitorProcess(_ config.ProcessConfig) {
}
