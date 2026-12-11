package daemon

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/alias"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/hardwareconfig"
	ptpnetwork "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/network"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/synce"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ublox"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	ptpv2alpha1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	ptpclient "github.com/k8snetworkplumbingwg/ptp-operator/pkg/client/clientset/versioned"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/dpll"
	dpllnl "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/dpll-netlink"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/leap"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/plugin"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/logfilter"

	"github.com/golang/glog"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	"k8s.io/client-go/kubernetes"
)

// PtpNamespace is the namespace where PTP resources are managed.
// It defaults to "openshift-ptp" and can be overridden via the
// NAME_SPACE env var for OLMv1 AllNamespaces install mode.
var PtpNamespace = "openshift-ptp"

func init() {
	if ns := os.Getenv("NAME_SPACE"); ns != "" {
		PtpNamespace = ns
	}
}

const (
	PTP4L_CONF_FILE_PATH            = "/etc/ptp4l.conf"
	PTP4L_CONF_DIR                  = "/ptp4l-conf"
	connectionRetryInterval         = 1 * time.Second
	eventSocket                     = "/cloud-native/events.sock"
	ClockClassChangeIndicator       = "selected best master clock"
	GPSDDefaultGNSSSerialPort       = "/dev/gnss0"
	NMEASourceDisabledIndicator     = "nmea source timed out"
	NMEASourceDisabledIndicator2    = "source ts not valid"
	InvalidMasterTimestampIndicator = "ignoring invalid master time stamp"
	PTP_HA_IDENTIFIER               = "haProfiles"
	HAInDomainIndicator             = "as domain source clock"
	HAOutOfDomainIndicator          = "as out-of-domain source"
	MessageTagSuffixSeperator       = ":"
	TBC                             = "T-BC"
	TGM                             = "T-GM"
	PtpSecretMountDir               = "/etc/ptp-secret-mount/"
	ChronydSocketPath               = "/tmp/chrony/chronyd.sock"
	// Offset filter size is hardcoded to 64 for now. It covers 4 seconds with reporting rate 16x/second.
	// TODO: consider making it configurable
	offsetFilterSize = 64
	// defaultPtp4lOffsetEventWindowSize is the sliding window size for averaging ptp4l offsets
	// before sending them to the T-BC state machine. The window should cover ~1 second of
	// offset data. Set via PtpSettings["ptp4lOffsetEventWindowSize"]. Tune according to
	// the ptp4l message rate: 16 for 8275.1 (16 msg/s), 128 for 8275.2 (128 msg/s).
	defaultPtp4lOffsetEventWindowSize = 16
)

var (
	haInDomainRegEx       = regexp.MustCompile(`selecting ([\w\-]+) as domain source clock`)
	haOutDomainRegEx      = regexp.MustCompile(`selecting ([\w\-]+) as out-of-domain source clock`)
	messageTagSuffixRegEx = regexp.MustCompile(`([a-zA-Z0-9]+\.[a-zA-Z0-9]+\.config):[a-zA-Z0-9]+(:[a-zA-Z0-9]+)?`)
	clockIDRegEx          = regexp.MustCompile(`\/dev\/ptp\d+`)
)

// SecurityFilesChanged is set by fsnotify when security files change.
// It is consumed by GetAndResetSecurityFilesChanged() which is called before UpdateConfig().
var SecurityFilesChanged atomic.Bool

// GetAndResetSecurityFilesChanged atomically reads and resets the SecurityFilesChanged flag.
// Returns true if security files have changed since the last call.
func GetAndResetSecurityFilesChanged() bool {
	return SecurityFilesChanged.CompareAndSwap(true, false)
}

var configPrefix = config.DefaultConfigPath

var ptpProcesses = []string{
	chronydProcessName, // there can be only one chronyd process in the system
	ts2phcProcessName,  // there can be only one ts2phc process in the system
	syncEProcessName,   // there can be only one synce Process per profile
	ptp4lProcessName,   // there could be more than one ptp4l in the system
	phc2sysProcessName, // there can be only one phc2sys process in the system
}

var ptpTmpFiles = []string{
	ts2phcProcessName,
	syncEProcessName,
	ptp4lProcessName,
	phc2sysProcessName,
	chronydProcessName,
	pmcSocketName,
}

var vTbcHasHardwareConfig = false

const (
	socketDialTimeout = 5 * time.Second
	// liveStartCommand is sent on each ptp4l process connection after the live
	// gate opens. It tells CEP that all subsequent data is live (post-replay).
	liveStartCommand = "CMD LIVE_START"
)

func dialSocket() (net.Conn, error) {
	c, err := net.DialTimeout("unix", eventSocket, socketDialTimeout)
	if err != nil {
		glog.Errorf("error trying to connect to event socket")
		time.Sleep(connectionRetryInterval)
	}
	return c, err
}

// sendSidecarRestart sends the CMD RESTART control command to the cloud-event-proxy sidecar
// over a short-lived dedicated connection to the event socket. The sidecar will exec itself
// for a clean restart, then re-read all configuration from disk (ConfigMap + ptp4l config files).
//
// The live gate is reset earlier in applyNodePTPProfiles (before processes start)
// so that socket-writers block until the next /emit-logs (replay) completes.
func (dn *Daemon) sendSidecarRestart() error {
	c, err := net.Dial("unix", eventSocket)
	if err != nil {
		return err
	}
	defer c.Close()

	if _, err = fmt.Fprintf(c, "CMD RESTART\n"); err != nil {
		return err
	}
	glog.Infof("sendSidecarRestart: sent CMD RESTART to sidecar via %s", eventSocket)
	return nil
}

// ProcessManager manages a set of ptpProcess
// which could be ptp4l, phc2sys or timemaster.
// Processes in ProcessManager will be started
// or stopped simultaneously.
type ProcessManager struct {
	process         []*ptpProcess
	eventChannel    chan event.Event
	ptpEventHandler *event.EventHandler
	daemon          *Daemon
}

// findProcessesByName returns a list of processes with the given name
func (p *ProcessManager) findProcessesByName(name string) []*ptpProcess {
	var procs []*ptpProcess
	for _, proc := range p.process {
		if proc != nil && proc.name == name {
			procs = append(procs, proc)
		}
	}
	return procs
}

// NewProcessManager is used by unit tests
func NewProcessManager() *ProcessManager {
	processPTP := &ptpProcess{}
	processPTP.ptpClockThreshold = &ptpv1.PtpClockThreshold{
		HoldOverTimeout:    5,
		MaxOffsetThreshold: 100,
		MinOffsetThreshold: -100,
	}
	return &ProcessManager{
		process: []*ptpProcess{processPTP},
	}
}

// SetTestProfileProcess ...
func (p *ProcessManager) SetTestProfileProcess(name string, ifaces config.IFaces, socketPath,
	processConfigPath string, nodeProfile ptpv1.PtpProfile,
) {
	p.process = append(p.process, &ptpProcess{
		name:              name,
		ifaces:            ifaces,
		processSocketPath: socketPath,
		processConfigPath: processConfigPath,
		execMutex:         sync.Mutex{},
		nodeProfile:       nodeProfile,
	})
}

// SetTestData is used by unit tests
func (p *ProcessManager) SetTestData(name, msgTag string, ifaces config.IFaces) {
	if len(p.process) < 1 || p.process[0] == nil {
		glog.Error("process is not initialized in SetTestData()")
		return
	}
	eventChannel := make(chan event.Event)
	closeManager := make(chan bool)
	p.process[0].name = name
	p.process[0].messageTag = msgTag
	p.process[0].ifaces = ifaces
	p.process[0].logParser = getParser(name)
	p.process[0].handler = event.Init("test", false, eventSocket, eventChannel, closeManager, Offset, ClockState, ClockClassMetrics)
	// Reset aliases for each test to avoid cross-case collisions.
	alias.ClearAliases()
	// Calculate aliases for the test interfaces to ensure proper aliasing
	for phc, ifNames := range ifaces.GetIfNamesGroupedByPhc() {
		for _, ifname := range ifNames {
			alias.AddInterface(phc, ifname)
		}
	}
	alias.CalculateAliases()
}

// RunProcessPTPMetrics is used by unit tests
func (p *ProcessManager) RunProcessPTPMetrics(log string) {
	if len(p.process) < 1 || p.process[0] == nil {
		glog.Error("process is not initialized in RunProcessPTPMetrics()")
		return
	}
	p.process[0].processPTPMetrics(log)
}

// RunSynceParser is used by unit tests
func (p *ProcessManager) RunSynceParser(log string) {
	if len(p.process) < 1 || p.process[0] == nil {
		glog.Error("process is not initialized in RunProcessPTPMetrics()")
		return
	}
	logEntry := synce.ParseLog(log)
	p.process[0].ProcessSynceEvents(logEntry)
}

// UpdateSynceConfig is used by unit tests
func (p *ProcessManager) UpdateSynceConfig(config *synce.Relations) {
	if len(p.process) < 1 || p.process[0] == nil {
		glog.Error("process is not initialized in RunProcessPTPMetrics()")
		return
	}
	p.process[0].syncERelations = config
}

// EmitProcessStatusLogs emits process status logs using the EventHandler's
// managed connection with reconnection support.
func (p *ProcessManager) EmitProcessStatusLogs() {
	for _, proc := range p.process {
		status := PtpProcessUp
		if proc.Stopped() {
			status = PtpProcessDown
		}
		p.ptpEventHandler.EmitProcessStatusLog(proc.name, proc.configName, status)
	}
}

// EmitClockClassLogs ...
func (p *ProcessManager) EmitClockClassLogs() {
	for _, proc := range p.process {
		if proc.name == ptp4lProcessName {
			for _, dp := range proc.depProcess {
				if dp.Name() == PMCProcessName {
					pmc := dp.(*PMCProcess)
					pmc.EmitClockClassLogs()
				}
			}
		}
	}
}

type tBCProcessAttributes struct {
	ttPortsConfigFile string
	trPortsConfigFile string
	trIfaceNames      []string
	perPortState      map[string]event.PTPState
	activePort        string
	lastReportedState event.PTPState
	lastAppliedState  event.PTPState
	offsetFilter      *utils.Window
	offsetThreshold   float64
	// offsetEventWindow averages ptp4l offsets and sends them to the T-BC state machine once per second
	offsetEventWindow  *utils.Window
	lastOffsetEventSec int64
}

func (t *tBCProcessAttributes) activeTRPort() string {
	if t.activePort != "" {
		return t.activePort
	}
	if len(t.trIfaceNames) > 0 {
		return t.trIfaceNames[0]
	}
	return ""
}

func (t *tBCProcessAttributes) allPortsLost() bool {
	for _, state := range t.perPortState {
		if state == event.PTP_LOCKED {
			return false
		}
	}
	return true
}

type ptpProcess struct {
	name                  string
	ifaces                config.IFaces
	processSocketPath     string
	processConfigPath     string
	configName            string
	messageTag            string
	eventCh               chan event.Event
	exitCh                chan bool
	execMutex             sync.Mutex
	stopped               bool
	logFilters            []*logfilter.LogFilter // List of filters to apply to logs
	cmd                   *exec.Cmd
	depProcess            []process // these are list of dependent process which needs to be started/stopped if the parent process is starts/stops
	nodeProfile           ptpv1.PtpProfile
	logParser             parser.MetricsExtractor
	clockType             event.ClockType
	ptpClockThreshold     *ptpv1.PtpClockThreshold
	haProfile             map[string][]string // stores list of interface name for each profile
	syncERelations        *synce.Relations
	c                     net.Conn
	hasCollectedMetrics   bool
	tBCAttributes         tBCProcessAttributes
	GrandmasterClockClass uint8
	handler               *event.EventHandler
	dn                    *Daemon
	cmdSetEnabledMutex    sync.Mutex
	tbcStateDetector      *hardwareconfig.PTPStateDetector // Cached PTP state detector instance
	offset                float64
	skipInitialStartup    string
}

func (p *ptpProcess) Stopped() bool {
	p.execMutex.Lock()
	me := p.stopped
	p.execMutex.Unlock()
	return me
}

func (p *ptpProcess) getAndSetStopped(val bool) bool {
	p.execMutex.Lock()
	ret := p.stopped
	p.stopped = val
	p.execMutex.Unlock()
	return ret
}

func (p *ptpProcess) startCmd(cmd *exec.Cmd) (bool, error) {
	p.execMutex.Lock()
	defer p.execMutex.Unlock()
	if p.stopped {
		return false, nil
	}
	p.cmd = cmd
	return true, cmd.Start()
}

func (p *ptpProcess) stopCmd() (*exec.Cmd, bool) {
	p.execMutex.Lock()
	defer p.execMutex.Unlock()
	if p.cmd == nil || p.stopped {
		return p.cmd, false
	}
	p.stopped = true
	return p.cmd, true
}

func (p *ptpProcess) setStopped(val bool) {
	p.execMutex.Lock()
	p.stopped = val
	p.execMutex.Unlock()
}

type liveGate struct {
	lock sync.RWMutex
	c    chan struct{}
	once func()
}

// Reset creates a new blocking gate. All ptp4l process connections
// will block on this gate until openLiveGate is called (by the /emit-logs handler).
func (l *liveGate) Reset() {
	if !l.lock.TryLock() {
		return
	}
	defer l.lock.Unlock()
	l.c = make(chan struct{})
	l.once = sync.OnceFunc(func() {
		close(l.c)
	})
	glog.V(14).Info("liveGate: reset (blocked)")
}

// Open unblocks all ptp4l process connections waiting on the gate.
// Safe to call multiple times (uses sync.Once).
func (l *liveGate) Open() {
	l.lock.RLock()
	defer l.lock.RUnlock()
	if l.once != nil {
		l.once()
	}
}

// liveGateTimeout is the safety timeout for waitForLiveGate. If the gate
// is not opened within this duration, live data proceeds without the replay
// guarantee. Exposed as a var so tests can shorten it.
var liveGateTimeout = 60 * time.Second

// Wait blocks until the gate opens or a safety timeout expires.
func (l *liveGate) Wait(timeout time.Duration) {
	l.lock.RLock()
	defer l.lock.RUnlock()
	if l.c == nil {
		return
	}
	select {
	case <-l.c:
		glog.V(14).Info("waitForLiveGate: gate opened, proceeding")
	case <-time.After(timeout):
		glog.Warning("liveGate: timeout after 60s, proceeding without replay guarantee")
	}
}

