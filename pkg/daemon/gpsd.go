package daemon

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/golang/glog"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/leap"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ublox"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	gpsdlib "github.com/stratoberry/go-gpsd"
)

const (
	GNSSMONITOR_INTERVAL = 1 * time.Second
)

type filteringStderrWriter struct{}

func (w *filteringStderrWriter) Write(p []byte) (n int, err error) {
	if bytes.Contains(p, []byte("Inappropriate ioctl for device")) {
		// Suppress this error
		return len(p), nil
	}
	// Write all other output to the real stderr (container logs)
	return os.Stderr.Write(p)
}

type GPSD struct {
	name                 string
	execMutex            sync.RWMutex
	cmdLine              string
	cmd                  ProcessCmd
	serialPort           string
	stopCh               chan struct{}
	stopped              bool
	noFixStateOccurrence int // number of times no fix state has occurred
	offset               int64
	lastNavStatus        *ublox.NavStatus
	lastNavClock         *ublox.NavClock
	processConfig        config.ProcessConfig
	gmInterface          string
	messageTag           string
	gnssInitConfig       *ublox.InitConfig      // optional HardwareConfig GNSS configuration
	gnssResultsFn        func(results []string) // callback to store GNSS init results
	gpsdSession          *gpsdlib.Session
	gpsdDoneCh           chan bool
	sourceLost           bool
	monitorCtx           context.Context
	monitorCancel        context.CancelFunc
	eventCh              chan event.Event
	// cmdRunner executes an external command; defaults to exec.CommandContext and
	// can be overridden in tests to inject a fake command.
	cmdRunner  func(ctx context.Context, name string, args ...string) *exec.Cmd
	state      process.State
	hasRun     bool // reached Running since the last intentional start
	profile    *ptpv1.PtpProfile
	conditions map[process.Action]process.Condition
	wg         sync.WaitGroup
}

// NewGpsdProcess creates a new GPSD process instance.
func NewGpsdProcess(serialPort string, gmInterface string, messageTag string, gnssInitConfig *ublox.InitConfig, gnssResultsFn func(results []string), nodeProfile *ptpv1.PtpProfile, eventCh chan event.Event, processCfg config.ProcessConfig) process.Process {
	monitorCtx, monitorCancel := context.WithCancel(context.Background())

	cmdLine := fmt.Sprintf("/usr/local/sbin/%s -p -n -S 2947 -N %s", event.GpsdProcessName, serialPort)
	cmdLine = addScheduling(nodeProfile, cmdLine)
	args := strings.Split(cmdLine, " ")

	if processCfg.EventChannel == nil && eventCh != nil {
		processCfg.EventChannel = eventCh
	}

	return &GPSD{
		name:           event.GpsdProcessName,
		cmdLine:        cmdLine,
		cmd:            NewExecCmd(exec.Command(args[0], args[1:]...)),
		serialPort:     serialPort,
		gmInterface:    gmInterface,
		stopped:        false,
		messageTag:     messageTag,
		gnssInitConfig: gnssInitConfig,
		gnssResultsFn:  gnssResultsFn,
		cmdRunner:      exec.CommandContext,
		monitorCtx:     monitorCtx,
		monitorCancel:  monitorCancel,
		eventCh:        eventCh,
		processConfig:  processCfg,
		profile:        nodeProfile,
		conditions:     map[process.Action]process.Condition{},
	}
}

// Name returns the process name.
func (g *GPSD) Name() string {
	return g.name
}

// Conditions returns the action conditions for the GPSD process.
func (g *GPSD) Conditions() map[process.Action]process.Condition {
	return g.conditions
}

// Profile returns the PTP profile associated with the GPSD process.
func (g *GPSD) Profile() *ptpv1.PtpProfile {
	return g.profile
}

// SerialPort returns the configured GNSS serial port.
func (g *GPSD) SerialPort() string {
	return g.serialPort
}

// ConfigName returns the configuration name associated with this GPSD process.
func (g *GPSD) ConfigName() string {
	return g.processConfig.ConfigName
}

// SyncInitialState is a no-op because GPSD has no initial state to synchronize.
func (g *GPSD) SyncInitialState() {}

// gnssClockType returns the configured GNSS clock type, defaulting to GM.
func (g *GPSD) gnssClockType() event.ClockType {
	if g.processConfig.ClockType != "" {
		return g.processConfig.ClockType
	}
	return event.GM
}

