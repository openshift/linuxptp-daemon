package daemon

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/golang/glog"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/leap"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ublox"
	gpsdlib "github.com/stratoberry/go-gpsd"
)

const (
	GPSD_PROCESSNAME     = "gpsd"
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
	execMutex            sync.Mutex
	cmdLine              string
	cmd                  *exec.Cmd
	serialPort           string
	exitCh               chan struct{}
	stopped              bool
	noFixStateOccurrence int // number of times no fix state has occurred
	offset               int64
	processConfig        config.ProcessConfig
	gmInterface          string
	messageTag           string
	gnssInitCmds         ublox.CommandList      // optional HardwareConfig GNSS init commands
	gnssResultsFn        func(results []string) // callback to store GNSS init results
	gpsdSession          *gpsdlib.Session
	gpsdDoneCh           chan bool
	sourceLost           bool
	monitorCtx           context.Context
	monitorCancel        context.CancelFunc
	profileDone          <-chan struct{}
	c                    net.Conn
	// cmdRunner executes an external command; defaults to exec.CommandContext and
	// can be overridden in tests to inject a fake command.
	cmdRunner func(ctx context.Context, name string, args ...string) *exec.Cmd
}

// MonitorProcess ... Monitor GPSD process
func (g *GPSD) MonitorProcess(p config.ProcessConfig) {
	g.processConfig = p
}

// Name ... Process name
func (g *GPSD) Name() string {
	return g.name
}

// ExitCh ... exit channel
func (g *GPSD) ExitCh() chan struct{} {
	return g.exitCh
}

// SerialPort ... get SerialPort
func (g *GPSD) SerialPort() string {
	return g.serialPort
}
func (g *GPSD) setStopped(val bool) {
	g.execMutex.Lock()
	g.stopped = val
	g.execMutex.Unlock()
}

// Stopped ...
func (g *GPSD) Stopped() bool {
	g.execMutex.Lock()
	me := g.stopped
	g.execMutex.Unlock()
	return me
}

// CmdStop .... stop
func (g *GPSD) CmdStop() {
	g.setStopped(true)
	g.monitorCancel()
}