// Daemon is the main structure for linuxptp instance.
// It contains all the necessary data to run linuxptp instance.
type Daemon struct {
	// node name where daemon is running
	nodeName  string
	namespace string
	// write logs to socket, this will also send metrics to the socket
	stdoutToSocket bool

	// kubeClient allows interaction with Kubernetes, including the node we are running on.
	kubeClient *kubernetes.Clientset

	ptpUpdate *LinuxPTPConfUpdate

	processManager *ProcessManager
	readyTracker   *ReadyTracker

	hwconfigs   *[]ptpv1.HwConfig
	hwconfigsMu sync.Mutex // protects hwconfigs from concurrent GPSD goroutine writes

	// Hardware config manager handles hardware configurations from HardwareConfig CRs
	hardwareConfigManager *hardwareconfig.HardwareConfigManager

	refreshNodePtpDevice *bool

	// channel ensure LinuxPTP.Run() exit when main function exits.
	// stopCh is created by main function and passed by Daemon via NewLinuxPTP()
	stopCh <-chan struct{}

	pmcPollInterval int

	// Allow vendors to include plugins
	pluginManager  plugin.PluginManager
	saFileWatcher  *fsnotify.Watcher
	ptpClient      *ptpclient.Clientset
	unknownPlugins []string

	// liveGate blocks ptp4l process connections from writing to the event
	// socket until the replay (/emit-logs) completes. This ensures CEP
	// processes replay state before any live data arrives.
	liveGate *liveGate

	delayedPhc2sys        atomic.Bool
	delayedTs2phc         atomic.Bool
	ts2phcSourceQualified atomic.Bool // DPLL-enable / offset-filter gate has fired for T-BC
	delayedStartupMu      sync.Mutex  // protects skipInitialStartup on delayed phc2sys/ts2phc processes

	interfaceResolver *ptpnetwork.InterfaceResolver
}

type initialStateSyncer interface{ SyncInitialState() }

// UpdateHardwareConfig implements controller.HardwareConfigUpdateHandler.
// It is invoked by the controller reconciler via HardwareConfigHandler
// (wired in cmd/main.go) to push the effective hardware configuration
// into the running daemon. The daemon forwards the update to its
// HardwareConfigManager which resolves and caches DPLL/sysfs commands.
func (dn *Daemon) UpdateHardwareConfig(hwConfigs []ptpv2alpha1.HardwareConfig) error {
	return dn.hardwareConfigManager.UpdateHardwareConfig(hwConfigs)
}

// GetCurrentHardwareConfigs implements controller.HardwareConfigUpdateHandler.
// Returns the currently applied hardware configurations from the HardwareConfigManager.
// This is used at startup to initialize lastAppliedConfigs and avoid unnecessary restarts.
func (dn *Daemon) GetCurrentHardwareConfigs() []ptpv2alpha1.HardwareConfig {
	return dn.hardwareConfigManager.CloneHardwareConfigs()
}

// getHoldoverParameters retrieves holdover parameters from HardwareConfig for a specific clock ID
// Returns nil if no hardware config is available or no parameters are configured for the clock
func (dn *Daemon) getHoldoverParameters(profileName string, clockID uint64) *ptpv2alpha1.HoldoverParameters {
	return dn.hardwareConfigManager.GetHoldoverParameters(profileName, clockID)
}

// getDPLLFlags retrieves DPLL monitoring flags from HardwareConfig for a specific clock ID.
// Returns nil if no hardware config is available or no flags are configured for the clock.
func (dn *Daemon) getDPLLFlags(profileName string, clockID uint64) *dpll.Flag {
	return dn.hardwareConfigManager.GetDPLLFlags(profileName, clockID)
}

// getInterfacesFromHardwareConfig derives interfaces from hardwareconfig structure for T-BC mode.
// It extracts the first interface from structure[*]->dpll->networkInterface.
// Returns an empty slice if no hardwareconfig is available or no interfaces are found.
func (dn *Daemon) getInterfacesFromHardwareConfig(nodeProfile *ptpv1.PtpProfile) config.IFaces {
	if nodeProfile == nil || nodeProfile.Name == nil {
		return config.IFaces{}
	}

	// Get hardware configs for this profile
	hwProfiles := dn.hardwareConfigManager.GetHardwareConfigsForProfile(nodeProfile)
	if len(hwProfiles) == 0 {
		glog.V(2).Infof("No hardware configs found for profile %s", *nodeProfile.Name)
		return config.IFaces{}
	}

	var interfaces config.IFaces

	// Iterate through hardware profiles and extract interfaces from all subsystems.
	// All subsystems (not just the first) are included so that unmanaged DPLL subsystems
	// (e.g., Intel E830 CF1/CF2) enter the DPLL initialisation loop.
	for _, hwProfile := range hwProfiles {
		if hwProfile.ClockChain == nil || len(hwProfile.ClockChain.Structure) == 0 {
			continue
		}

		profileName := "<unnamed>"
		if hwProfile.Name != nil {
			profileName = *hwProfile.Name
		}
		glog.Infof("getInterfacesFromHardwareConfig: iterating %d subsystems in profile %s",
			len(hwProfile.ClockChain.Structure), profileName)

		for _, subsystem := range hwProfile.ClockChain.Structure {
			networkInterface, err := hardwareconfig.GetSubsystemNetworkInterface(hwProfile.ClockChain, subsystem.Name)
			if err != nil {
				glog.Infof("getInterfacesFromHardwareConfig: subsystem %s: no network interface: %v", subsystem.Name, err)
				continue
			}
			if networkInterface == "" {
				glog.Infof("getInterfacesFromHardwareConfig: subsystem %s: empty network interface, skipping", subsystem.Name)
				continue
			}

			// Get PHC ID for the interface
			phcID := ptpnetwork.GetPhcId(networkInterface)

			// Register in the alias store so convergeConfig can match this
			// interface against ptp4l interfaces that share the same PHC (e.g.
			// eno1 vs eth3 on an 8-port NIC where naming prefixes differ).
			if phcID != "" {
				alias.AddInterface(phcID, networkInterface)
				glog.Infof("getInterfacesFromHardwareConfig: registered iface %s phc %s in alias store", networkInterface, phcID)
			} else {
				glog.Warningf("getInterfacesFromHardwareConfig: could not get PHC ID for iface %s, convergeConfig PHC fallback will not work", networkInterface)
			}

			// Subsystems that have PhaseInputs configured are driven by ptp4l (they
			// receive a PTP time-receiver pin and run a ptp4l process).  Subsystems
			// without PhaseInputs are hardware-slaved (e.g., Intel E830 CF cards that
			// receive timing through hardware SDP/esync signals from the leader card)
			// and must not use PTP4l as their source: getDpllState() would otherwise
			// always return phaseStatus which stays DPLL_INVALID because no pps device
			// notification ever arrives for these cards.  PPS is the correct source for
			// hardware-slaved unmanaged DPLLs.
			source := event.PTP4l
			if len(subsystem.DPLL.PhaseInputs) == 0 {
				source = event.PPS
			}
			interfaces = append(interfaces, config.Iface{
				Name:     networkInterface,
				Source:   source,
				PhcId:    phcID,
				IsMaster: false,
			})
		}
	}

	return interfaces
}

// New LinuxPTP is called by daemon to generate new linuxptp instance
func New(
	nodeName string,
	namespace string,
	stdoutToSocket bool,
	kubeClient *kubernetes.Clientset,
	ptpClient *ptpclient.Clientset,
	ptpUpdate *LinuxPTPConfUpdate,
	stopCh <-chan struct{},
	plugins []string,
	hwconfigs *[]ptpv1.HwConfig,
	refreshNodePtpDevice *bool,
	closeManager chan bool,
	pmcPollInterval int,
	tracker *ReadyTracker,
) *Daemon {
	if !stdoutToSocket {
		RegisterMetrics(nodeName)
	}
	InitializeOffsetMaps()
	pluginManager, unknownPlugins := registerPlugins(plugins)
	eventChannel := make(chan event.Event, 100)
	pm := &ProcessManager{
		process:         nil,
		eventChannel:    eventChannel,
		ptpEventHandler: event.Init(nodeName, stdoutToSocket, eventSocket, eventChannel, closeManager, Offset, ClockState, ClockClassMetrics),
	}
	tracker.processManager = pm

	// Initialize fsnotify watcher for sa_file change detection
	saFileWatch, err := fsnotify.NewWatcher()
	if err != nil {
		glog.Errorf("Failed to create fsnotify watcher for sa_file monitoring: %v", err)
		glog.Warning("sa_file change detection will be disabled")
		saFileWatch = nil
	} else {
		glog.Info("fsnotify watcher initialized for sa_file change detection")
		// Watch the known security mount folder from startup
		if watchErr := saFileWatch.Add(PtpSecretMountDir); watchErr != nil {
			glog.Warningf("Failed to watch %s (may not exist yet): %v", PtpSecretMountDir, watchErr)
			// destroy and release the watcher
			saFileWatch.Close()
			saFileWatch = nil
		} else {
			glog.Infof("Watching %s for sa_file changes", PtpSecretMountDir)
		}
	}

	dn := &Daemon{
		nodeName:             nodeName,
		namespace:            namespace,
		stdoutToSocket:       stdoutToSocket,
		kubeClient:           kubeClient,
		ptpClient:            ptpClient,
		ptpUpdate:            ptpUpdate,
		pluginManager:        pluginManager,
		unknownPlugins:       unknownPlugins,
		hwconfigs:            hwconfigs,
		interfaceResolver:    ptpnetwork.NewInterfaceResolver(),
		refreshNodePtpDevice: refreshNodePtpDevice,
		pmcPollInterval:      pmcPollInterval,
		processManager:       pm,
		readyTracker:         tracker,
		stopCh:               stopCh,
		saFileWatcher:        saFileWatch,
		liveGate:             &liveGate{},
	}
	dn.hardwareConfigManager = hardwareconfig.NewHardwareConfigManager(kubeClient, namespace, dn.interfaceResolver)
	pm.daemon = dn
	return dn
}

// Run in a for loop to listen for any LinuxPTPConfUpdate changes
// This function handles two types of configuration changes:
// 1. PtpConfig changes (via ConfigMap) - triggers UpdateCh
// 2. Authentication file changes (via Secret) - triggers fsnotify events (instant detection)
// Both trigger applyNodePTPProfiles() which restarts PTP processes WITHOUT restarting the pod
func (dn *Daemon) Run() {
	glog.Info("Daemon Run() started, waiting for configuration updates...")
	go dn.processManager.ptpEventHandler.ProcessEvents()

	// Setup fsnotify channels (may be nil if watcher initialization failed)
	var saFilesWatcherEventCh chan fsnotify.Event
	var saFilesWatcherErrCh chan error
	if dn.saFileWatcher != nil {
		saFilesWatcherEventCh = dn.saFileWatcher.Events
		saFilesWatcherErrCh = dn.saFileWatcher.Errors
		defer dn.saFileWatcher.Close()
		glog.Info("Using fsnotify for instant sa_file change detection")
	} else {
		glog.Warning("fsnotify unavailable, sa_file change detection disabled")
	}

	for {
		select {
		case <-dn.ptpUpdate.UpdateCh:
			glog.Info("Received configuration update signal via UpdateCh")
			err := dn.applyNodePTPProfiles()
			if err != nil {
				glog.Errorf("linuxPTP apply node profile failed: %v", err)
			}
		case event, ok := <-saFilesWatcherEventCh:
			// File system event on sa_file directory detected, set flag for UpdateConfig to handle
			if !ok {
				glog.Error("fsnotify watcher channel closed, disabling sa_file monitoring")
				saFilesWatcherEventCh = nil
				continue
			}
			if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Remove) == 0 {
				continue
			}
			if strings.HasPrefix(filepath.Base(event.Name), ".") {
				continue // Ignore hidden files like .data
			}
			glog.Infof("Security file changed: %s (op: %s), flagging for update", event.Name, event.Op.String())
			SecurityFilesChanged.Store(true)
		case err, ok := <-saFilesWatcherErrCh:
			if !ok {
				// Channel closed - recreate the watcher to recover from failure
				// This prevents needing to restart the entire pod when fsnotify crashes
				glog.Warning("fsnotify watcher error channel closed, recreating watcher")

				dn.saFileWatcher, err = fsnotify.NewWatcher()
				if err != nil {
					glog.Errorf("Failed to recreate fsnotify watcher for sa_file monitoring: %v", err)
					continue
				}

				// Re-add the watch path for the new watcher
				if watchErr := dn.saFileWatcher.Add(PtpSecretMountDir); watchErr != nil {
					glog.Warningf("Failed to re-add watch on %s: %v", PtpSecretMountDir, watchErr)
				} else {
					glog.Infof("Re-added watch on %s after watcher recreation", PtpSecretMountDir)
				}

				// Reinitialize channels for the new watcher
				saFilesWatcherEventCh = dn.saFileWatcher.Events
				saFilesWatcherErrCh = dn.saFileWatcher.Errors

				glog.Info("fsnotify watcher successfully recreated for sa_file change detection")
				continue
			}
			glog.Errorf("fsnotify watcher error: %v", err)
		case <-dn.stopCh:
			dn.stopAllProcesses()
			glog.Infof("linuxPTP stop signal received, existing..")
			return
		}
	}
}

func printWhenNotNil(p interface{}, description string) {
	switch v := p.(type) {
	case *string:
		if v != nil {
			glog.Info(description, ": ", *v)
		}
	case *int64:
		if v != nil {
			glog.Info(description, ": ", *v)
		}
	default:
		glog.Info(description, ": ", v)
	}
}

func printWhenNotEmpty(output string) {
	if output != "" {
		fmt.Printf("%s\n", output)
	}
}

// SetProcessManager in tests
func (dn *Daemon) SetProcessManager(p *ProcessManager) {
	dn.processManager = p
	p.daemon = dn
	dn.readyTracker.processManager = p
}

// Delete all socket and config files
func (dn *Daemon) cleanupTempFiles() error {
	glog.Infof("Cleaning up temporary files")
	var err error
	for _, p := range ptpTmpFiles {
		processWildcard := fmt.Sprintf("%s/%s*", configPrefix, p)
		files, _ := filepath.Glob(processWildcard)
		for _, file := range files {
			err = os.Remove(file)
			if err != nil {
				glog.Infof("Failed deleting %s", file)
			}
		}

	}
	return nil
}