// sendGNSSEvent forwards a GNSS event without blocking the monitoring loop.
func (g *GPSD) sendGNSSEvent(ev event.Event) {
	var ch chan<- event.Event = g.eventCh
	if ch == nil {
		ch = g.processConfig.EventChannel
	}
	select {
	case ch <- g.processConfig.ProfileGeneration.Stamp(ev):
	default:
		glog.Errorf("GNSS EVENT CHANNEL FULL for %s: DROPPING event", g.ConfigName())
	}
}

// ClockType returns the clock type for GPSD (always GM).
func (g *GPSD) ClockType() event.ClockType {
	return event.GM
}

// State returns the current process state of GPSD.
func (g *GPSD) State() process.State {
	g.execMutex.RLock()
	defer g.execMutex.RUnlock()
	return g.state
}

// setState updates the process state while holding the state mutex.
func (g *GPSD) setState(s process.State) {
	g.execMutex.Lock()
	g.state = s
	g.execMutex.Unlock()
}

// MarkDead records a failed start without overriding a running or stopping process.
func (g *GPSD) MarkDead() {
	process.MarkDead(&g.execMutex, &g.state)
}

// Stop terminates GPSD and waits for its monitoring goroutines to exit.
func (g *GPSD) Stop() error {
	glog.Infof("stopping %s...", g.name)
	g.execMutex.Lock()
	st := g.state
	if st == process.Created || st == process.Stopping || st == process.Stopped {
		g.execMutex.Unlock()
		glog.Infof("%s is already stopped", g.name)
		return nil
	}
	g.state = process.Stopping
	cmd := g.cmd
	stopCh := g.stopCh
	cancel := g.monitorCancel
	g.execMutex.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	if cancel != nil {
		cancel()
	}
	var signalErr error
	if st == process.Running && cmd != nil {
		glog.Infof("Sending TERM to PID: %d", cmd.Pid())
		if err := terminateChild(g.name, cmd); err != nil {
			signalErr = fmt.Errorf("process %s (%d) failed to terminate: %w", g.name, cmd.Pid(), err)
		}
	}
	glog.Info("GPSD: waiting for all child routines to exit")
	g.wg.Wait()
	g.setState(process.Stopped)
	return signalErr
}

// resetSerialPort resets the serial device to a sane state before starting gpsd.
// On platforms where GNSS is connected via UART (e.g. HPE), an abrupt gpsd
// termination can leave the UART in a dirty state that prevents a new gpsd
// instance from communicating with the GNSS module. Running "stty sane" clears
// that state. The reset is unconditional — it is also harmless on platforms
// with USB-connected GNSS devices.
// If serialPort is empty the reset is skipped with a warning.
// A reset failure is logged as a warning but never blocks gpsd startup.
func (g *GPSD) resetSerialPort(ctx context.Context) error {
	if g.serialPort == "" {
		glog.Warningf("gpsd: no serial port configured, skipping device reset before gpsd start")
		return nil
	}
	out, err := g.cmdRunner(ctx, "stty", "-F", g.serialPort, "sane").CombinedOutput()
	if err != nil {
		return fmt.Errorf("stty -F %s sane: %w (output: %s)", g.serialPort, err, strings.TrimSpace(string(out)))
	}
	glog.Infof("gpsd: serial port %s reset to sane state", g.serialPort)
	return nil
}

// ProcessStatus reports the GPSD process status through the configured message tag.
func (g *GPSD) ProcessStatus(status int64) {
	processStatus(g.name, g.messageTag, status)
}