// CmdInit ... initialize GPSD
func (g *GPSD) CmdInit() {
	if g.name == "" {
		g.name = GPSD_PROCESSNAME
	}
	g.monitorCtx, g.monitorCancel = context.WithCancel(context.Background())
	g.cmdLine = fmt.Sprintf("/usr/local/sbin/%s -p -n -S 2947 -G -N %s", g.Name(), g.SerialPort())
	if g.cmdRunner == nil {
		g.cmdRunner = exec.CommandContext
	}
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

// ProcessStatus ...
func (g *GPSD) ProcessStatus(c net.Conn, status int64) {
	g.execMutex.Lock()
	if c != nil {
		g.c = c
	}
	c = g.c
	g.execMutex.Unlock()
	processStatus(c, g.name, g.messageTag, status)
}

// CmdRun ... run GPSD
func (g *GPSD) CmdRun(stdoutToSocket bool) {
	defer close(g.exitCh)
	if g.monitorCtx.Err() != nil {
		return
	}
	var monitor sync.WaitGroup
	monitor.Go(g.MonitorGNSSEventsWithUblox)
	defer func() {
		g.monitorCancel()
		monitor.Wait()
	}()
	for waitContext(g.monitorCtx, time.Second) {
		if err := g.resetSerialPort(g.monitorCtx); err != nil && g.monitorCtx.Err() == nil {
			glog.Warningf("gpsd: proceeding with start despite serial port reset failure: %v", err)
		}
		cmd := profileCommand(g.monitorCtx, g.cmd.Args)
		cmd.Stderr = &filteringStderrWriter{}
		if err := cmd.Start(); err != nil {
			glog.Errorf("CmdRun() error starting %s: %v", g.Name(), err)
		} else {
			g.ProcessStatus(nil, PtpProcessUp)
			if err := cmd.Wait(); err != nil && g.monitorCtx.Err() == nil {
				glog.Errorf("CmdRun() error waiting for %s: %v", g.Name(), err)
			}
		}
		if !waitContext(g.monitorCtx, connectionRetryInterval) {
			return
		}
	}
}

// MonitorGNSSEventsWithUblox ... monitor GNSS events with ublox
func (g *GPSD) MonitorGNSSEventsWithUblox() {
	ticker := time.NewTicker(GNSSMONITOR_INTERVAL)
	defer ticker.Stop()
	for g.monitorCtx.Err() == nil {
		ublx, err := ublox.NewUbloxContext(g.monitorCtx, g.gnssInitCmds...)
		if err != nil {
			glog.Errorf("failed to initialize GNSS monitoring via ublox %s", err)
			select {
			case <-g.monitorCtx.Done():
				return
			case <-time.After(GNSSMONITOR_INTERVAL):
				continue
			}
		}
		defer ublx.UbloxPollStop()
		if results := ublx.InitResults(); g.monitorCtx.Err() == nil && len(results) > 0 && g.gnssResultsFn != nil {
			g.gnssResultsFn(results)
		}
		missedTickers := 0
		for g.monitorCtx.Err() == nil {
			select {
			case <-ticker.C:
				ublx.UbloxPollInit()
				var lines []string
				emptyCount := 0
				for g.monitorCtx.Err() == nil {
					line := ublx.UbloxPollPull()
					if len(line) == 0 {
						emptyCount++
						if emptyCount >= 10 {
							missedTickers++
							if missedTickers > 3 {
								ublx.UbloxPollReset()
								missedTickers = 0
							}
							break
						}
						continue
					}
					emptyCount = 0
					missedTickers = 0
					lines = append(lines, line)
				}
				if len(lines) > 0 && g.monitorCtx.Err() == nil {
					g.processGNSSLines(lines)
				}
			case <-g.monitorCtx.Done():
				return
			}
		}
		return
	}
}

// processGNSSLines parses ubxtool-formatted lines, extracts GNSS status and
// offset, determines the sync state, and emits an event on the event channel.
// Each element of lines is one ubxtool output line (trailing newline optional).
func (g *GPSD) processGNSSLines(lines []string) {
	const timeLsResultLines = 4
	nStatus := int64(0)
	nOffset := int64(99999999)
	var timeLs *ublox.TimeLs

	for i, line := range lines {
		if strings.Contains(line, "UBX-NAV-CLOCK") {
			if i+1 < len(lines) {
				nOffset = ublox.ExtractOffset(lines[i+1])
			}
		} else if strings.Contains(line, "UBX-NAV-STATUS") {
			if i+1 < len(lines) {
				nStatus = ublox.ExtractNavStatus(lines[i+1])
			}
		} else if strings.Contains(line, "UBX-NAV-TIMELS") {
			end := i + 1 + timeLsResultLines
			if end > len(lines) {
				end = len(lines)
			}
			timeLs = ublox.ExtractLeapSec(lines[i+1 : end])
		}
	}

	g.offset = nOffset
	g.sourceLost = false
	switch nStatus >= 3 {
	case true:
		if !g.isOffsetInRange() {
			g.sourceLost = true
		}
	default:
		g.sourceLost = true
	}
	if g.processConfig.EventChannel != nil {
		select {
		case g.processConfig.EventChannel <- event.Event{
			Source:     event.GNSS,
			CfgName:    g.processConfig.ConfigName,
			IFace:      g.gmInterface,
			ClockType:  g.processConfig.ClockType,
			Time:       time.Now().UnixMilli(),
			WriteToLog: true,
			Reset:      false,
			Data:       &event.GNSSData{GPSStatus: nStatus, Offset: g.offset, SourceLost: g.sourceLost},
		}:
		default:
			glog.Error("failed to send gnss event to eventHandler")
		}
	}
	if timeLs != nil && leap.LeapMgr != nil {
		select {
		case leap.LeapMgr.UbloxLsInd <- leap.TimeLsIndication{TimeLs: *timeLs, ProfileDone: g.profileDone}:
		case <-g.profileDone:
		case <-time.After(100 * time.Millisecond):
			glog.Infof("failed to send leap event updates")
		}
	}
}

// isOffsetInRange ... check if offset is in range
func (g *GPSD) isOffsetInRange() bool {
	if g.offset <= g.processConfig.GMThreshold.Max && g.offset >= g.processConfig.GMThreshold.Min {
		return true
	}
	return false
}