func (dn *Daemon) applyNodePTPProfiles() error {
	dn.readyTracker.setConfig(false)

	glog.Infof("in applyNodePTPProfiles - starting to apply %d node profiles", len(dn.ptpUpdate.NodeProfiles))

	// Suppress T-BC FSM updates during teardown/restart so in-flight DPLL
	// events after ts2phc Reset cannot emit LOCKED→HOLDOVER / T-BC-STATUS s1.
	if dn.processManager != nil && dn.processManager.ptpEventHandler != nil {
		dn.processManager.ptpEventHandler.SetApplying(true)
		defer dn.processManager.ptpEventHandler.SetApplying(false)
	}

	dn.stopAllProcesses()
	// All process should have been stopped,
	// clear process in process manager.
	// Assigning processManager.process to nil releases
	// the underlying slice to the garbage
	// collector (assuming there are no other
	// references).
	dn.processManager.process = nil

	// Purge the alias store so stale interface→PHC mappings from a previous
	// config application do not persist. All interfaces will be re-registered
	// by RenderPtp4lConf (and getInterfacesFromHardwareConfig) below before
	// any event processing restarts.
	alias.ClearAliases()

	// All configs will be rebuild, and sockets recreated, so they can all be deleted
	_ = dn.cleanupTempFiles()

	// TODO:
	// compare nodeProfile with previous config,
	// only apply when nodeProfile changes

	// clear hwconfig before updating
	dn.hwconfigsMu.Lock()
	*dn.hwconfigs = []ptpv1.HwConfig{}
	dn.hwconfigsMu.Unlock()

	glog.Infof("updating NodePTPProfiles to:")
	runID := 0
	slices.SortFunc(dn.ptpUpdate.NodeProfiles, func(a, b ptpv1.PtpProfile) int {
		aHasPhc2sysOpts := a.Phc2sysOpts != nil && *a.Phc2sysOpts != ""
		bHasPhc2sysOpts := b.Phc2sysOpts != nil && *b.Phc2sysOpts != ""
		// sorted in ascending order
		// here having phc2sysOptions is considered a high number
		if !aHasPhc2sysOpts && bHasPhc2sysOpts {
			return -1 //  a<b return -1
		} else if aHasPhc2sysOpts && !bHasPhc2sysOpts {
			return 1 //  a>b return
		}
		return cmp.Compare(*a.Name, *b.Name)
	})

	relations := reconcileRelatedProfiles(dn.ptpUpdate.NodeProfiles)

	// Update PtpConfig in hardware config manager for clock chain resolution
	// This is done after sorting and reconciliation to ensure we use the same
	// processed profiles that will actually be applied. The NodeProfiles are already
	// filtered to be relevant for this node by calculateNodeProfiles in the controller.
	if len(dn.ptpUpdate.NodeProfiles) > 0 {
		ptpConfig := &ptpv1.PtpConfig{
			Spec: ptpv1.PtpConfigSpec{
				Profile: dn.ptpUpdate.NodeProfiles,
			},
		}
		dn.hardwareConfigManager.SetPtpConfig(ptpConfig)
		glog.Infof("Updated PtpConfig in hardware config manager with %d profiles (after sorting and reconciliation)", len(dn.ptpUpdate.NodeProfiles))
	}
	// Refresh interface resolver so RHEL 10 npN name mapping uses current system state
	if err := dn.interfaceResolver.Refresh(); err != nil {
		glog.Warningf("Failed to refresh interface resolver, name resolution may use stale data: %v", err)
	}

	// TODO: resolve clock IDs, clockType, leadingInterface and upstreamPort from hardware config
	// (needed to keep code compatibility elsewhere and allow it to work both with hardware config and plugins)
	for _, profile := range dn.ptpUpdate.NodeProfiles {
		glog.Infof("Processing profile: %s", *profile.Name)

		// Log profile details for debugging
		if profile.Interface != nil {
			glog.Infof("Profile %s interface: %s", *profile.Name, *profile.Interface)
		} else {
			glog.Infof("Profile %s has no interface field (nil)", *profile.Name)
		}
		if profile.Ptp4lOpts != nil {
			glog.Infof("Profile %s ptp4lOpts: %s", *profile.Name, *profile.Ptp4lOpts)
		}
		if profile.Phc2sysOpts != nil {
			glog.Infof("Profile %s phc2sysOpts: %s", *profile.Name, *profile.Phc2sysOpts)
		}
		if profile.Ts2PhcOpts != nil {
			glog.Infof("Profile %s ts2phcOpts: %s", *profile.Name, *profile.Ts2PhcOpts)
		}
		if profile.ChronydOpts != nil {
			glog.Infof("Profile %s chronydOpts: %s", *profile.Name, *profile.ChronydOpts)
		}
		if controlledID, ok := relations[*profile.Name]; ok {
			profile.PtpSettings["controlledId"] = strconv.Itoa(controlledID)
		}

		dn.interfaceResolver.ResolveProfileInterfaces(&profile)

		glog.Infof("Calling applyNodePtpProfile for profile %s with runID %d", *profile.Name, runID)
		err := dn.applyNodePtpProfile(runID, &profile)
		if err != nil {
			glog.Errorf("Failed to apply profile %s: %v", *profile.Name, err)
			return err
		}
		glog.Infof("Successfully applied profile: %s", *profile.Name)
		runID++
	}

	glog.Infof("All profiles applied, starting %d processes", len(dn.processManager.process))
	// Reset the live gate BEFORE starting processes so that socket-writers
	// block until /emit-logs completes replay after the sidecar restart.
	dn.liveGate.Reset()
	// Start all the process
	for _, p := range dn.processManager.process {
		if p != nil {
			p.eventCh = dn.processManager.eventChannel
			for _, d := range p.depProcess {
				if d != nil {
					time.Sleep(3 * time.Second)
					glog.Infof("Starting %s", d.Name())
					go d.CmdRun(false)
					time.Sleep(3 * time.Second)
					dn.pluginManager.AfterRunPTPCommand(&p.nodeProfile, d.Name())
					d.MonitorProcess(config.ProcessConfig{
						ClockType:    p.clockType,
						ConfigName:   p.configName,
						EventChannel: dn.processManager.eventChannel,
						GMThreshold: config.Threshold{
							Max:             p.ptpClockThreshold.MaxOffsetThreshold,
							Min:             p.ptpClockThreshold.MinOffsetThreshold,
							HoldOverTimeout: p.ptpClockThreshold.HoldOverTimeout,
						},
						InitialPTPState: event.PTP_FREERUN,
					})
					// Pre-populate event state immediately after the EventChannel
					// is set up so that hardware-slaved DPLLs (e.g. E830 CF) are
					// present in the event data before the async monitoring goroutine
					// completes its own initial dump.
					if syncer, ok := d.(initialStateSyncer); ok {
						syncer.SyncInitialState()
					}
					glog.Infof("enabling dep process %s with Max %d Min %d Holdover %d", d.Name(), p.ptpClockThreshold.MaxOffsetThreshold, p.ptpClockThreshold.MinOffsetThreshold, p.ptpClockThreshold.HoldOverTimeout)
				}
			}
			if p.skipInitialStartup != "" {
				glog.Infof("Delaying %s startup: %s", p.name, p.skipInitialStartup)
				continue
			}
			go p.cmdRun(dn.stdoutToSocket, &dn.pluginManager)
			dn.pluginManager.AfterRunPTPCommand(&p.nodeProfile, p.name)
		}
	}
	// Arm delayed-startup flags now that the startup loop is complete.
	// Keeping them false during the loop ensures release handlers cannot
	// clear skipInitialStartup and race with the loop's skip check.
	for _, p := range dn.processManager.process {
		if p == nil || p.skipInitialStartup == "" {
			continue
		}
		switch p.name {
		case phc2sysProcessName:
			dn.delayedPhc2sys.Store(true)
		case ts2phcProcessName:
			dn.delayedTs2phc.Store(true)
		}
	}
	dn.hwconfigsMu.Lock()
	dn.pluginManager.PopulateHwConfig(dn.hwconfigs)
	dn.hwconfigsMu.Unlock()
	*dn.refreshNodePtpDevice = true
	dn.readyTracker.setConfig(true)
	if dn.stdoutToSocket {
		return dn.sendSidecarRestart()
	}
	return nil
}

func reconcileRelatedProfiles(profiles []ptpv1.PtpProfile) map[string]int {
	dependentProfiles := map[string]string{}
	dependentRunIDs := map[string]int{}
	// Reconcile related profiles
	for _, profile := range profiles {
		if profile.PtpSettings["controllingProfile"] != "" {
			dependentProfiles[profile.PtpSettings["controllingProfile"]] = *profile.Name
		}
	}
	for k, v := range dependentProfiles {
		for controlledRunID, profile := range profiles {
			if *profile.Name == v { // controlled
				for _, profile := range profiles {
					if *profile.Name == k { // controlling
						dependentRunIDs[k] = controlledRunID
					}
				}
			}
		}
	}
	return dependentRunIDs
}

func printNodeProfile(nodeProfile *ptpv1.PtpProfile) {
	glog.Infof("------------------------------------")
	printWhenNotNil(nodeProfile.Name, "Profile Name")
	printWhenNotNil(nodeProfile.Interface, "Interface")
	printWhenNotNil(nodeProfile.Ptp4lOpts, "Ptp4lOpts")
	printWhenNotNil(nodeProfile.Ptp4lConf, "Ptp4lConf")
	printWhenNotNil(nodeProfile.Phc2sysOpts, "Phc2sysOpts")
	printWhenNotNil(nodeProfile.Phc2sysConf, "Phc2sysConf")
	printWhenNotNil(nodeProfile.Ts2PhcOpts, "Ts2PhcOpts")
	printWhenNotNil(nodeProfile.Ts2PhcConf, "Ts2PhcConf")
	printWhenNotNil(nodeProfile.Synce4lOpts, "Synce4lOpts")
	printWhenNotNil(nodeProfile.Synce4lConf, "Synce4lConf")
	printWhenNotNil(nodeProfile.PtpSchedulingPolicy, "PtpSchedulingPolicy")
	printWhenNotNil(nodeProfile.PtpSchedulingPriority, "PtpSchedulingPriority")
	printWhenNotNil(nodeProfile.PtpSettings, "PtpSettings")
	glog.Infof("------------------------------------")
}