// run starts GPSD and waits for the child process to exit in a worker goroutine.
func (g *GPSD) run() {
	go func() {
		defer g.wg.Done()
		defer func() {
			// Only Stop publishes Stopped, after joining both workers.
			g.execMutex.Lock()
			stopping := g.state == process.Stopping
			if !stopping {
				g.state = process.Dead
			}
			g.execMutex.Unlock()
			if stopping {
				glog.Infof("Process %s terminated", g.name)
			} else {
				glog.Infof("Process %s exited unexpectedly", g.name)
			}
			g.ProcessStatus(PtpProcessDown)
			sendProcessStatusEvent(g.processConfig.ProfileGeneration, g.eventCh, event.GPSD, cfgNameFromMessageTag(g.messageTag), g.ClockType(), g.gmInterface, PtpProcessDown)
		}()

		g.execMutex.RLock()
		cmd := g.cmd
		g.execMutex.RUnlock()
		if cmd == nil {
			glog.Errorf("run() nil cmd for %s", g.Name())
			return
		}

		glog.Infof("Starting %s...", g.Name())
		glog.Infof("%s cmd: %s", g.Name(), g.cmdLine)
		cmd.SetStderr(&filteringStderrWriter{})
		if resetErr := g.resetSerialPort(g.monitorCtx); resetErr != nil {
			glog.Warningf("gpsd: proceeding with start despite serial port reset failure: %v", resetErr)
		}
		// Startup and Stop compete to own the GPSD child.
		g.execMutex.Lock()
		if g.state == process.Stopping || g.monitorCtx.Err() != nil {
			g.execMutex.Unlock()
			return
		}
		err := cmd.Start()
		if err != nil {
			g.execMutex.Unlock()
			glog.Errorf("run() error starting %s: %v", g.Name(), err)
			return
		}
		g.state = process.Running
		if g.hasRun && g.monitorCtx.Err() == nil && g.processConfig.ProfileGeneration.Active() {
			processRestartCounter(g.Name(), g.ConfigName()).Inc()
		}
		g.hasRun = true
		g.execMutex.Unlock()
		g.ProcessStatus(PtpProcessUp)
		sendProcessStatusEvent(g.processConfig.ProfileGeneration, g.eventCh, event.GPSD, cfgNameFromMessageTag(g.messageTag), g.ClockType(), g.gmInterface, PtpProcessUp)

		err = cmd.Wait()
		if err != nil {
			glog.Errorf("run() error waiting for %s: %v", g.Name(), err)
		}
	}()
}

// Start starts the GPSD process.
func (g *GPSD) Start(ctx context.Context) error {
	g.execMutex.Lock()
	st := g.state
	switch st {
	case process.Starting, process.Running:
		g.execMutex.Unlock()
		glog.Infof("%s is already running", g.name)
		return nil
	case process.Stopping:
		g.execMutex.Unlock()
		return fmt.Errorf("%s is stopping", g.name)
	case process.Stopped:
		g.hasRun = false
	}
	g.stopCh = make(chan struct{})
	if g.cmd != nil {
		g.cmd = g.cmd.Clone()
	}
	startGNSS := st == process.Created || st == process.Stopped
	// Reserve the workers before Stop can acquire execMutex and wait.
	g.wg.Add(1)
	if startGNSS {
		g.wg.Add(1)
		g.monitorCancel()
		g.monitorCtx, g.monitorCancel = context.WithCancel(ctx)
	}
	g.state = process.Starting
	g.execMutex.Unlock()

	g.run()
	if startGNSS {
		g.monitorGNSSEventsWithUblox()
	}
	return nil
}

// monitorGNSSEventsWithUblox monitors typed GNSS messages from ubxtool.
func (g *GPSD) monitorGNSSEventsWithUblox() {
	go func() {
		defer g.wg.Done()
		defer g.sendGNSSEvent(event.Event{
			Source:    event.GNSS,
			CfgName:   g.ConfigName(),
			ClockType: g.gnssClockType(),
			Time:      time.Now().UnixMilli(),
			Reset:     true,
		})

		for g.monitorCtx.Err() == nil {
			ublx, err := ublox.NewUbloxContext(g.monitorCtx, g.gnssInitConfig)
			if g.monitorCtx.Err() != nil {
				ublx.UbloxPollStop()
				return
			}
			if ublx != nil && len(ublx.InitResults()) > 0 && g.gnssResultsFn != nil {
				g.gnssResultsFn(ublx.InitResults())
			}
			if err != nil {
				glog.Errorf("failed to initialize GNSS monitoring via ublox %s", err)
				g.execMutex.RLock()
				stopCh := g.stopCh
				g.execMutex.RUnlock()
				select {
				case <-g.monitorCtx.Done():
					return
				case <-stopCh:
					return
				case <-time.After(GNSSMONITOR_INTERVAL):
					continue
				}
			}
			err = g.pollForMessages(ublx)
			ublx.UbloxPollStop()
			if err == nil {
				return
			}
			glog.Errorf("Retrying ubxtool monitor loop: %s", err)
		}
	}()
}