/*
update: March 7th 2024
To support PTP HA phc2sys profile is appended to the end
since phc2sysOpts needs to collect profile information from applied
ptpconfig profiles for ptp4l
*/
func (dn *Daemon) applyNodePtpProfile(runID int, nodeProfile *ptpv1.PtpProfile) error {
	testDir, test := nodeProfile.PtpSettings["unitTest"]
	if test {
		configPrefix = testDir
	}
	var pluginErrors []error

	// Validate that all plugin names in the profile match registered plugins
	if nodeProfile.Plugins != nil {
		for pluginName := range nodeProfile.Plugins {
			if _, registered := dn.pluginManager.Plugins[pluginName]; !registered {
				pluginErrors = append(pluginErrors, fmt.Errorf(
					"unknown plugin '%s' in profile '%s' (possible typo in hardware plugin configuration)",
					pluginName, *nodeProfile.Name,
				))
			}
		}
	}

	// Check if hardware configs are available for this profile
	// If hardware configs arrive later, reconciliation will re-apply the profile
	if dn.hardwareConfigManager.ReadyHardwareConfigForProfile(*nodeProfile.Name) {
		glog.Infof("Using hardware configs for PTP profile %s instead of plugins", *nodeProfile.Name)
		if err := dn.hardwareConfigManager.ApplyHardwareConfigsForProfile(nodeProfile); err != nil {
			glog.Errorf("Failed to apply hardware configs for profile %s: %v", *nodeProfile.Name, err)
			// Hardware-specific plugins are used only as a fallback.
			errs := dn.pluginManager.OnPTPConfigChangeWithoutHardwareConfig(nodeProfile)
			pluginErrors = append(pluginErrors, errs...)
		}
		// Hardware-independent plugins, such as phc-first-step, still run
		// after HardwareConfig has supplied the resolved interfaces.
		errs := dn.pluginManager.OnPTPConfigChangeWithHardwareConfig(nodeProfile)
		pluginErrors = append(pluginErrors, errs...)
	} else {
		glog.Infof("No hardware configs found for PTP profile %s, using plugins", *nodeProfile.Name)
		errs := dn.pluginManager.OnPTPConfigChange(nodeProfile)
		pluginErrors = append(pluginErrors, errs...)
	}

	dn.reportPluginStatus(*nodeProfile.Name, pluginErrors)
	var err error
	var cmdLine string
	var configPath string
	var socketPath string
	var configFile string
	var configInput *string
	var configOpts *string
	var messageTag string
	var cmd *exec.Cmd
	var haProfile map[string][]string

	ptpHAEnabled := len(listHaProfiles(nodeProfile)) > 0

	var clockType event.ClockType
	profileClockType, found := (*nodeProfile).PtpSettings["clockType"]
	var leadingNic string
	var upstreamPorts []string
	if found {
		switch profileClockType {
		case TGM:
			clockType = event.GM
		case TBC:
			clockType = event.BC
			leadingNic = (*nodeProfile).PtpSettings["leadingInterface"]
			if portsStr, ok := (*nodeProfile).PtpSettings["upstreamPort"]; ok {
				upstreamPorts = strings.Split(portsStr, ",")
			}
		default:
			clockType = event.ClockUnset
		}
	} else {
		clockType = event.ClockUnset
	}

	// If unset default to clock type inferred from ptp4l
	if clockType == event.ClockUnset {
		ptp4lOutput := &Ptp4lConf{}
		// Parsing ptp4l needs to be done here to get the fallback clock type.
		// Needs to be done outside the loop as we need to guarantee clockType
		// set before the ts2phcProcessName case where it is used.
		err = ptp4lOutput.PopulatePtp4lConf(nodeProfile.Ptp4lConf, nodeProfile.Ptp4lOpts)
		if err != nil {
			printNodeProfile(nodeProfile)
			return err
		}
		clockType = ptp4lOutput.clock_type
	}

	for _, pProcess := range ptpProcesses {
		controlledConfigFile := ""
		switch pProcess {
		case ptp4lProcessName:
			configInput = nodeProfile.Ptp4lConf
			configOpts = nodeProfile.Ptp4lOpts
			if configOpts == nil {
				_configOpts := " "
				configOpts = &_configOpts
			}
			socketPath = fmt.Sprintf("%s/ptp4l.%d.socket", configPrefix, runID)
			configFile = fmt.Sprintf("ptp4l.%d.config", runID)
			configPath = fmt.Sprintf("%s/%s", configPrefix, configFile)
			messageTag = fmt.Sprintf("[ptp4l.%d.config:{level}]", runID)
			if controlledID, ok := nodeProfile.PtpSettings["controlledId"]; ok {
				controlledConfigFile = fmt.Sprintf("ptp4l.%s.config", controlledID)
			}

		case phc2sysProcessName:
			configInput = nodeProfile.Phc2sysConf
			configOpts = nodeProfile.Phc2sysOpts
			if !ptpHAEnabled {
				socketPath = fmt.Sprintf("%s/ptp4l.%d.socket", configPrefix, runID)
				messageTag = fmt.Sprintf("[ptp4l.%d.config:{level}]", runID)
			} else { // when ptp ha enabled it has its own valid config
				messageTag = fmt.Sprintf("[phc2sys.%d.config:{level}]", runID)
			}
			configFile = fmt.Sprintf("phc2sys.%d.config", runID)
			configPath = fmt.Sprintf("%s/%s", configPrefix, configFile)
		case ts2phcProcessName:
			configInput = nodeProfile.Ts2PhcConf
			configOpts = nodeProfile.Ts2PhcOpts
			socketPath = fmt.Sprintf("%s/ptp4l.%d.socket", configPrefix, runID)
			configFile = fmt.Sprintf("ts2phc.%d.config", runID)
			configPath = fmt.Sprintf("%s/%s", configPrefix, configFile)
			messageTag = fmt.Sprintf("[ts2phc.%d.config:{level}]", runID)
			leap.LeapMgr.SetPtp4lConfigPath(fmt.Sprintf("ptp4l.%d.config", runID))
			// DPLL is considered to be running along with ts2phc
			maxInSpecOffset, maxHoldoverOffSet, maxHoldoverTimeout, inSpecTimer, frequencyTraceable := dpll.CalculateTimer(nodeProfile)
			if clockType == event.GM {
				// update ts2phcOpts with the new config
				if configOpts != nil && *configOpts != "" {
					if !strings.Contains(*configOpts, "--ts2phc.holdover") {
						if frequencyTraceable {
							*configOpts += " --ts2phc.holdover " + strconv.FormatInt(maxHoldoverTimeout, 10)
						} else {
							*configOpts += " --ts2phc.holdover " + strconv.FormatInt(min(inSpecTimer, maxHoldoverTimeout), 10)
						}
					} // there is a 5s delay in the NMEA driver, accepting pulses 5s after the last valid NMEA message, so that might need to be subtracted from that value
					// need more testing to confirm
					if !strings.Contains(*configOpts, "--servo_offset_threshold") {
						if frequencyTraceable {
							*configOpts += " --servo_offset_threshold " + strconv.FormatInt(maxHoldoverOffSet, 10)
						} else {
							*configOpts += " --servo_offset_threshold " + strconv.FormatInt(min(maxInSpecOffset, maxHoldoverOffSet), 10)
						}
					}
					if !strings.Contains(*configOpts, "--servo_num_offset_values") { // if consecutive smaller offsets (less than the threshold) are not observed, the system stays in S2
						*configOpts += " --servo_num_offset_values 10"
					}
				}
			}
		case syncEProcessName:
			configOpts = nodeProfile.Synce4lOpts
			configInput = nodeProfile.Synce4lConf
			socketPath = ""
			configFile = fmt.Sprintf("synce4l.%d.config", runID)
			configPath = fmt.Sprintf("%s/%s", configPrefix, configFile)
			messageTag = fmt.Sprintf("[synce4l.%d.config]", runID)
		case chronydProcessName:
			configOpts = nodeProfile.ChronydOpts
			configInput = nodeProfile.ChronydConf
			socketPath = ""
			configFile = fmt.Sprintf("chronyd.%d.config", runID)
			configPath = fmt.Sprintf("%s/%s", configPrefix, configFile)
			messageTag = fmt.Sprintf("[chronyd.%d.config]", runID)
		}

		output := &Ptp4lConf{}
		err = output.PopulatePtp4lConf(configInput, nil) // cli args not need as we already have clock type from ptp4l
		if err != nil {
			printNodeProfile(nodeProfile)
			return err
		}
		output.ResolveInterfaceNames(dn.interfaceResolver)

		if configOpts == nil || *configOpts == "" {
			glog.Infof("configOpts empty for profile %s, skipping process: %s", *nodeProfile.Name, pProcess)
			continue
		}
		glog.Infof("Processing %s for profile %s with opts: %s", pProcess, *nodeProfile.Name, *configOpts)

		if nodeProfile.Interface != nil && *nodeProfile.Interface != "" {
			output.AddInterfaceSection(*nodeProfile.Interface)
		} else {
			iface := string("")
			nodeProfile.Interface = &iface
		}

		if pProcess != chronydProcessName {
			output.ExtendGlobalSection(*nodeProfile.Name, messageTag, socketPath, pProcess)
		} else {
			output.setPtp4lConfOption("", "bindcmdaddress", ChronydSocketPath, true)
			output.profile_name = *nodeProfile.Name
		}

		// output, messageTag, socketPath, GPSPIPE_SERIALPORT, update_leapfile, os.Getenv("NODE_NAME")

		// This adds the flags needed for monitor
		addFlagsForMonitor(pProcess, configOpts, output, dn.stdoutToSocket)
		var configOutput string
		var relations *synce.Relations
		var ifaces config.IFaces
		if pProcess == syncEProcessName {
			configOutput, relations = output.RenderSyncE4lConf(nodeProfile.PtpSettings)
		} else {
			configOutput, ifaces = output.RenderPtp4lConf()
			for i := range ifaces {
				if len(upstreamPorts) > 0 && leadingNic == ifaces[i].Name {
					ifaces[i].Source = event.PTP4l
				}
			}
		}

		if configInput != nil {
			*configInput = configOutput
		}

		cmdLine = fmt.Sprintf("/usr/sbin/%s -f %s %s", pProcess, configPath, *configOpts)
		cmdLine = addScheduling(nodeProfile, cmdLine)
		if pProcess == phc2sysProcessName {
			haProfile, cmdLine = dn.ApplyHaProfiles(nodeProfile, cmdLine)
		}
		args := strings.Split(cmdLine, " ")
		cmd = exec.Command(args[0], args[1:]...)

		dprocess := ptpProcess{
			name:              pProcess,
			ifaces:            ifaces,
			processConfigPath: configPath,
			processSocketPath: socketPath,
			configName:        configFile,
			messageTag:        messageTag,
			exitCh:            make(chan bool),
			stopped:           true,
			logFilters:        logfilter.GetLogFilters(pProcess, messageTag, (*nodeProfile).PtpSettings),
			cmd:               cmd,
			depProcess:        []process{},
			nodeProfile:       *nodeProfile,
			clockType:         clockType,
			ptpClockThreshold: getPTPThreshold(nodeProfile),
			haProfile:         haProfile,
			syncERelations:    relations,
			logParser:         getParser(pProcess),
			tBCAttributes: tBCProcessAttributes{
				ttPortsConfigFile: controlledConfigFile, trPortsConfigFile: configFile,
				lastReportedState: event.PTP_NOTSET, lastAppliedState: event.PTP_NOTSET, offsetFilter: nil,
			},
			handler: dn.processManager.ptpEventHandler,
			dn:      dn,
		}

		if pProcess == ptp4lProcessName {
			if len(upstreamPorts) > 0 && clockType == event.BC {
				dprocess.tBCAttributes.trIfaceNames = upstreamPorts
				dprocess.tBCAttributes.perPortState = make(map[string]event.PTPState, len(upstreamPorts))
				for _, p := range upstreamPorts {
					dprocess.tBCAttributes.perPortState[p] = event.PTP_NOTSET
				}
				sInSyncConditionTh, thresholdConfigured := (*nodeProfile).PtpSettings["inSyncConditionThreshold"]
				if thresholdConfigured {
					dprocess.tBCAttributes.offsetThreshold, err = strconv.ParseFloat(sInSyncConditionTh, 64)
					if err != nil {
						return fmt.Errorf("failed to parse inSyncConditionThreshold: %s", err)
					}
				} else {
					dprocess.tBCAttributes.offsetThreshold = float64(getPTPThreshold(nodeProfile).MaxOffsetThreshold)
				}
				offsetEventWindowSize := defaultPtp4lOffsetEventWindowSize
				if sWindowSize, ok := (*nodeProfile).PtpSettings["ptp4lOffsetEventWindowSize"]; ok {
					if ws, parseErr := strconv.Atoi(sWindowSize); parseErr == nil && ws > 0 {
						offsetEventWindowSize = ws
					} else {
						glog.Warningf("invalid ptp4lOffsetEventWindowSize %q, using default %d", sWindowSize, defaultPtp4lOffsetEventWindowSize)
					}
				}
				dprocess.tBCAttributes.offsetEventWindow = utils.NewWindow(offsetEventWindowSize)
				dprocess.prepareTBCResources()
			}
		}

		// TODO HARDWARE PLUGIN for e810
		if pProcess == ptp4lProcessName {
			// Skip PMC creation for controlled profiles
			if controllingProfile, isControlled := (*nodeProfile).PtpSettings["controllingProfile"]; isControlled && controllingProfile != "" {
				// See DownstreamIWF
				glog.Infof("Skipping PMC monitoring for controlled profile %s", *nodeProfile.Name)
			} else if clockType == event.GM {
				glog.Infof("Skipping PMC monitoring for GM")
			} else {
				pmcClockType, clockTypeFound := (*nodeProfile).PtpSettings["clockType"]
				if !clockTypeFound {
					pmcClockType = string(clockType)
				}
				pmcProcess := NewPMCProcess(runID, dn.processManager.ptpEventHandler, pmcClockType)
				pmcProcess.CmdInit()
				// TODO addScheduling
				dprocess.depProcess = append(dprocess.depProcess, pmcProcess)
			}
		} else if pProcess == phc2sysProcessName {
			glog.Infof("Setting up phc2sys (%s)", clockType)
			// Delay phc2sys startup until the clock source has synchronized.
			dn.delayedStartupMu.Lock()
			dprocess.skipInitialStartup = "waiting for PHC synchronization before adjusting system time"
			dn.delayedStartupMu.Unlock()
			glog.Infof("Delaying phc2sys startup: %s", dprocess.skipInitialStartup)
		} else if pProcess == ts2phcProcessName { //& if the x plugin is enabled
			// T-BC: delay ts2phc until the same gate that enables DPLL inputs
			// (offset filter / PTPSourceQualified). T-GM must start ts2phc first.
			if profileClockType == TBC {
				dn.delayedStartupMu.Lock()
				dprocess.skipInitialStartup = "waiting for PTPSourceQualified (DPLL-enable) before disciplining follower PHCs"
				dn.delayedStartupMu.Unlock()
				glog.Infof("Delaying ts2phc startup: %s", dprocess.skipInitialStartup)
			}
			if clockType == event.GM {
				// If a HardwareConfig defines a GNSS source, locate the serial port and any GNSS initialization commands.
				var gnssInitCmds ublox.CommandList
				if nodeProfile.Name != nil && dn.hardwareConfigManager.ReadyHardwareConfigForProfile(*nodeProfile.Name) {
					gnssPort, gnssErr := dn.hardwareConfigManager.GetGNSSSerialPort(nodeProfile)
					if gnssErr != nil {
						glog.Warningf("HardwareConfig GNSS device detection failed: %v", gnssErr)
					} else if gnssPort != "" {
						glog.Infof("HardwareConfig GNSS device detected: %s (overriding ts2phc config)", gnssPort)
						output.gnss_serial_port = gnssPort
					}

					gnssInitCmds = dn.hardwareConfigManager.GetGNSSInitCommands(nodeProfile)
					glog.Infof("HardwareConfig GNSS initialization added %d additional commands", len(gnssInitCmds))
				}

				if output.gnss_serial_port == "" {
					output.gnss_serial_port = GPSDDefaultGNSSSerialPort
					glog.Warningf("Setting GNSS serial port to %s", output.gnss_serial_port)
				}
				gmInterface := dprocess.ifaces.GetLeadingInterface().Name
				glog.Infof("Working with GNSS serial port %s, leading iface %s", output.gnss_serial_port, gmInterface)

				// Record ublox init results (MON-HW, etc.) to NodePtpDevice status.
				// Replaces any previous "gnss" entries to avoid duplicates on re-init.
				// Additionally store on HardwareConfigManager when that path is active.
				gnssResultsFn := func(results []string) {
					dn.hwconfigsMu.Lock()
					defer dn.hwconfigsMu.Unlock()
					// Remove previous gnss entries
					filtered := (*dn.hwconfigs)[:0]
					for _, hw := range *dn.hwconfigs {
						if hw.DeviceID != "gnss" {
							filtered = append(filtered, hw)
						}
					}
					// Add current results
					for _, result := range results {
						filtered = append(filtered, ptpv1.HwConfig{
							DeviceID: "gnss",
							Status:   result,
						})
					}
					*dn.hwconfigs = filtered
				}

				gpsDaemon := &GPSD{
					name:          GPSD_PROCESSNAME,
					execMutex:     sync.Mutex{},
					cmd:           nil,
					serialPort:    output.gnss_serial_port,
					exitCh:        make(chan struct{}),
					gmInterface:   gmInterface,
					stopped:       false,
					messageTag:    messageTag,
					ublxTool:      nil,
					gnssInitCmds:  gnssInitCmds,
					gnssResultsFn: gnssResultsFn,
				}
				gpsDaemon.CmdInit()
				gpsDaemon.cmdLine = addScheduling(nodeProfile, gpsDaemon.cmdLine)
				args = strings.Split(gpsDaemon.cmdLine, " ")
				gpsDaemon.cmd = exec.Command(args[0], args[1:]...)
				dprocess.depProcess = append(dprocess.depProcess, gpsDaemon)

				// init gpspipe
				gpsPipeDaemon := &gpspipe{
					name:       GPSPIPE_PROCESSNAME,
					execMutex:  sync.Mutex{},
					cmd:        nil,
					serialPort: GPSPIPE_SERIALPORT,
					exitCh:     make(chan struct{}),
					stopped:    false,
					messageTag: messageTag,
				}
				gpsPipeDaemon.CmdInit()
				gpsPipeDaemon.cmdLine = addScheduling(nodeProfile, gpsPipeDaemon.cmdLine)
				args = strings.Split(gpsPipeDaemon.cmdLine, " ")
				gpsPipeDaemon.cmd = exec.Command(args[0], args[1:]...)
				dprocess.depProcess = append(dprocess.depProcess, gpsPipeDaemon)
			}
			// init dpll
			// TODO: Try to inject DPLL depProcess via plugin ?
			localMaxHoldoverOffSet := uint64(dpll.LocalMaxHoldoverOffSet)
			localHoldoverTimeout := uint64(dpll.LocalHoldoverTimeout)
			maxInSpecOffset := uint64(dpll.MaxInSpecOffset)
			var inSyncConditionTh uint64 = dpll.MaxInSpecOffset
			var inSyncConditionTimes uint64 = 1
			hardwareConfigInUse := nodeProfile.Name != nil && dn.hardwareConfigManager != nil &&
				dn.hardwareConfigManager.ReadyHardwareConfigForProfile(*nodeProfile.Name)
			sInSyncConditionTh, found1 := (*nodeProfile).PtpSettings["inSyncConditionThreshold"]
			if found1 {
				inSyncConditionTh, err = strconv.ParseUint(sInSyncConditionTh, 0, 64)
				if err != nil {
					return fmt.Errorf("failed to parse inSyncConditionThreshold: %s", err)
				}
			}
			sInSyncConditionTim, found2 := (*nodeProfile).PtpSettings["inSyncConditionTimes"]
			if found2 {
				inSyncConditionTimes, err = strconv.ParseUint(sInSyncConditionTim, 0, 64)
				if err != nil {
					return fmt.Errorf("failed to parse inSyncConditionTimes: %s", err)
				}
			}
			// HardwareConfig owns per-clock holdover and flag settings when active;
			// do not mix in legacy per-device overrides.
			if !hardwareConfigInUse {
				for key, value := range nodeProfile.PtpSettings {
					parsed, parseErr := strconv.ParseUint(value, 10, 64)
					if parseErr != nil {
						continue
					}
					switch key {
					case dpll.LocalMaxHoldoverOffSetStr:
						localMaxHoldoverOffSet = parsed
					case dpll.LocalHoldoverTimeoutStr:
						localHoldoverTimeout = parsed
					case dpll.MaxInSpecOffsetStr:
						maxInSpecOffset = parsed
					}
				}
			}

			phaseOffsetPinFilter := map[string]string{}

			var interfacesToUse config.IFaces
			var hardwareConfigIfaces config.IFaces
			if hardwareConfigInUse {
				hardwareConfigIfaces = dn.getInterfacesFromHardwareConfig(nodeProfile)
				if profileClockType == TBC {
					interfacesToUse = hardwareConfigIfaces
				} else {
					// Preserve ts2phc's GNSS/PPS source classification while
					// monitoring only PHCs described by HardwareConfig.
					for _, iface := range dprocess.ifaces {
						if _, configured := hardwareConfigInterfaceForTs2Phc(iface, hardwareConfigIfaces); configured {
							interfacesToUse = append(interfacesToUse, iface)
						} else {
							glog.Warningf("Skipping DPLL interface %s because its PHC is not configured by HardwareConfig", iface.Name)
						}
					}
				}
				if len(interfacesToUse) > 0 {
					glog.Infof("Using interfaces from HardwareConfig for profile %s: %v", *nodeProfile.Name, interfacesToUse)
				} else {
					glog.Warningf("Failed to derive DPLL interfaces from HardwareConfig for profile %s; no DPLL devices will be initialized", *nodeProfile.Name)
				}
			} else {
				interfacesToUse = dprocess.ifaces
			}

			for _, iface := range interfacesToUse {
				var eventSource []event.EventSource
				if iface.Source == event.GNSS || iface.Source == event.PPS ||
					(iface.Source == event.PTP4l && profileClockType == TBC) {
					if nodeProfile.PtpSettings[dpll.PtpSettingsDpllIgnoreKey(iface.Name)] == "true" {
						glog.Warningf("Skipping DPLL for %s because it is explicitly ignored", iface.Name)
						continue
					}

					flags := dpll.Flag(0)
					clockIDInterfaceName := iface.Name
					if hardwareConfigInUse && profileClockType != TBC {
						hwIface, configured := hardwareConfigInterfaceForTs2Phc(iface, hardwareConfigIfaces)
						if !configured {
							glog.Warningf("Skipping DPLL interface %s because its PHC is not configured by HardwareConfig", iface.Name)
							continue
						}
						clockIDInterfaceName = hwIface.Name
					}
					clockID, clockIDErr := dpllClockIDForInterface(nodeProfile.PtpSettings, clockIDInterfaceName)
					if clockIDErr != nil {
						glog.Warningf("Skipping DPLL interface %s: %v; DPLL will not be monitored", iface.Name, clockIDErr)
						continue
					}

					deviceLocalMaxHoldoverOffSet := localMaxHoldoverOffSet
					deviceLocalHoldoverTimeout := localHoldoverTimeout
					deviceMaxInSpecOffset := maxInSpecOffset

					glog.Info("Init dpll: ptp settings ", (*nodeProfile).PtpSettings)
					for k, v := range (*nodeProfile).PtpSettings {
						glog.Info("Init dpll: ptp kv ", k, " ", v)
						if strings.Contains(k, strings.Join([]string{iface.Name, "phaseOffset"}, ".")) {
							filterKey := strings.Split(k, ".")
							property := filterKey[len(filterKey)-1]
							phaseOffsetPinFilter[property] = v
							glog.Infof("dpll phase offset filter property: %s[%s]=%s", iface.Name, property, v)
							continue
						}
						if hardwareConfigInUse {
							continue
						}
						i, err := strconv.ParseUint(v, 10, 64)
						if err != nil {
							continue
						}
						if k == dpll.PtpSettingsDpllFlagsKey(iface.Name) {
							flags = dpll.Flag(i)
						}
					}

					// Try to get holdover parameters from HardwareConfig (new system)
					// This takes precedence over plugin-provided values for better declarative configuration
					profileName := ""
					if nodeProfile.Name != nil {
						profileName = *nodeProfile.Name
					}
					if hardwareConfigInUse {
						if holdoverParams := dn.getHoldoverParameters(profileName, clockID); holdoverParams != nil {
							deviceMaxInSpecOffset = holdoverParams.MaxInSpecOffset
							deviceLocalMaxHoldoverOffSet = holdoverParams.LocalMaxHoldoverOffset
							deviceLocalHoldoverTimeout = holdoverParams.LocalHoldoverTimeout
							glog.Infof("Using holdover parameters from HardwareConfig for clock %#x: MaxInSpec=%dns, LocalMaxOffset=%dns, Timeout=%ds",
								clockID, deviceMaxInSpecOffset, deviceLocalMaxHoldoverOffSet, deviceLocalHoldoverTimeout)
						} else {
							glog.Infof("HardwareConfig has no holdover parameters for clock %#x; using DPLL defaults", clockID)
						}
					} else {
						glog.Infof("Using holdover parameters from profile/plugin for clock %#x: MaxInSpec=%dns, LocalMaxOffset=%dns, Timeout=%ds",
							clockID, deviceMaxInSpecOffset, deviceLocalMaxHoldoverOffSet, deviceLocalHoldoverTimeout)
					}

					// Try to get DPLL flags from HardwareConfig (new system)
					// This takes precedence over plugin-provided values
					if hardwareConfigInUse {
						if hwFlags := dn.getDPLLFlags(profileName, clockID); hwFlags != nil {
							flags = *hwFlags
							glog.Infof("Using DPLL flags from HardwareConfig for clock %#x: %d", clockID, flags)
						}
					}

					// Hardware-slaved DPLLs (e.g. E830 CF cards, identified by
					// FlagOnlyPhaseStatus) never perform holdover
					if flags&dpll.FlagOnlyPhaseStatus == dpll.FlagOnlyPhaseStatus {
						deviceLocalMaxHoldoverOffSet = 0
						deviceLocalHoldoverTimeout = 1 // do not divide by zero in case it is ever used
						deviceMaxInSpecOffset = 0
						glog.Infof("Resetting holdover parameters for %s (FlagOnlyPhaseStatus): not applicable for hardware-slaved DPLLs", iface.Name)
					}

					eventSource = []event.EventSource{iface.Source}
					// pass array of ifaces which has source + clockId -
					// here we have multiple dpll objects identified by clock id
					// depends on will be either PPS or  GNSS,
					// ONLY the one with GNSS dependency will go to HOLDOVER
					dpllDaemon := dpll.NewDpll(clockID, deviceLocalMaxHoldoverOffSet, deviceLocalHoldoverTimeout,
						deviceMaxInSpecOffset, iface.Name, eventSource, dpll.NONE, dn.GetPhaseOffsetPinFilter(nodeProfile),
						// Used only in T-BC in-sync condition:
						inSyncConditionTh, inSyncConditionTimes, flags)
					glog.Infof("depending on %s", dpllDaemon.DependsOn())
					// Set hardwareconfig handler if hardwareconfig manager is available
					dpllDaemon.SetHardwareConfigHandler(func(devices []*dpllnl.DoDeviceGetReply) error {
						return dn.hardwareConfigManager.ProcessDPLLDeviceNotifications(devices)
					})
					dpllDaemon.CmdInit()
					dprocess.depProcess = append(dprocess.depProcess, dpllDaemon)
				}
			}
		}
		err = os.WriteFile(configPath, []byte(configOutput), 0o644)
		if err != nil {
			printNodeProfile(nodeProfile)
			return fmt.Errorf("failed to write the configuration file named %s: %v", configPath, err)
		}

		printNodeProfile(nodeProfile)
		dn.processManager.process = append(dn.processManager.process, &dprocess)
		dn.pluginManager.RegisterEnableCallback(dprocess.name, dprocess.cmdSetEnabled)
		glog.Infof("Added %s process to process manager for profile %s", pProcess, *nodeProfile.Name)

	}
	glog.Infof("Completed applyNodePtpProfile for profile %s, total processes in manager: %d", *nodeProfile.Name, len(dn.processManager.process))
	return nil
}

func hardwareConfigInterfaceForTs2Phc(ts2phcIface config.Iface, hardwareConfigIfaces config.IFaces) (config.Iface, bool) {
	tsPhcID := ts2phcIface.PhcId
	if tsPhcID == "" {
		tsPhcID = ptpnetwork.GetPhcId(ts2phcIface.Name)
	}

	for _, hwIface := range hardwareConfigIfaces {
		hwPhcID := hwIface.PhcId
		if hwPhcID == "" {
			hwPhcID = ptpnetwork.GetPhcId(hwIface.Name)
		}
		if tsPhcID != "" && hwPhcID != "" {
			if tsPhcID == hwPhcID {
				return hwIface, true
			}
			continue
		}

		// If PHC identity cannot be obtained, preserve the prior exact-name
		// behavior rather than matching interfaces by an unknown identity.
		if hwIface.Name == ts2phcIface.Name {
			return hwIface, true
		}
	}
	return config.Iface{}, false
}

func dpllClockIDForInterface(ptpSettings map[string]string, iface string) (uint64, error) {
	key := fmt.Sprintf("%s[%s]", dpll.ClockIdStr, iface)
	value, found := ptpSettings[key]
	if !found || strings.TrimSpace(value) == "" {
		return 0, fmt.Errorf("clock ID setting %q is missing or empty", key)
	}

	clockID, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid clock ID %q for interface %s: %w", value, iface, err)
	}
	// Clock ID 0 is valid for netdevsim; CNF-30744 tracks replacing it with a
	// non-zero ID in the simulator.
	return clockID, nil
}

func (dn *Daemon) GetPhaseOffsetPinFilter(nodeProfile *ptpv1.PtpProfile) map[string]map[string]string {
	phaseOffsetPinFilter := map[string]map[string]string{}
	for k, v := range (*nodeProfile).PtpSettings {
		if strings.Contains(k, "phaseOffsetFilter") {
			filterKey := strings.Split(k, ".")
			property := filterKey[len(filterKey)-1]
			clockIdStr := filterKey[len(filterKey)-2]
			if len(phaseOffsetPinFilter[clockIdStr]) == 0 {
				phaseOffsetPinFilter[clockIdStr] = map[string]string{}
			}
			phaseOffsetPinFilter[clockIdStr][property] = v
			continue
		}
	}
	return phaseOffsetPinFilter
}

// Add fifo scheduling if specified in nodeProfile
func addScheduling(nodeProfile *ptpv1.PtpProfile, cmdLine string) string {
	if nodeProfile.PtpSchedulingPolicy != nil && *nodeProfile.PtpSchedulingPolicy == "SCHED_FIFO" {
		if nodeProfile.PtpSchedulingPriority == nil {
			glog.Errorf("Priority must be set for SCHED_FIFO; using default scheduling.")
			return cmdLine
		}
		priority := *nodeProfile.PtpSchedulingPriority
		if priority < 1 || priority > 65 {
			glog.Errorf("Invalid priority %d; using default scheduling.", priority)
			return cmdLine
		}
		cmdLine = fmt.Sprintf("/bin/chrt -f %d %s", priority, cmdLine)
		glog.Infof(cmdLine)
		return cmdLine
	}
	return cmdLine
}

func processStatus(c net.Conn, processName, messageTag string, status int64) {
	cfgName := strings.Replace(strings.Replace(messageTag, "]", "", 1), "[", "", 1)
	if cfgName != "" {
		cfgName = strings.Split(cfgName, MessageTagSuffixSeperator)[0]
	}
	// ptp4l[5196819.100]: [ptp4l.0.config] PTP_PROCESS_STOPPED:0/1

	if c == nil {
		glog.V(14).Infof("processStatus: process=%s config=%s status=%d via=prometheus", processName, cfgName, status)
		UpdateProcessStatusMetrics(processName, cfgName, status)
		return
	}
	glog.V(14).Infof("processStatus: process=%s config=%s status=%d via=socket", processName, cfgName, status)
	logProcessStatus(processName, cfgName, status, c)
}

func logProcessStatus(processName string, cfgName string, status int64, c net.Conn) {
	if c == nil {
		return
	}
	message := fmt.Sprintf("%s[%d]:[%s] PTP_PROCESS_STATUS:%d", processName, time.Now().Unix(), cfgName, status)
	glog.Info(message)
	_, err := c.Write([]byte(message + "\n"))
	if err != nil {
		glog.Errorf("Write error sending ptp4l/phc2sys process healths status%s:", err)
	}
}

// prepareTBCResources prepares cached resources for T-BC processing
// This method caches expensive operations that would otherwise be repeated 16x/second
func (p *ptpProcess) prepareTBCResources() {
	// Cache hardwareconfig availability (expensive lookup)
	if p.dn != nil {
		vTbcHasHardwareConfig = p.dn.hardwareConfigManager.HasHardwareConfigForProfile(&p.nodeProfile)
	}

	// Cache PTP state detector instance (expensive creation)
	if vTbcHasHardwareConfig {
		p.tbcStateDetector = p.dn.hardwareConfigManager.GetPTPStateDetector()
	}
}

// tBCTransitionCheck performs ultra-fast T-BC transition detection (called 16x/second)
// Uses cached values and optimized processing to minimize performance impact
func (p *ptpProcess) tBCTransitionCheck(output string, pm *plugin.PluginManager) {
	// Use cached hardwareconfig availability (no expensive lookups)
	if vTbcHasHardwareConfig && p.tbcStateDetector != nil {
		// Hardwareconfig path: Use cached PTP state detector
		p.processTBCTransitionHardwareConfig(output)
	} else {
		// Legacy path: Use optimized string matching
		p.processTBCTransitionLegacy(output, pm)
	}
}

// checkOffsetFilterAndTransition checks if offset filter conditions are met and transitions to LOCKED state
// This function is called for every log line when processing the TR ports config file.
// It collects offset samples and only transitions when the filter is full and mean offset is below threshold.
// The transitionAction callback is called when conditions are met to perform the actual transition.
func (p *ptpProcess) checkOffsetFilterAndTransition(transitionAction func()) {
	if p.configName != p.tBCAttributes.trPortsConfigFile || p.tBCAttributes.offsetFilter == nil {
		return
	}

	p.tBCAttributes.offsetFilter.Insert(math.Abs(p.offset))
	if p.tBCAttributes.lastReportedState == event.PTP_LOCKED &&
		p.tBCAttributes.lastAppliedState != event.PTP_LOCKED {
		// Require filter to be full before sending event to ensure meaningful filtering
		if p.tBCAttributes.offsetFilter.IsFull() {
			tempOffset := p.tBCAttributes.offsetFilter.Mean()
			glog.Infof("Filtered Offset: %f, threshold %f", tempOffset, p.tBCAttributes.offsetThreshold)
			if tempOffset < p.tBCAttributes.offsetThreshold {
				glog.Infof("T-BC MOVE TO NORMAL STATE")
				transitionAction()
				p.tBCAttributes.lastAppliedState = event.PTP_LOCKED
			}
		}
	}
}