// pollForMessages receives typed UBX messages and processes GNSS status.
func (g *GPSD) pollForMessages(ublx *ublox.UBlox) error {
	ticker := time.NewTicker(GNSSMONITOR_INTERVAL)
	defer ticker.Stop()
	g.resetiTOWMatch()
	subscription := ublx.Subscribe(g.monitorCtx,
		ublox.NavClockType,
		ublox.NavStatusType,
		ublox.NavTimeLsType,
	)
	defer subscription.Cancel()
	ublx.UbloxPollInit()
	missedTickers := 0
	iTOWEventSinceLastTick := false
	g.execMutex.RLock()
	stopCh := g.stopCh
	g.execMutex.RUnlock()

	for {
		select {
		case <-ticker.C:
			if iTOWEventSinceLastTick {
				missedTickers = 0
			} else {
				missedTickers++
				if missedTickers > 3 {
					g.resetiTOWMatch()
					ublx.UbloxPollReset()
					missedTickers = 0
				}
			}
			iTOWEventSinceLastTick = false
			ublx.UbloxPollInit()
		case message, ok := <-subscription.Messages:
			if !ok {
				return fmt.Errorf("ubxtool subscription channel closed unexpectedly")
			}
			if g.processGNSSMessage(message) {
				iTOWEventSinceLastTick = true
			}
		case <-g.monitorCtx.Done():
			return nil
		case <-stopCh:
			return nil
		}
	}
}

// processGNSSMessage applies one typed ublox message. NAV-CLOCK and NAV-STATUS
// are emitted only after matching iTOW values; TIMELS is forwarded immediately.
func (g *GPSD) processGNSSMessage(message ublox.Message) bool {
	switch payload := message.Payload.(type) {
	case ublox.NavStatus:
		g.lastNavStatus = &payload
	case ublox.NavClock:
		g.lastNavClock = &payload
	case ublox.TimeLs:
		g.processTimeLs(payload)
		return false
	default:
		return false
	}
	return g.checkForiTOWCorrelation()
}

// processTimeLs forwards leap-second data to the leap manager when available.
func (g *GPSD) processTimeLs(timels ublox.TimeLs) {
	if manager := leap.GetManager(); manager != nil {
		select {
		case manager.UbloxLsInd <- leap.TimeLsIndication{TimeLs: timels, ProfileGenerationID: g.processConfig.ProfileGeneration.ID()}:
		case <-time.After(100 * time.Millisecond):
			glog.Infof("failed to send leap event updates")
		}
	}
}

// resetiTOWMatch clears NAV-STATUS and NAV-CLOCK candidates for epoch correlation.
func (g *GPSD) resetiTOWMatch() {
	g.lastNavStatus = nil
	g.lastNavClock = nil
}

// checkForiTOWCorrelation consumes and emits a matching NAV-CLOCK/NAV-STATUS pair.
func (g *GPSD) checkForiTOWCorrelation() bool {
	if g.lastNavStatus == nil || g.lastNavClock == nil ||
		g.lastNavStatus.ITOW != g.lastNavClock.ITOW {
		return false
	}
	clock := g.lastNavClock
	status := g.lastNavStatus
	g.resetiTOWMatch()

	g.offset = clock.Offset
	// A spoofed navigation solution can retain a valid-looking fix and clock
	// offset. Treat the receiver's spoofing detector as a lost GNSS source so
	// the clock cannot remain locked to potentially forged time.
	g.sourceLost = status.GPSFix < 3 || status.SpoofingDetected() || !g.isOffsetInRange()
	g.sendGNSSEvent(event.Event{
		Source:     event.GNSS,
		CfgName:    g.ConfigName(),
		IFace:      g.gmInterface,
		ClockType:  g.gnssClockType(),
		Time:       time.Now().UnixMilli(),
		WriteToLog: true,
		Reset:      false,
		Data: &event.GNSSData{
			GPSStatus:  status.GPSFix,
			Offset:     g.offset,
			SourceLost: g.sourceLost,
		},
	})
	return true
}

// isOffsetInRange ... check if offset is in range
func (g *GPSD) isOffsetInRange() bool {
	return math.Abs(float64(g.offset)) < float64(g.processConfig.GMThreshold.Max)
}