// sendPtp4lOffsetEvent inserts the current ptp4l offset into a sliding window and,
// once per second, sends the window average to the T-BC state machine via the event
// channel. This gives event_tbc.go visibility into ptp4l-level offsets for
// freeRunCondition and getLargestOffset calculations.
func (p *ptpProcess) sendPtp4lOffsetEvent() {
	if p.configName != p.tBCAttributes.trPortsConfigFile || p.tBCAttributes.offsetEventWindow == nil {
		return
	}
	p.tBCAttributes.offsetEventWindow.Insert(p.offset)

	nowSec := time.Now().Unix()
	if nowSec == p.tBCAttributes.lastOffsetEventSec {
		return
	}
	p.tBCAttributes.lastOffsetEventSec = nowSec

	avgOffset := int64(p.tBCAttributes.offsetEventWindow.Mean())
	glog.Infof("PTP4l offset event: %d", avgOffset)
	select {
	case p.eventCh <- event.Event{
		Source:    event.PTP4l,
		CfgName:   p.configName,
		IFace:     p.tBCAttributes.activeTRPort(),
		ClockType: p.clockType,
		Time:      time.Now().UnixMilli(),
		Data: &event.PTPData{
			State: p.tBCAttributes.lastReportedState,
			Values: map[event.ValueType]any{
				event.OFFSET: avgOffset,
			},
		},
	}:
	default:
	}
}

// processTBCTransitionHardwareConfig handles T-BC transitions using hardwareconfig.
// Tracks per-port state and derives aggregate state:
//   - Any upstream port in SLAVE -> aggregate LOCKED
//   - All upstream ports lost SLAVE -> aggregate LOST (enter holdover)
//
// During a switchover (one port loses SLAVE, BMCA promotes the other), there is a
// brief gap where no port is SLAVE. Entering holdover during this gap is correct
// because the DPLL is not being disciplined by PTP. When the new port reaches SLAVE,
// the offset filter will confirm stability before exiting holdover.
func (p *ptpProcess) processTBCTransitionHardwareConfig(output string) {
	portName, conditionType := p.tbcStateDetector.DetectStateChange(output)

	switch conditionType {
	case hardwareconfig.ConditionTypeLocked:
		p.tBCAttributes.perPortState[portName] = event.PTP_LOCKED
		p.tBCAttributes.activePort = portName
		p.tBCAttributes.lastReportedState = event.PTP_LOCKED
		glog.Infof("T-BC port %s LOCKED (reported state)", portName)
		p.tBCAttributes.offsetFilter = utils.NewWindow(offsetFilterSize)

	case hardwareconfig.ConditionTypeLost:
		p.tBCAttributes.perPortState[portName] = event.PTP_FREERUN
		glog.Infof("T-BC port %s lost SLAVE", portName)

		if p.tBCAttributes.allPortsLost() {
			if err := p.dn.hardwareConfigManager.ApplyConditionForProfile(&p.nodeProfile, hardwareconfig.ConditionTypeLost); err != nil {
				glog.Errorf("Failed to apply hardware config for '%s' condition: %v", hardwareconfig.ConditionTypeLost, err)
			} else {
				glog.Infof("Successfully applied hardware config for '%s' condition", hardwareconfig.ConditionTypeLost)
			}

			p.tBCAttributes.lastReportedState = event.PTP_FREERUN
			p.tBCAttributes.activePort = ""
			p.tBCAttributes.offsetFilter = nil
			glog.Info("T-BC all upstream ports lost - MOVE TO HOLDOVER")
			p.sendPtp4lEvent()
			p.tBCAttributes.lastAppliedState = event.PTP_HOLDOVER
		}
	}

	p.checkOffsetFilterAndTransition(func() {
		if err := p.dn.hardwareConfigManager.ApplyConditionForProfile(&p.nodeProfile, hardwareconfig.ConditionTypeLocked); err != nil {
			glog.Errorf("Failed to apply hardware config for '%s' condition: %v", hardwareconfig.ConditionTypeLocked, err)
		} else {
			glog.Infof("Successfully applied hardware config for '%s' condition", hardwareconfig.ConditionTypeLocked)
		}
		p.sendPtp4lEvent()
		if p.dn != nil {
			p.dn.NotifyTs2phcSourceQualified(p.nodeProfile.Name)
		}
	})
}

// processTBCTransitionLegacy is the original implementation as ultimate fallback
func (p *ptpProcess) processTBCTransitionLegacy(output string, pm *plugin.PluginManager) {
	portMatched := false
	for _, iface := range p.tBCAttributes.trIfaceNames {
		if strings.Contains(output, iface) {
			portMatched = true
			break
		}
	}
	if portMatched {
		if strings.Contains(output, "to SLAVE on MASTER_CLOCK_SELECTED") {
			portName := parser.ExtractPortName(output)
			if portName != "" {
				if len(p.tBCAttributes.trIfaceNames) > 1 && !slices.Contains(p.tBCAttributes.trIfaceNames, portName) {
					glog.Warningf("Ignoring non-TR port in legacy MASTER_CLOCK_SELECTED event: %s", portName)
				} else {
					p.tBCAttributes.activePort = portName
					glog.Infof("T-BC active upstream port: %s", portName)
				}
			}
			p.tBCAttributes.lastReportedState = event.PTP_LOCKED
			p.tBCAttributes.offsetFilter = utils.NewWindow(offsetFilterSize)
		} else if strings.Contains(output, "to MASTER on ANNOUNCE_RECEIPT_TIMEOUT_EXPIRES") ||
			strings.Contains(output, "SLAVE to") {
			pm.AfterRunPTPCommand(&p.nodeProfile, "tbc-ho-entry")
			p.tBCAttributes.lastReportedState = event.PTP_FREERUN
			glog.Info("T-BC MOVE TO HOLDOVER")
			p.sendPtp4lEvent()
			p.tBCAttributes.lastAppliedState = event.PTP_HOLDOVER
			p.tBCAttributes.offsetFilter = nil
		}
	}

	p.checkOffsetFilterAndTransition(func() {
		pm.AfterRunPTPCommand(&p.nodeProfile, "tbc-ho-exit")
		p.sendPtp4lEvent()
		if p.dn != nil {
			p.dn.NotifyTs2phcSourceQualified(p.nodeProfile.Name)
		}
	})
}

// cmdRun runs given ptpProcess and restarts on errors
// processOutput handles shared per-line processing for all process types:
// chronyd prefix, plugin processing, clock ID replacement, log filtering,
// metrics extraction, TBC transition check, and HA failover.
func (p *ptpProcess) processOutput(output string, pm *plugin.PluginManager, profileClockType string) string {
	if p.name == chronydProcessName {
		output = fmt.Sprintf("%s[%d]%s: %s", chronydProcessName, p.cmd.Process.Pid, p.messageTag, output)
	}
	output = pm.ProcessLog(p.name, output)
	output = p.replaceClockID(output)
	printWhenNotEmpty(logfilter.FilterOutput(p.logFilters, output))
	p.processPTPMetrics(output)
	if p.name == ptp4lProcessName {
		if profileClockType == TBC {
			p.tBCTransitionCheck(output, pm)
		}
	} else if p.name == phc2sysProcessName && len(p.haProfile) > 0 {
		p.announceHAFailOver(nil, output)
	}
	return output
}

// runScanner reads process stdout without delay so the pipe never backs
// up, processes each line, and pushes the result to lineCh for the
// socket-writer. It closes lineCh when the scanner finishes.
func (p *ptpProcess) runScanner(cmdReader io.Reader, lineCh chan<- string, pm *plugin.PluginManager, profileClockType string) {
	scanner := bufio.NewScanner(cmdReader)
	for scanner.Scan() {
		output := p.processOutput(scanner.Text(), pm, profileClockType)
		select {
		case lineCh <- output:
		default:
			glog.Warning("liveGate: lineCh full, dropping line for socket forwarding")
		}
	}
	close(lineCh)
}

func (p *ptpProcess) drainBufferedLines(lineCh <-chan string) (int, bool) {
	drained := 0
	for {
		select {
		case output, ok := <-lineCh:
			if !ok {
				return drained, true
			}
			if p.name == phc2sysProcessName && len(p.haProfile) > 0 {
				p.announceHAFailOver(p.c, output)
			}
			drained++
		default:
			return drained, false
		}
	}
}

// runSocketWriter connects to the event socket, waits for the live gate
// (replay) to complete, drains stale lines, then forwards live lines to
// CEP. On write failure it reconnects automatically.
func (p *ptpProcess) runSocketWriter(lineCh <-chan string, doneCh chan<- struct{}) {
	var err error
connect:
	glog.V(14).Infof("socket-writer[%s]: attempting dial to event socket", p.name)
	select {
	case <-p.exitCh:
		glog.V(14).Infof("socket-writer[%s]: exitCh during dial, returning", p.name)
		doneCh <- struct{}{}
		return
	default:
		p.c, err = dialSocket()
		if err != nil {
			glog.V(14).Infof("socket-writer[%s]: dial failed: %v, retrying", p.name, err)
			goto connect
		}
	}
	glog.V(14).Infof("socket-writer[%s]: dial succeeded, waiting for liveGate", p.name)
	p.dn.liveGate.Wait(liveGateTimeout)
	glog.V(14).Infof("socket-writer[%s]: liveGate passed, sending LIVE_START", p.name)
	if _, err2 := fmt.Fprintf(p.c, "%s\n", liveStartCommand); err2 != nil {
		glog.Errorf("failed to write LIVE_START marker: %v", err2)
		goto connect
	}
	glog.V(14).Infof("socket-writer[%s]: LIVE_START sent, draining stale buffer", p.name)
	{
		drained, closed := p.drainBufferedLines(lineCh)
		if closed {
			glog.V(14).Infof("socket-writer[%s]: lineCh closed during drain", p.name)
			doneCh <- struct{}{}
			return
		}
		glog.V(14).Infof("socket-writer[%s]: drained %d stale lines, sending processStatus UP", p.name, drained)
	}

	processStatus(p.c, p.name, p.messageTag, PtpProcessUp)
	for _, d := range p.depProcess {
		if d != nil {
			d.ProcessStatus(p.c, PtpProcessUp)
		}
	}
	glog.V(14).Infof("socket-writer[%s]: starting line forwarding loop", p.name)

	for output := range lineCh {
		if p.name == phc2sysProcessName && len(p.haProfile) > 0 {
			p.announceHAFailOver(p.c, output)
		}
		line := removeMessageSuffix(output) + "\n"
		_, err2 := p.c.Write([]byte(line))
		if err2 != nil {
			glog.Errorf("socket-writer[%s]: write error: %v, reconnecting. line=%s", p.name, err2, output)
			goto connect
		}
	}
	glog.V(14).Infof("socket-writer[%s]: lineCh closed, forwarding done", p.name)
	doneCh <- struct{}{}
}

func (p *ptpProcess) cmdRun(stdoutToSocket bool, pm *plugin.PluginManager) {
	cmd := p.cmd
	stopped := p.getAndSetStopped(false)
	if !stopped {
		glog.Infof("%s is already running", p.name)
		return
	}
	doneCh := make(chan struct{})
	defer func() {
		if stdoutToSocket && p.c != nil {
			if err := p.c.Close(); err != nil {
				glog.Errorf("closing connection returned error %s", err)
			}
		}
		p.exitCh <- true
	}()

	profileClockType, pctFound := p.nodeProfile.PtpSettings["clockType"]
	if !pctFound {
		profileClockType = string(event.ClockUnset)
	}
	for {
		glog.Infof("Starting %s...", p.name)
		glog.Infof("%s cmd: %+v", p.name, cmd)

		cmdReader, err := cmd.StdoutPipe()
		if err != nil {
			glog.Errorf("CmdRun() error creating StdoutPipe for %s: %v", p.name, err)
			break
		}

		cmd.Stderr = cmd.Stdout

		startAttempted, startErr := p.startCmd(cmd)
		if startAttempted {
			glog.Infof("starting %s...", p.name)
			if startErr != nil {
				glog.Errorf("CmdRun() error starting %s, will retry: %v", p.name, startErr)
			} else {
				if !stdoutToSocket {
					scanner := bufio.NewScanner(cmdReader)
					processStatus(nil, p.name, p.messageTag, PtpProcessUp)
					go func() {
						for scanner.Scan() {
							p.processOutput(scanner.Text(), pm, profileClockType)
						}
						doneCh <- struct{}{}
					}()
				} else {
					lineCh := make(chan string, 256)
					go p.runScanner(cmdReader, lineCh, pm, profileClockType)
					go p.runSocketWriter(lineCh, doneCh)
				}
				<-doneCh
				err = cmd.Wait()

				glog.Infof("done waiting for %s...", p.name)
				if err != nil {
					glog.Errorf("CmdRun() error waiting for %s: %v", p.name, err)
				}
				if stdoutToSocket && p.c != nil {
					glog.V(14).Infof("cmdRun[%s]: process ended, sending DOWN via socket", p.name)
					processStatus(p.c, p.name, p.messageTag, PtpProcessDown)
				} else {
					glog.V(14).Infof("cmdRun[%s]: process ended, sending DOWN via prometheus", p.name)
					processStatus(nil, p.name, p.messageTag, PtpProcessDown)
				}
				p.updateGMStatusOnProcessDown(p.name)
			}
		}

		if profileClockType == TBC && p.name == ptp4lProcessName {
			pm.AfterRunPTPCommand(&p.nodeProfile, "reset-to-default")
		}
		time.Sleep(connectionRetryInterval)
		if p.Stopped() {
			glog.Infof("Not recreating %s...", p.name)
			break
		} else {
			glog.Infof("Recreating %s...", p.name)
			newCmd := exec.Command(cmd.Args[0], cmd.Args[1:]...)
			cmd = newCmd
		}
		if stdoutToSocket && p.c != nil {
			glog.V(14).Infof("cmdRun[%s]: closing old socket connection before restart", p.name)
			if err2 := p.c.Close(); err2 != nil {
				glog.Errorf("closing connection returned error %s", err2)
			}
		}
	}
}

// for ts2phc along with processing metrics need to identify event
func (p *ptpProcess) processPTPMetrics(output string) {
	state := event.PTP_FREERUN
	if p.logParser != nil {
		processWithParser(p, output)
	} else if p.name == syncEProcessName {
		configName := strings.Replace(strings.Replace(p.messageTag, "]", "", 1), "[", "", 1)
		if configName == "" {
			return
		}
		logEntry := synce.ParseLog(output)
		p.ProcessSynceEvents(logEntry)
	} else {
		configName, source, ptpOffset, clockState, iface := extractMetrics(p.messageTag, p.name, p.ifaces, output, p.c == nil)
		p.hasCollectedMetrics = true
		p.offset = ptpOffset
		if iface != "" { // for ptp4l/phc2sys this function only update metrics
			var values map[event.ValueType]interface{}
			ifaceName := masterOffsetIface.getByAlias(configName, iface).name
			if iface != clockRealTime && p.name == ts2phcProcessName {
				eventSource := p.ifaces.GetEventSource(ifaceName)
				if eventSource == event.GNSS {
					values = map[event.ValueType]interface{}{event.NMEA_STATUS: int64(1)}
				}
			}
			// ts2phc has to be handled differently since it announce holdover state when gnss is lost
			// TODO: verify how 1pps is handled when lost
			switch clockState {
			case FREERUN:
				state = event.PTP_FREERUN
			case LOCKED:
				state = event.PTP_LOCKED
			case HOLDOVER:
				state = event.PTP_HOLDOVER // consider s1 state as holdover,this passed to event to create metrics and events
			}
			p.ProcessTs2PhcEvents(ptpOffset, source, ifaceName, state, values)
		}
	}
}

// cmdStop stops ptpProcess launched by cmdRun.
// Only one caller owns the stop: stopCmd prevents concurrent waiters
// on the unbuffered exitCh.
func (p *ptpProcess) cmdStop() {
	glog.Infof("stopping %s...", p.name)
	cmd, stopping := p.stopCmd()
	if cmd == nil {
		glog.Infof("cmdStop is nil %s", p.name)
		return
	}
	if !stopping {
		glog.Infof("%s is already stopped", p.name)
		return
	}
	glog.Infof("%s setStopped true", p.name)

	if cmd.Process != nil {
		glog.Infof("Sending TERM to (%s) PID: %d", p.name, cmd.Process.Pid)
		err := cmd.Process.Signal(syscall.SIGTERM)
		if err != nil {
			// If the process is already terminated, we will get an error here
			glog.Errorf("failed to send SIGTERM to %s (%d): %v", p.name, cmd.Process.Pid, err)
			return
		}
	} else {
		glog.Infof("not Sending TERM to (%s) which is nil", p.name)
	}
	<-p.exitCh
}

func (p *ptpProcess) cmdSetEnabled(enabled bool) {
	glog.Infof("cmdSetEnabled %s set to %t", p.name, enabled)
	switch p.name {
	case chronydProcessName, phc2sysProcessName, ts2phcProcessName:
		p.cmdSetEnabledMutex.Lock()
		defer p.cmdSetEnabledMutex.Unlock()
		if enabled {
			// Respect the delayed-startup gate. ntpfailover may call enable during
			// chronyd's first log line, long before PHC/UTC offset is ready; starting
			// then makes phc2sys exit ("failed to get UTC offset") and cmdRun
			// crash-loops it. Release paths (HandleDelayedPhc2sysStartup /
			// TryReleaseDelayedTs2phc) clear skipInitialStartup before calling us.
			if p.skipInitialStartup != "" {
				glog.Infof("cmdSetEnabled %s deferred: %s", p.name, p.skipInitialStartup)
				return
			}
			if p.Stopped() && p.cmd != nil {
				cmd := p.cmd
				newCmd := exec.Command(cmd.Args[0], cmd.Args[1:]...)
				p.cmd = newCmd
				go p.cmdRun(p.dn.stdoutToSocket, &p.dn.pluginManager)
			}
		} else {
			// Never block the caller on exitCh. ProcessLog (and thus ntpfailover)
			// runs on the process stdout scanner; a synchronous cmdStop from that
			// path deadlocks because exitCh is only signaled after the scanner ends.
			go p.cmdStop()
		}
	default:
		glog.Warningf("cmdSetEnabled called for unhandled process %s", p.name)
	}
}

func getPTPThreshold(nodeProfile *ptpv1.PtpProfile) *ptpv1.PtpClockThreshold {
	if nodeProfile.PtpClockThreshold != nil {
		return &ptpv1.PtpClockThreshold{
			HoldOverTimeout:    nodeProfile.PtpClockThreshold.HoldOverTimeout,
			MaxOffsetThreshold: nodeProfile.PtpClockThreshold.MaxOffsetThreshold,
			MinOffsetThreshold: nodeProfile.PtpClockThreshold.MinOffsetThreshold,
		}
	}
	if isNtpFailoverEnabled(nodeProfile) {
		return &ptpv1.PtpClockThreshold{
			HoldOverTimeout:    5,
			MaxOffsetThreshold: 1000,
			MinOffsetThreshold: -1000,
		}
	}
	return &ptpv1.PtpClockThreshold{
		HoldOverTimeout:    5,
		MaxOffsetThreshold: 100,
		MinOffsetThreshold: -100,
	}
}

func isNtpFailoverEnabled(nodeProfile *ptpv1.PtpProfile) bool {
	pluginOpts, ok := nodeProfile.Plugins["ntpfailover"]
	if !ok || pluginOpts == nil {
		return false
	}
	var opts struct {
		GnssFailover bool `json:"gnssFailover"`
	}
	if err := json.Unmarshal(pluginOpts.Raw, &opts); err != nil {
		return false
	}
	return opts.GnssFailover
}

func (p *ptpProcess) MonitorEvent(offset float64, clockState string) {
	// not implemented
}

// HandleDelayedPhc2sysStartup checks if phc2sys was delayed and if the current offset is within the 1s threshold, starts it.
func (dn *Daemon) HandleDelayedPhc2sysStartup(source string, offset float64, profileName *string) {
	if profileName == nil {
		return
	}
	if !dn.delayedPhc2sys.Load() {
		return
	}
	if math.Abs(offset) < 1000000000 {
		dn.delayedStartupMu.Lock()
		if !dn.delayedPhc2sys.Load() { // re-check under lock
			dn.delayedStartupMu.Unlock()
			return
		}
		for _, proc := range dn.processManager.findProcessesByName(phc2sysProcessName) {
			if proc.skipInitialStartup == "" || proc.nodeProfile.Name == nil {
				continue
			}
			// Match if the reporting process is in the same profile as phc2sys,
			// or in one of phc2sys's HA-linked profiles. The latter handles the
			// case where phc2sys is in a dedicated profile with no ptp4l of its
			// own (e.g. test-dual-nic-bc-ha with haProfiles=master1,master2).
			_, linkedByHA := proc.haProfile[*profileName]
			if *proc.nodeProfile.Name == *profileName || linkedByHA {
				glog.Infof("%s offset is %f (sub-second); enabling %s", source, offset, proc.name)
				proc.skipInitialStartup = ""
				proc.cmdSetEnabled(true)
				dn.pluginManager.AfterRunPTPCommand(&proc.nodeProfile, proc.name)
			}
		}
		// Only clear the daemon-wide flag once no phc2sys processes remain delayed.
		phc2sysStillDelayed := false
		for _, proc := range dn.processManager.findProcessesByName(phc2sysProcessName) {
			if proc.skipInitialStartup != "" {
				phc2sysStillDelayed = true
				break
			}
		}
		if !phc2sysStillDelayed {
			dn.delayedPhc2sys.Store(false)
		}
		dn.delayedStartupMu.Unlock()
		// phc2sys may have been the last blocker for a already-qualified ts2phc.
		dn.TryReleaseDelayedTs2phc(profileName)
	}
}

// NotifyTs2phcSourceQualified records that the T-BC DPLL-enable / offset-filter
// gate has been met and attempts to start any delayed ts2phc processes.
func (dn *Daemon) NotifyTs2phcSourceQualified(profileName *string) {
	dn.ts2phcSourceQualified.Store(true)
	dn.TryReleaseDelayedTs2phc(profileName)
}

// TryReleaseDelayedTs2phc starts delayed T-BC ts2phc processes once the
// DPLL-enable gate has fired and phc2sys (if present) is no longer delayed.
func (dn *Daemon) TryReleaseDelayedTs2phc(profileName *string) {
	if !dn.delayedTs2phc.Load() || !dn.ts2phcSourceQualified.Load() {
		return
	}
	dn.delayedStartupMu.Lock()
	defer dn.delayedStartupMu.Unlock()
	if !dn.delayedTs2phc.Load() || !dn.ts2phcSourceQualified.Load() {
		return
	}
	if dn.phc2sysBlocksTs2phcLocked(profileName) {
		glog.Infof("ts2phc remains delayed: waiting for phc2sys release before starting")
		return
	}
	for _, proc := range dn.processManager.findProcessesByName(ts2phcProcessName) {
		if proc.skipInitialStartup == "" || proc.nodeProfile.Name == nil {
			continue
		}
		if profileName != nil && *proc.nodeProfile.Name != *profileName {
			_, linkedByHA := proc.haProfile[*profileName]
			if !linkedByHA {
				continue
			}
		}
		glog.Infof("PTPSourceQualified (DPLL-enable) met; enabling %s", proc.name)
		proc.skipInitialStartup = ""
		proc.cmdSetEnabled(true)
		dn.pluginManager.AfterRunPTPCommand(&proc.nodeProfile, proc.name)
	}
	for _, proc := range dn.processManager.findProcessesByName(ts2phcProcessName) {
		if proc.skipInitialStartup != "" {
			return
		}
	}
	dn.delayedTs2phc.Store(false)
}

// phc2sysBlocksTs2phcLocked reports whether a still-delayed phc2sys should
// prevent ts2phc release. Caller must hold delayedStartupMu.
func (dn *Daemon) phc2sysBlocksTs2phcLocked(profileName *string) bool {
	for _, proc := range dn.processManager.findProcessesByName(phc2sysProcessName) {
		if proc.skipInitialStartup == "" {
			continue
		}
		if profileName == nil || proc.nodeProfile.Name == nil {
			return true
		}
		if *proc.nodeProfile.Name == *profileName {
			return true
		}
		if _, linkedByHA := proc.haProfile[*profileName]; linkedByHA {
			return true
		}
	}
	return false
}

func (p *ptpProcess) ProcessTs2PhcEvents(ptpOffset float64, source string, iface string, state event.PTPState, extraValue map[event.ValueType]interface{}) {
	var ptpState event.PTPState
	ptpState = state
	ptpOffsetInt64 := int64(ptpOffset)
	// if state is HOLDOVER do not update the state
	// transition to FREERUN if offset is outside configured thresholds
	if shouldFreeRun(state, ptpOffset, p.ptpClockThreshold) {
		ptpState = event.PTP_FREERUN
	}

	if source == ts2phcProcessName { // for ts2phc send it to event to create metrics and events
		if p.dn != nil {
			p.dn.HandleDelayedPhc2sysStartup(source, ptpOffset, p.nodeProfile.Name)
		}
		values := make(map[event.ValueType]interface{})

		values[event.OFFSET] = ptpOffsetInt64
		for k, v := range extraValue {
			values[k] = v
		}
		select {
		case p.eventCh <- event.Event{
			Source:    event.TS2PHC,
			CfgName:   p.configName,
			IFace:     iface,
			ClockType: p.clockType,
			Time:      time.Now().UnixMilli(),
			WriteToLog: func() bool { // only write to log if there is something extra
				if len(extraValue) > 0 {
					return true
				}
				return false
			}(),
			Reset: false,
			Data: &event.PTPData{
				State:  ptpState,
				Values: values,
			},
		}:
		default:
		}

	} else {
		if iface != "" && iface != clockRealTime {
			iface = alias.GetAlias(iface)
		}
		if p.c != nil {
			return // no metrics when socket is used
		}
		switch ptpState {
		case event.PTP_LOCKED:
			updateClockStateMetrics(p.name, iface, LOCKED)
		case event.PTP_FREERUN:
			updateClockStateMetrics(p.name, iface, FREERUN)
		case event.PTP_HOLDOVER:
			updateClockStateMetrics(p.name, iface, HOLDOVER)
		}
	}
}

func (dn *Daemon) ApplyHaProfiles(nodeProfile *ptpv1.PtpProfile, cmdLine string) (map[string][]string, string) {
	lsProfiles := listHaProfiles(nodeProfile)
	haProfiles := make(map[string][]string, len(lsProfiles))
	updateHaProfileToSocketPath := make([]string, 0, len(lsProfiles))
	for _, profileName := range lsProfiles {
		for _, dmProcess := range dn.processManager.process {
			if dmProcess.nodeProfile.Name != nil && *dmProcess.nodeProfile.Name == profileName {
				updateHaProfileToSocketPath = append(updateHaProfileToSocketPath, "-z "+dmProcess.processSocketPath)
				var ifaces []string
				for _, iface := range dmProcess.ifaces {
					ifaces = append(ifaces, iface.Name)
				}
				haProfiles[profileName] = ifaces
				break // Exit inner loop if profile found
			}
		}
	}
	if len(updateHaProfileToSocketPath) > 0 {
		cmdLine = fmt.Sprintf("%s %s", cmdLine, strings.Join(updateHaProfileToSocketPath, " "))
	}
	glog.Infof(cmdLine)
	return haProfiles, cmdLine
}

func listHaProfiles(nodeProfile *ptpv1.PtpProfile) (haProfiles []string) {
	if profiles, ok := nodeProfile.PtpSettings[PTP_HA_IDENTIFIER]; ok {
		haProfiles = strings.Split(profiles, ",")
		for index, profile := range haProfiles {
			haProfiles[index] = strings.TrimSpace(profile)
		}
	}
	return
}

func (p *ptpProcess) announceHAFailOver(c net.Conn, output string) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("Recovered in f %#v", r)
		}
	}()
	var activeIFace string
	var match []string
	// selecting ens2f2 as out-of-domain source clock - 0
	// selecting ens2f0 as domain source clock - 1
	domainState, activeState := failOverIndicator(output, len(p.haProfile))

	if domainState == 1 {
		match = haInDomainRegEx.FindStringSubmatch(output)
	} else if domainState == 0 && activeState == 1 {
		match = haOutDomainRegEx.FindStringSubmatch(output)
	} else {
		return
	}

	if match != nil {
		activeIFace = match[1]
	} else {
		glog.Errorf("couldn't retrieve interface name from fail over logs %s\n", output)
		return
	}
	// find profile name and construct the log-out and metrics
	var currentProfile string
	var inActiveProfiles []string
	for profile, ifaces := range p.haProfile {
		for _, iface := range ifaces {
			if iface == activeIFace {
				currentProfile = profile
				break
			}
		}
		// mark all other profiles as inactive
		if currentProfile != profile && activeState == 1 {
			inActiveProfiles = append(inActiveProfiles, profile)
		}
	}
	// log both active and inactive profiles
	logString := []string{fmt.Sprintf("%s[%d]:[%s] ptp_ha_profile %s state %d\n", p.name, time.Now().Unix(), p.configName, currentProfile, activeState)}
	for _, inActive := range inActiveProfiles {
		logString = append(logString, fmt.Sprintf("%s[%d]:[%s] ptp_ha_profile %s state %d\n", p.name, time.Now().Unix(), p.configName, inActive, 0))
	}
	if c == nil {
		for _, logProfile := range logString {
			fmt.Printf("%s", logProfile)
		}
		UpdatePTPHAMetrics(currentProfile, inActiveProfiles, activeState)
	} else {
		for _, logProfile := range logString {
			_, err := c.Write([]byte(logProfile))
			if err != nil {
				glog.Errorf("failed to write class change event %s", err.Error())
			}
		}
	}
}

// 1= In domain 0 out of domain
// All the profiles are in domain for their own domain.
// If there are multiple domains/profiles, then both are active in their own domain, and one of them is also active out of domain
// returns domain state and activeState 3 and 1 = Active,2 is inActive
func failOverIndicator(output string, count int) (int64, int64) {
	if strings.Contains(output, HAInDomainIndicator) { // when single profile then it's always 1
		if count == 1 {
			return 1, 1 // 1= in ; 1= active profile =3
		} else {
			return 1, 0 // 1= in ,1= inactive ==2
		}
	} else if strings.Contains(output, HAOutOfDomainIndicator) {
		return 0, 1 //0=out; 1=active == 1
	}
	return 0, 0
}

func removeMessageSuffix(input string) (output string) {
	// container log output  "ptp4l[2464681.628]: [phc2sys.1.config:7] master offset -4 s2 freq -26835 path delay 525"
	// make sure non-supported version can handle suffix tags
	// clear {} from unparsed template
	//"ptp4l[2464681.628]: [phc2sys.1.config:{level}] master offset -4 s2 freq -26835 path delay 525"
	replacer := strings.NewReplacer("{", "", "}", "")
	output = replacer.Replace(input)
	// Replace matching parts in the input string
	output = messageTagSuffixRegEx.ReplaceAllString(output, "$1")
	return output
}

// linuxptp 4.2 uses ptp device id ; this function will replace the ptp device id by the interface name
func (p *ptpProcess) replaceClockID(input string) (output string) {
	if p.name != ts2phcProcessName {
		return input
	}
	// replace only for value with offset
	if indx := strings.Index(input, offset); indx < 0 {
		return input
	}
	// Replace all occurrences of the pattern with the replacement string
	// ts2phc[1896327.319]: [ts2phc.0.config] dev/ptp4  offset    -1 s2 freq      -2
	// Find the first match
	match := clockIDRegEx.FindStringSubmatch(input)
	if match == nil {
		return input
	}
	// Extract the captured interface string (group 1)
	iface := p.ifaces.GetPhcID2IFace(match[0])
	// Fallback rationale:
	// In some cases the ts2phc log may reference a PHC device that isn't yet
	// present in this process' PHC->iface map (e.g., early logs before map build
	// or when ts2phc tracks an iface not listed in ptp4lConf). To avoid
	// mislabeling when multiple ts2phc-capable ifaces exist, we resolve the PHC
	// by scanning all PTP-capable NICs and matching their PHC IDs.
	if iface == match[0] || iface == "" {
		glog.Infof("Fallback to discover PTP devices to resolve PHC ID for %s", match[0])
		if nics, err := ptpnetwork.DiscoverPTPDevices(); err == nil {
			for _, dev := range nics {
				if ptpnetwork.GetPhcId(dev) == match[0] {
					iface = dev
					// Persist mapping so future lookups don't need fallback
					updated := false
					for idx := range p.ifaces {
						if p.ifaces[idx].Name == dev {
							p.ifaces[idx].PhcId = match[0]
							updated = true
							break
						}
					}
					if !updated {
						p.ifaces.Add(config.Iface{Name: dev, PhcId: match[0]})
					}
					break
				}
			}
		}
	}
	if iface == "" || strings.HasPrefix(iface, "/dev/ptp") {
		return input
	}

	output = clockIDRegEx.ReplaceAllString(input, iface)
	return output
}

// updateGMStatusOnProcessDown send events when  ts2phc process is down by
// send event to EventHandler
func (p *ptpProcess) updateGMStatusOnProcessDown(process string) {
	// need to update GM status for  following process kill for  ts2phc
	if process == ts2phcProcessName {
		// ts2phc process dead should update GM-STATUS
		// Reset the entire event subsystem
		// (this nullifies the remaining pieces in the event data if ts2phc was killed during ptp profile change)
		select {
		case p.eventCh <- event.Event{
			Source:  event.TS2PHC,
			CfgName: p.configName,
			Reset:   true,
		}:
		default:
		}
	}
}

func (p *ptpProcess) ProcessSynceEvents(logEntry synce.LogEntry) {
	//                                          STATE  VALUE  DEVICE   SOURCE EXTSOURCE
	//------------------------------------------------------------------------------------
	// synce4l[627685.138]: [synce4l.0.config] LOCKED   0     synce1            GNSS
	// synce4l[627685.138]: [synce4l.0.config] LOCKED   0     synce1  ens7f0
	// synce4l[627602.593]: [synce4l.0.config] EXT_QL  255    synce1  ens7f0
	// synce4l[627602.593]: [synce4l.0.config] QL  255    synce1  ens7f0
	// synce4l[627602.593]: [synce4l.0.config] CLOCK_QUALITY  PRS    synce1  ens7f0
	// synce4l[627602.540]: [synce4l.0.config] LOCKED   0     synce1

	extraValue := map[event.ValueType]interface{}{}
	state := event.PTP_UNKNOWN

	clockQuality := ""
	iface := ""

	// synce4l[627602.540]: [synce4l.0.config] LOCKED   0     synce1
	if logEntry.State != nil && logEntry.Source != nil {
		if sDeviceConfig := p.SyncEDeviceByInterface(*logEntry.Source); sDeviceConfig != nil {
			extraValue[event.DEVICE] = sDeviceConfig.Name
			extraValue[event.NETWORK_OPTION] = sDeviceConfig.NetworkOption
			iface = *logEntry.Source
			tState := synce.StringToEECState(strings.ReplaceAll(*logEntry.State, "EEC_LOCKED_HO_ACQ", "EEC_LOCKED"))
			glog.Infof("STATE %s", tState)
			state = tState.ToPTPState()
			sDeviceConfig.LastClockState = state
			extraValue[event.EEC_STATE] = *logEntry.State
		}
	} else if logEntry.State == nil && logEntry.Source != nil && (logEntry.QL != synce.QL_DEFAULT_SSM || logEntry.ExtQl != synce.QL_DEFAULT_SSM) {
		if sDeviceConfig := p.SyncEDeviceByInterface(*logEntry.Source); sDeviceConfig != nil {
			iface = *logEntry.Source
			// now decide on clock quality
			if sDeviceConfig.ExtendedTlv == synce.ExtendedTLV_DISABLED && logEntry.QL != synce.QL_DEFAULT_SSM {
				extraValue[event.DEVICE] = sDeviceConfig.Name
				extraValue[event.NETWORK_OPTION] = sDeviceConfig.NetworkOption
				extraValue[event.QL] = logEntry.QL
				sDeviceConfig.LastQLState[*logEntry.Source] = &synce.QualityLevelInfo{
					Priority:    0,
					SSM:         logEntry.QL,
					ExtendedSSM: synce.QL_DEFAULT_ENHSSM,
				}
				clockQuality, _ = sDeviceConfig.ClockQuality(synce.QualityLevelInfo{
					Priority:    0,
					SSM:         logEntry.QL,
					ExtendedSSM: 0,
				})
				state = sDeviceConfig.LastClockState
				if p.c == nil { // only update metrics if no socket is used
					UpdateSynceQLMetrics(syncEProcessName, p.configName, iface, sDeviceConfig.NetworkOption, sDeviceConfig.Name, "SSM", logEntry.QL)
					UpdateSynceQLMetrics(syncEProcessName, p.configName, iface, sDeviceConfig.NetworkOption, sDeviceConfig.Name, "Extended SSM", synce.QL_DEFAULT_ENHSSM)
					UpdateSynceClockQlMetrics(syncEProcessName, p.configName, iface, sDeviceConfig.NetworkOption, sDeviceConfig.Name, int(logEntry.QL)+int(synce.QL_DEFAULT_ENHSSM))
				}
			} else if sDeviceConfig.ExtendedTlv == synce.ExtendedTLV_ENABLED {
				var lastQLState *synce.QualityLevelInfo
				var ok bool
				iface = *logEntry.Source
				if lastQLState, ok = sDeviceConfig.LastQLState[*logEntry.Source]; !ok || lastQLState == nil {
					lastQLState = &synce.QualityLevelInfo{
						Priority:    0,
						SSM:         logEntry.QL,
						ExtendedSSM: logEntry.ExtQl,
					}
					sDeviceConfig.LastQLState[*logEntry.Source] = lastQLState
				}
				if lastQLState.SSM != synce.QL_DEFAULT_SSM && logEntry.ExtQl != synce.QL_DEFAULT_SSM { // then have both ql
					extraValue[event.NETWORK_OPTION] = sDeviceConfig.NetworkOption
					extraValue[event.DEVICE] = sDeviceConfig.Name
					extraValue[event.EXT_QL] = logEntry.ExtQl
					extraValue[event.QL] = lastQLState.SSM
					sDeviceConfig.LastQLState[*logEntry.Source].ExtendedSSM = logEntry.ExtQl
					clockQuality, _ = sDeviceConfig.ClockQuality(synce.QualityLevelInfo{
						SSM:         lastQLState.SSM,
						ExtendedSSM: lastQLState.ExtendedSSM,
						Priority:    0,
					})
					if p.c == nil {
						UpdateSynceQLMetrics(syncEProcessName, p.configName, iface, sDeviceConfig.NetworkOption, sDeviceConfig.Name, "SSM", lastQLState.SSM)
						UpdateSynceQLMetrics(syncEProcessName, p.configName, iface, sDeviceConfig.NetworkOption, sDeviceConfig.Name, "Extended SSM", logEntry.ExtQl)
						UpdateSynceClockQlMetrics(syncEProcessName, p.configName, iface, sDeviceConfig.NetworkOption, sDeviceConfig.Name, int(lastQLState.SSM)+int(logEntry.ExtQl))
					}

					state = sDeviceConfig.LastClockState
				} else if logEntry.QL != synce.QL_DEFAULT_SSM { // else we have only QL
					lastQLState.SSM = logEntry.QL // wait for extTlv
				}
			}
			if clockQuality != "" {
				extraValue[event.CLOCK_QUALITY] = clockQuality
			}
		}
	}
	if len(extraValue) > 0 {
		glog.Info(extraValue)
		select {
		case p.eventCh <- event.Event{
			Source:  event.SYNCE,
			CfgName: p.configName,
			IFace:   iface,
			Time:    time.Now().UnixMilli(),
			WriteToLog: func() bool { // only write to log if there is something extra
				if len(extraValue) > 0 {
					return true
				}
				return false
			}(),
			Reset: false,
			Data: &event.PTPData{
				State:  state,
				Values: extraValue,
			},
		}:
		default:
		}
	}
}

func (p *ptpProcess) SyncEDeviceByInterface(iface string) *synce.Config {
	if p.syncERelations != nil {
		for _, sConfig := range p.syncERelations.Devices {
			for _, name := range sConfig.Ifaces {
				if name == iface {
					return sConfig
				}
			}
		}
	}
	return nil
}

// SyncEDeviceByName ....
func (p *ptpProcess) SyncEDeviceByName(name string) *synce.Config {
	if p.syncERelations != nil {
		for _, sConfig := range p.syncERelations.Devices {
			if sConfig.Name == name {
				return sConfig
			}
		}
	}
	return nil
}

func (dn *Daemon) stopAllProcesses() {
	for _, p := range dn.processManager.process {
		if p != nil {
			glog.Infof("stopping process.... %s", p.name)
			// Stop dependencies in reverse order first
			if p.depProcess != nil {
				for i := len(p.depProcess) - 1; i >= 0; i-- {
					d := p.depProcess[i]
					if d != nil {
						glog.Infof("Stopping %s", d.Name())
						d.CmdStop()
						d = nil
					}
				}
			}

			// Stop parent process
			glog.Infof("Stopping %s", p.name)
			p.cmdStop()
			p.depProcess = nil
			p.hasCollectedMetrics = false

			// Cleanup metrics
			deleteMetrics(p.ifaces, p.haProfile, p.name, p.configName)

			if p.name == syncEProcessName && p.syncERelations != nil {
				deleteSyncEMetrics(p.name, p.configName, p.syncERelations)
			}

			glog.Infof("Stopped %s", p.name)
			p = nil
		}
	}
}

func (p *ptpProcess) getPTPClockID() (string, error) {
	leadingNic, found := p.nodeProfile.PtpSettings["leadingInterface"]
	if !found {
		return "", fmt.Errorf("leadingInterface not found in ptpProfile")
	}
	key := fmt.Sprintf("%s[%s]", dpll.ClockIdStr, leadingNic)
	leadingClockID, found := p.nodeProfile.PtpSettings[key]
	if !found {
		return "", fmt.Errorf("leading interface ClockId not found in ptpProfile")
	}
	id, err := strconv.ParseUint(leadingClockID, 10, 64)
	if err != nil {
		return "", fmt.Errorf("failed to parse clock ID string %s: %s", leadingClockID, err)
	}
	formatKey := fmt.Sprintf("clockIdFormat[%s]", leadingNic)
	format, found := p.nodeProfile.PtpSettings[formatKey]
	if found && format == "EUI-48" {
		// MAC address format
		return fmt.Sprintf("%06x.fffe.%06x",
			id&0x0000ffffff000000>>24, id&0xffffff), nil
	}
	// Default format is EUE-64. For Intel WPC, it is EUI-64 alike, but not strictly compliant.
	// So we will fix it
	return fmt.Sprintf("%06x.fffe.%06x",
		id&0xffffff0000000000>>40, id&0xffffff), nil
}

func (p *ptpProcess) sendPtp4lEvent() {
	clockID, err := p.getPTPClockID()
	if err != nil {
		glog.Error(err)
		clockID = "" // Set to empty string if error occurs
	}
	_ = clockID // Ensure linter sees the variable as used
	select {
	case p.eventCh <- event.Event{
		Source:    event.PTP4l,
		CfgName:   p.configName,
		IFace:     p.tBCAttributes.activeTRPort(),
		ClockType: p.clockType,
		Time:      time.Now().UnixMilli(),
		Reset:     false,
		Data: &event.PTPData{
			State:      p.tBCAttributes.lastReportedState,
			SourceLost: p.tBCAttributes.lastReportedState != event.PTP_LOCKED,
			OutOfSpec:  false,
			Values: map[event.ValueType]any{
				event.ControlledPortsConfig: p.tBCAttributes.ttPortsConfigFile,
				event.ClockIDKey:            clockID,
			},
		},
	}:
	default:
	}
}
