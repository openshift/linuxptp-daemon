package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/alias"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clock"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clockmgr"
	dpllnl "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/dpll-netlink"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/hardwareconfig"
	ptpnetwork "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/network"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/pmc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ublox"
	ptpv2alpha1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	ptpclient "github.com/k8snetworkplumbingwg/ptp-operator/pkg/client/clientset/versioned"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/dpll"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ipc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/leap"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/plugin"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"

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
	ipcSocket                       = "/var/run/ptp/ipc.sock"
	ClockClassChangeIndicator       = "selected best master clock"
	GPSDDefaultGNSSSerialPort       = "/dev/gnss0"
	NMEASourceDisabledIndicator     = "nmea source timed out"
	NMEASourceDisabledIndicator2    = "source ts not valid"
	InvalidMasterTimestampIndicator = "ignoring invalid master time stamp"
	PTP_HA_IDENTIFIER               = "haProfiles"
	MessageTagSuffixSeperator       = ":"
	TBC                             = "T-BC"
	TGM                             = "T-GM"
	PtpSecretMountDir               = "/etc/ptp-secret-mount/"
	ChronydSocketPath               = "/tmp/chrony/chronyd.sock"
	// defaultPtp4lOffsetEventWindowSize is the sliding window size for averaging ptp4l offsets
	// before sending them to the T-BC state machine. The window should cover ~1 second of
	// offset data. Set via PtpSettings["ptp4lOffsetEventWindowSize"]. Tune according to
	// the ptp4l message rate: 16 for 8275.1 (16 msg/s), 128 for 8275.2 (128 msg/s).
	defaultPtp4lOffsetEventWindowSize = 16
	// defaultSysOffsetSamples is the number of consecutive phc2sys offset samples
	// that must breach an OS-clock threshold before the filtered state flips.
	// Configurable via PtpClockThreshold.sysOffsetSamples.
	defaultSysOffsetSamples = 10
)

var (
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
	event.ChronydProcessName, // there can be only one chronyd process in the system
	event.Ts2PhcProcessName,  // there can be only one ts2phc process in the system
	event.Synce4lProcessName, // there can be only one synce Process per profile
	event.Ptp4lProcessName,   // there could be more than one ptp4l in the system
	event.Phc2SysProcessName, // there can be only one phc2sys process in the system
}

var ptpTmpFiles = []string{
	event.Ts2PhcProcessName,
	event.Synce4lProcessName,
	event.Ptp4lProcessName,
	event.Phc2SysProcessName,
	event.ChronydProcessName,
	pmcSocketName,
}

// Daemon is the main structure for linuxptp instance.
// It contains all the necessary data to run linuxptp instance.
type Daemon struct {
	// node name where daemon is running
	nodeName  string
	namespace string

	// kubeClient allows interaction with Kubernetes, including the node we are running on.
	kubeClient *kubernetes.Clientset

	ptpUpdate *LinuxPTPConfUpdate

	processManager *ProcessManager
	readyTracker   *ReadyTracker
	ctx            context.Context
	cancel         context.CancelFunc

	applyMu                 sync.Mutex // profile apply, HardwareConfig updates and shutdown share hardware
	generationMu            sync.Mutex // protects cancellation while another apply holds applyMu
	profileGeneration       *event.ProfileGeneration
	cancelProfileGeneration context.CancelFunc
	hardwareUpdatePending   bool // protected by generationMu; the reconciler serializes full snapshots
	nextGenerationID        uint64
	retiring                <-chan struct{}
	hwUpdateFailed          bool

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

	interfaceResolver *ptpnetwork.InterfaceResolver
	syncStatusMu      sync.Mutex
}

// UpdateHardwareConfig implements controller.HardwareConfigUpdateHandler.
// It is invoked by the controller reconciler via HardwareConfigHandler
// (wired in cmd/main.go) to push the effective hardware configuration
// into the running daemon. The daemon forwards the update to its
// HardwareConfigManager which resolves and caches DPLL/sysfs commands.
func (dn *Daemon) UpdateHardwareConfig(hwConfigs []ptpv2alpha1.HardwareConfig) error {
	dn.generationMu.Lock()
	dn.hardwareUpdatePending = true
	dn.generationMu.Unlock()
	dn.cancelCurrentGeneration()
	// HardwareConfig changes must wait for the same old writers as a PTP apply.
	dn.applyMu.Lock()
	defer dn.applyMu.Unlock()
	dn.generationMu.Lock()
	dn.hardwareUpdatePending = false
	dn.generationMu.Unlock()
	if err := dn.ctx.Err(); err != nil {
		return err
	}
	dn.hwUpdateFailed = true
	if err := dn.retireProfile(); err != nil {
		return err
	}
	if len(hwConfigs) != 0 {
		// Clock-chain resolution cannot depend on a PTP apply that this update blocks.
		profiles := dn.ptpUpdate.profilesSnapshot()
		if err := dn.interfaceResolver.Refresh(); err != nil {
			glog.Warningf("Failed to refresh interface resolver for PTP profiles, name resolution may use stale data: %v", err)
		}
		for i := range profiles {
			dn.interfaceResolver.ResolveProfileInterfaces(&profiles[i])
		}
		dn.hardwareConfigManager.SetPtpConfig(&ptpv1.PtpConfig{Spec: ptpv1.PtpConfigSpec{Profile: profiles}})
	}
	if err := dn.hardwareConfigManager.UpdateHardwareConfig(hwConfigs); err != nil {
		return err
	}
	dn.hwUpdateFailed = false
	return nil
}

// cancelCurrentGeneration closes event admission even if an apply is still running.
func (dn *Daemon) cancelCurrentGeneration() {
	dn.generationMu.Lock()
	defer dn.generationMu.Unlock()
	if dn.cancelProfileGeneration != nil {
		dn.cancelProfileGeneration()
	}
}

// SetGNSSStatusChangedHandler installs a callback for GNSS match status updates.
func (dn *Daemon) SetGNSSStatusChangedHandler(handler func()) {
	dn.hardwareConfigManager.SetGNSSStatusChangedHandler(handler)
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
				glog.Warningf("getInterfacesFromHardwareConfig: could not get PHC ID for iface %s", networkInterface)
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
	RegisterMetrics(nodeName)
	InitializeOffsetMaps()
	pluginManager, unknownPlugins := registerPlugins(plugins)
	// shortcut: startup can overflow this buffer; drain concurrently if 1,000 slots are insufficient.
	eventChannel := make(chan event.Event, 1000)
	handlerEvents := make(chan event.Event, 100)
	ctx, cancel := context.WithCancel(context.Background())
	cache := ipc.NewCache(100)
	clockManager := clockmgr.Init(nodeName, handlerEvents, Offset, ClockState, ClockClassMetrics, cache)
	pm := &ProcessManager{
		process:   nil,
		eventsIn:  eventChannel,
		eventsOut: handlerEvents,
		clockMgr:  clockManager,
		statsIn:   clockManager.StatsUpdatesCh(),
	}
	pm.clockMgr.SetHAMetric(PTPHAMetrics)
	tracker.processManager = pm
	go ipc.NewLink(ipcSocket, cache).Run(context.TODO())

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
		ctx:                  ctx,
		cancel:               cancel,
		stopCh:               stopCh,
		saFileWatcher:        saFileWatch,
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
func (dn *Daemon) Run(ctx context.Context) {
	glog.Info("Daemon Run() started, waiting for configuration updates...")
	go dn.processManager.clockMgr.ProcessEvents(ctx)
	go func() {
		select {
		case <-dn.stopCh:
			dn.cancel()
		case <-dn.ctx.Done():
		}
	}()

	// Watch for clock-state transitions and write NodePtpDevice.status.sync.
	// Status is otherwise updated after applyNodePTPProfiles. The goroutine
	// exits when dn.stopCh is closed.
	go func() {
		syncStatusCh := dn.processManager.clockMgr.SyncStatusUpdateCh()
		for {
			select {
			case _, ok := <-syncStatusCh:
				if !ok {
					return
				}
				dn.runSyncStatusUpdate()
			case <-dn.stopCh:
				return
			}
		}
	}()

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
			dn.cancel()
			// Shutdown and the HardwareConfig controller share hardware ownership.
			dn.applyMu.Lock()
			if err := dn.retireProfile(); err != nil {
				glog.Error(err)
				<-dn.retiring // Unlike a reload, shutdown must join the cleanup before returning.
				dn.retiring = nil
			}
			dn.applyMu.Unlock()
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

// ProfileTopology describes the profiles which make up a PTPConfig
type ProfileTopology struct {
	profiles                []ptpv1.PtpProfile
	phc2sysProfiles         []string
	ntpFailOverProfileNames []string
	profileRunID            map[string]int
	// haProfile is the name of the HA profile
	haProfile string
	// haMembers is a list of clocks that make up the HA profile
	haMembers           []string
	controllingProfiles map[string]string
}

// isHAProfile reports whether profileName is an HA profile that contains member clocks.
func (t *ProfileTopology) isHAProfile(profileName string) bool {
	return t.haProfile == profileName
}

// isHAMember reports whether profileName is referenced as a member by any HA profile.
func (t *ProfileTopology) isHAMember(profileName string) bool {
	return slices.Contains(t.haMembers, profileName)
}

// haMemberNames returns the member profile names across all HA profiles.
func (t *ProfileTopology) haMemberNames() []string {
	return t.haMembers
}

// findProfile returns the applied node profile with the given name, or nil.
func (t *ProfileTopology) findProfile(name string) *ptpv1.PtpProfile {
	for i := range t.profiles {
		if getProfileName(&t.profiles[i]) == name {
			return &t.profiles[i]
		}
	}
	return nil
}

func (t *ProfileTopology) controlledBy(nodeProfile *ptpv1.PtpProfile) string {
	if controlled, ok := t.controllingProfiles[getProfileName(nodeProfile)]; ok {
		return controlled
	}
	return ""
}

func (t *ProfileTopology) controlling(nodeProfile *ptpv1.PtpProfile) string {
	expectedControlled := getProfileName(nodeProfile)
	for controller, controlled := range t.controllingProfiles {
		if controlled == expectedControlled {
			return controller
		}
	}
	return ""
}

// listHAMemberProfiles lists all profiles that are a member of the given profile.
// Returns an empty slice if this is not an HA profile
func listHAMemberProfiles(nodeProfile *ptpv1.PtpProfile) []string {
	var haProfiles []string
	if profiles, ok := nodeProfile.PtpSettings[PTP_HA_IDENTIFIER]; ok {
		haProfiles = strings.Split(profiles, ",")
		for index, profile := range haProfiles {
			haProfiles[index] = strings.TrimSpace(profile)
		}
	}
	return haProfiles
}

// NewProfileTopology retains the supplied profiles so lookups see in-place interface resolution.
func NewProfileTopology(nodeProfiles []ptpv1.PtpProfile) (ProfileTopology, error) {
	result := ProfileTopology{
		profiles:            nodeProfiles,
		profileRunID:        map[string]int{},
		controllingProfiles: map[string]string{},
	}

	for runID, profile := range nodeProfiles {
		profileName := getProfileName(&profile)
		result.profileRunID[profileName] = runID

		if controller := profile.PtpSettings["controllingProfile"]; controller != "" {
			if controlled, ok := result.controllingProfiles[controller]; ok {
				return ProfileTopology{}, fmt.Errorf("multiple profiles being controlled by the same controller: %s and %s are both controlled by %s", controlled, profileName, controller)
			}
			result.controllingProfiles[controller] = profileName
		}

		if processShouldRun(&profile, event.Phc2SysProcessName) {
			result.phc2sysProfiles = append(result.phc2sysProfiles, profileName)

			if referencedProfiles := listHAMemberProfiles(&profile); len(referencedProfiles) > 0 {
				if result.haProfile != "" {
					return ProfileTopology{}, fmt.Errorf("multiple HA profiles found: %s and %s. Limit 1", result.haProfile, profileName)
				}
				result.haProfile = profileName
				result.haMembers = referencedProfiles
			}

			if profile.Plugins != nil && profile.Plugins["ntpfailover"] != nil {
				result.ntpFailOverProfileNames = append(result.ntpFailOverProfileNames, profileName)
			}
		}
	}

	// Drop HA member references whose profile is no longer applied instead of
	// failing the whole apply. A member's PtpConfig can be emptied at runtime
	// while the HA CR still lists it under haProfiles; aborting here would tear
	// down every process and leave no profile active (OCPBUGS-149646). This
	// mirrors assembleHAClock, which already skips absent members and composes
	// the HA clock from the survivors.
	seen := slices.Collect(maps.Keys(result.profileRunID))
	if len(result.haMembers) > 0 {
		survivors := make([]string, 0, len(result.haMembers))
		var dropped []string
		for _, haMember := range result.haMembers {
			if slices.Contains(seen, haMember) {
				survivors = append(survivors, haMember)
			} else {
				dropped = append(dropped, haMember)
			}
		}
		if len(dropped) > 0 {
			glog.Warningf("HA profile %s references member profiles not found in any applied PtpConfig; dropping them: %s", result.haProfile, strings.Join(dropped, ", "))
		}
		result.haMembers = survivors
		if len(survivors) == 0 {
			glog.Warningf("HA profile %s has no surviving member profiles; phc2sys for the HA profile will not start", result.haProfile)
		}
	}

	var missingController []string
	for controller := range result.controllingProfiles {
		if !slices.Contains(seen, controller) {
			missingController = append(missingController, controller)
		}
	}
	if len(missingController) > 0 {
		return ProfileTopology{}, fmt.Errorf("referenced controlling profiles %s are missing", strings.Join(missingController, ""))
	}
	for controller := range result.controllingProfiles {
		visited := map[string]bool{}
		for name := controller; name != ""; name = result.controllingProfiles[name] {
			if visited[name] {
				return ProfileTopology{}, fmt.Errorf("cyclic controllingProfile reference at %s", name)
			}
			visited[name] = true
		}
	}
	for controller, controlled := range result.controllingProfiles {
		if _, controlsAnother := result.controllingProfiles[controlled]; controlsAnother {
			return ProfileTopology{}, fmt.Errorf("controller chain is unsupported: %s controls %s, which controls another profile", controller, controlled)
		}
	}

	if len(result.phc2sysProfiles) > 0 {
		glog.Warningf("More than one Profile with phc2sys is active: %s", strings.Join(result.phc2sysProfiles, ", "))
	}
	return result, nil
}

func processShouldRun(profile *ptpv1.PtpProfile, processName string) bool {
	switch processName {
	case event.Ptp4lProcessName:
		// (Ptp4lOpts != nil && Ptp4lOpts != "") && (Ptp4lConf != nil && Ptp4lConf != "")
		return true
	case event.Phc2SysProcessName:
		return (profile.Phc2sysOpts != nil && *profile.Phc2sysOpts != "") || (profile.Phc2sysConf != nil && *profile.Phc2sysConf != "")
	case event.Ts2PhcProcessName:
		return (profile.Ts2PhcOpts != nil && *profile.Ts2PhcOpts != "") && (profile.Ts2PhcConf != nil && *profile.Ts2PhcConf != "")
	case event.Synce4lProcessName:
		return (profile.Synce4lOpts != nil && *profile.Synce4lOpts != "") && (profile.Synce4lConf != nil && *profile.Synce4lConf != "")
	case event.ChronydProcessName:
		return (profile.ChronydOpts != nil && *profile.ChronydOpts != "") && (profile.ChronydConf != nil && *profile.ChronydConf != "")
	}
	glog.Warningf("Requesting if unknown process %q should run", processName)
	return false
}

const profileShutdownGrace = 30 * time.Second

// Caller holds applyMu. A timeout never releases the old generation's resources.
func (dn *Daemon) retireProfile() error {
	pm := dn.processManager
	pm.clockMgr.SetApplying(true)
	if dn.retiring == nil {
		dn.cancelCurrentGeneration() // both event loops reject new work from this point
		done := make(chan struct{})
		dn.retiring = done
		go dn.cleanUpRetiredProfile(done)
	}
	timer := time.NewTimer(profileShutdownGrace)
	defer timer.Stop()
	select {
	case <-dn.retiring:
		dn.retiring = nil
		return nil
	case <-timer.C:
		return fmt.Errorf("timed out retiring PTP profile; old work still owns its resources")
	}
}

func (dn *Daemon) cleanUpRetiredProfile(done chan<- struct{}) {
	defer close(done)
	pm := dn.processManager
	dn.readyTracker.setConfig(false)
	pm.retireProfileGeneration()
	if lm := leap.GetManager(); lm != nil {
		lm.RetireProfileGeneration()
	}
	pm.clockMgr.RemoveAllClocks()
	pm.stopAllProcesses()
	pm.drainEvents()
	// Join a sync-status writer admitted before applying was set.
	dn.syncStatusMu.Lock()
	pm.process = nil
	dn.syncStatusMu.Unlock()
}

func compareProfilesForApply(a, b ptpv1.PtpProfile) int {
	// Apply profiles that run phc2sys last; within each group, sort by name.
	aRunsPhc2sys := processShouldRun(&a, event.Phc2SysProcessName)
	bRunsPhc2sys := processShouldRun(&b, event.Phc2SysProcessName)
	if aRunsPhc2sys != bRunsPhc2sys {
		if aRunsPhc2sys {
			return 1
		}
		return -1
	}
	return cmp.Compare(*a.Name, *b.Name)
}

func (dn *Daemon) applyNodePTPProfiles() (applyErr error) {
	// Profile updates and HardwareConfig changes share the same retirement.
	dn.applyMu.Lock()
	defer dn.applyMu.Unlock()
	dn.nextGenerationID++
	if dn.hwUpdateFailed {
		return fmt.Errorf("PTP apply blocked until HardwareConfig update succeeds")
	}
	if err := dn.retireProfile(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(dn.ctx)
	dn.generationMu.Lock()
	dn.profileGeneration = &event.ProfileGeneration{GenerationID: dn.nextGenerationID, Context: ctx}
	dn.cancelProfileGeneration = cancel
	if dn.hardwareUpdatePending {
		cancel()
	}
	dn.generationMu.Unlock()
	pm := dn.processManager
	pm.clockMgr.SetProfileGeneration(dn.profileGeneration)
	defer func() {
		if applyErr != nil {
			if err := dn.retireProfile(); err != nil {
				applyErr = errors.Join(applyErr, err)
				return
			}
		}
		pm.clockMgr.SetApplying(false)
		dn.runSyncStatusUpdate()
	}()
	if err := ctx.Err(); err != nil {
		return err
	}

	profiles := dn.ptpUpdate.profilesSnapshot()
	glog.Infof("Applying %d node profiles (generation %d)", len(profiles), dn.profileGeneration.ID())

	// Purge the alias store so stale interface→PHC mappings from a previous
	// config application do not persist. All interfaces will be re-registered
	// by RenderPtp4lConf (and getInterfacesFromHardwareConfig) below before
	// any event processing restarts.
	alias.ClearAliases()

	// Drop stale openshift_ptp_threshold series; each profile re-sets its own
	// in applyNodePtpProfile below, so removed profiles do not linger.
	Threshold.Reset()

	// Reset the offset-resolution maps. They are keyed by ptp4l config name,
	// which restarts at ptp4l.0.config on every apply, so without this a new
	// profile inherits the superseded profile's slaveIface/masterOffsetIface.
	// ptp4l emits "master offset" lines during UNCALIBRATED (before the SLAVE
	// transition), and those would resolve to the old follower interface,
	// poisoning the new BC/OC clock's leading interface so clock_state is emitted
	// for the wrong iface and never for the new follower.
	InitializeOffsetMaps()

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
	slices.SortFunc(profiles, compareProfilesForApply)

	relations := reconcileRelatedProfiles(profiles)

	// Update PtpConfig in hardware config manager for clock chain resolution
	// This is done after sorting and reconciliation to ensure we use the same
	// processed profiles that will actually be applied. The NodeProfiles are already
	// filtered to be relevant for this node by calculateNodeProfiles in the controller.
	if len(profiles) > 0 {
		ptpConfig := &ptpv1.PtpConfig{
			Spec: ptpv1.PtpConfigSpec{
				Profile: profiles,
			},
		}
		dn.hardwareConfigManager.SetPtpConfig(ptpConfig)
		glog.Infof("Updated PtpConfig in hardware config manager with %d profiles (after sorting and reconciliation)", len(profiles))
	} else {
		dn.hardwareConfigManager.SetPtpConfig(nil)
	}
	// Refresh interface resolver so RHEL 10 npN name mapping uses current system state
	if err := dn.interfaceResolver.Refresh(); err != nil {
		glog.Warningf("Failed to refresh interface resolver, name resolution may use stale data: %v", err)
	}

	topology, err := NewProfileTopology(profiles)
	if err != nil {
		return fmt.Errorf("failed to create profile topology: %w", err)
	}

	// TODO: resolve clock IDs, clockType, leadingInterface and upstreamPort from hardware config
	// (needed to keep code compatibility elsewhere and allow it to work both with hardware config and plugins)

	// Mutate all profiles with to have a resolved interface
	for i := range profiles {
		profile := &profiles[i]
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

		dn.interfaceResolver.ResolveProfileInterfaces(profile)
	}

	// Apply standalone (non-HA) profiles
	for i := range profiles {
		if err = ctx.Err(); err != nil {
			return err
		}
		profile := &profiles[i]
		profileName := getProfileName(profile)
		if topology.isHAProfile(profileName) || topology.isHAMember(profileName) {
			continue
		}
		runID := topology.profileRunID[profileName]
		glog.Infof("Calling applyNodePtpProfile for profile %s with runID %d", profileName, runID)
		if err = dn.applyNodePtpProfile(runID, profile, &topology); err != nil {
			return fmt.Errorf("failed to apply profile %s: %w", profileName, err)
		}
		glog.Infof("Successfully applied profile: %s", profileName)
	}

	// Assemble the HA profile into a composite clock from its member profiles.
	if err = ctx.Err(); err != nil {
		return err
	}
	if topology.haProfile != "" && len(topology.haMembers) > 0 {
		if err = dn.assembleHAClock(topology.haProfile, topology.haMembers, &topology); err != nil {
			return fmt.Errorf("failed to assemble HA clock for profile %s: %w", topology.haProfile, err)
		}
	}
	dn.populateHAInterfaces(&topology)

	glog.Infof("All profiles applied, starting %d processes", len(dn.processManager.process))
	dn.pluginManager.SetEventChannel(pm.eventsIn, dn.profileGeneration)
	if lm := leap.GetManager(); lm != nil {
		lm.SetProfileGeneration(dn.profileGeneration)
	}
	pm.installProfileGeneration(dn.profileGeneration) // the complete graph must precede the first producer
	if startErr := pm.StartProcesses(ctx); startErr != nil {
		return startErr
	}
	dn.hwconfigsMu.Lock()
	dn.pluginManager.PopulateHwConfig(dn.hwconfigs)
	dn.hwconfigsMu.Unlock()
	if err = ctx.Err(); err != nil {
		return err
	}
	*dn.refreshNodePtpDevice = true
	dn.readyTracker.setConfig(true)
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

// prepareProfile runs the per-profile setup shared by every profile: plugin and
// hardware initialization, and publishing the configured clock thresholds as the
// read-back openshift_ptp_threshold gauge. It returns the resolved thresholds for
// use by the profile's clock.
func (dn *Daemon) prepareProfile(nodeProfile *ptpv1.PtpProfile) event.PtpClockThreshold {
	testDir, test := nodeProfile.PtpSettings["unitTest"]
	if test {
		configPrefix = testDir
	}
	var pluginErrors []error
	pluginErrors = dn.checkPlugins(nodeProfile, pluginErrors)
	pluginErrors = dn.initHardware(nodeProfile, pluginErrors)
	dn.reportPluginStatus(*nodeProfile.Name, pluginErrors)

	th := resolvePTPThreshold(nodeProfile)
	updatePTPThresholdMetrics(nodeProfile, th)
	return th
}

func (dn *Daemon) applyNodePtpProfile(runID int, nodeProfile *ptpv1.PtpProfile, topology *ProfileTopology) error {
	th := dn.prepareProfile(nodeProfile)

	clockType, leadingNic, upstreamPorts, err := dn.inspectProfile(nodeProfile)
	if err != nil {
		printNodeProfile(nodeProfile)
		return err
	}

	clockCfgName := clockCfgName(runID)
	var c clock.Clock
	switch clockType {
	case event.GM:
		if c, err = clock.NewGM(clockCfgName, leap.GetUtcOffset, pmc.ActiveClient()); err != nil {
			return err
		}
	case event.TBC:
		if topology.controlling(nodeProfile) != "" {
			break
		}

		var tbc *clock.TBC
		controlledPortsConfig := ""
		if controlledProfileName := topology.controlledBy(nodeProfile); controlledProfileName != "" {
			controlledPortsConfig = getPtp4lConfig(topology.profileRunID[controlledProfileName])
		}

		if tbc, err = clock.NewTBC(clockCfgName, leap.GetUtcOffset, pmc.ActiveClient(), controlledPortsConfig); err != nil {
			return err
		}
		c = tbc
		if leadingNic != "" {
			tbc.SetConfiguredLeadingInterface(leadingNic)
		}
	case event.BC:
		if c, err = clock.NewBC(clockCfgName, false, th); err != nil {
			return err
		}
	case event.OC:
		if c, err = clock.NewBC(clockCfgName, true, th); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported clock type %q for config %s", clockType, clockCfgName)
	}

	if c != nil { // T-BC's follower profile skips clock creation.
		if err = dn.processManager.clockMgr.AddClock(c); err != nil {
			return fmt.Errorf("failed to register clock for profile %s: %v", *nodeProfile.Name, err)
		}
	}

	if err = dn.createProcesses(runID, nodeProfile, topology, clockType, leadingNic, upstreamPorts); err != nil {
		return err
	}
	glog.Infof("Completed applyNodePtpProfile for profile %s, total processes in manager: %d", *nodeProfile.Name, len(dn.processManager.process))
	return nil
}

func clockCfgName(runID int) string {
	return fmt.Sprintf("ptp4l.%d.config", runID)
}

// createProcesses builds and registers the ptp processes (ptp4l, phc2sys, ts2phc,
// ...) for a profile given its resolved clock type. It is shared by standalone
// profiles and the member/HA profiles assembled by assembleHAClock.
func (dn *Daemon) createProcesses(runID int, nodeProfile *ptpv1.PtpProfile, topology *ProfileTopology, clockType event.ClockType, leadingNic string, upstreamPorts []string) error {
	// Validate before constructing any process or applying dependent hardware
	// setup; a partially supplied source policy must fail closed.
	if _, err := resolveSourceQualificationPolicy(nodeProfile); err != nil {
		return err
	}
	env := ptpProcessEnv{
		runID:         runID,
		nodeProfile:   nodeProfile,
		clockType:     clockType,
		dn:            dn,
		leadingNic:    leadingNic,
		upstreamPorts: upstreamPorts,
		topology:      topology,
		hasFailover:   len(topology.ntpFailOverProfileNames) > 0,
	}

	for _, pProcess := range ptpProcesses {
		configOpts := optsFor(pProcess, nodeProfile)
		if configOpts == nil || *configOpts == "" {
			glog.Infof("configOpts empty for profile %s, skipping process: %s", *nodeProfile.Name, pProcess)
			continue
		}
		glog.Infof("Processing %s for profile %s with opts: %s", pProcess, *nodeProfile.Name, *configOpts)

		var dprocesses []process.Process
		switch pProcess {
		case event.Ptp4lProcessName:
			ptpProc, err := NewPtp4lProcess(env)
			if err != nil {
				return fmt.Errorf("failed to create ptp4l: %w", err)
			}
			// Skip PMC creation for controlled profiles
			if controllingProfile, isControlled := (*nodeProfile).PtpSettings["controllingProfile"]; isControlled && controllingProfile != "" {
				// See DownstreamIWF
				glog.Infof("Skipping PMC monitoring for controlled profile %s", *nodeProfile.Name)
			} else if clockType == event.GM {
				glog.Infof("Skipping PMC monitoring for GM")
			} else {
				// TODO addScheduling
				pmcProcess := NewPMCProcess(runID, dn.processManager.eventsIn, clockType, nodeProfile, time.Duration(dn.pmcPollInterval)*time.Second)
				pmcProcess.profileGeneration = dn.profileGeneration
				dprocesses = append(dprocesses, pmcProcess)
			}
			dprocesses = append(dprocesses, ptpProc)
		case event.Phc2SysProcessName:
			osFilter := osClockFilterConfig(nodeProfile)
			dn.processManager.clockMgr.ConfigureOSClockFilter(osFilter)
			if clockType == event.TBC && nodeProfile.PtpSettings["controllingProfile"] == "" {
				updateOSClockThresholdMetrics(Threshold, NodeName, *nodeProfile.Name, osFilter)
			}
			proc, err := NewPhc2sysProcess(env)
			if err != nil {
				return err
			}
			dprocesses = append(dprocesses, proc)
		case event.Ts2PhcProcessName:
			if manager := leap.GetManager(); manager != nil {
				manager.SetPtp4lConfigPath(clockCfgName(runID))
			}
			ts2phcProc, err := NewTs2phcProcess(env)
			if err != nil {
				return err
			}

			if clockType == event.GM {
				// If a HardwareConfig defines a GNSS source, locate the serial port and any GNSS initialization commands.
				gnssProcesses, gnssErr := dn.setupGPSDAndGPSPipe(nodeProfile, ts2phcProc)
				if gnssErr != nil {
					return gnssErr
				}
				dprocesses = append(dprocesses, gnssProcesses...)
			}
			dpllProcesses, err := dn.setupDPLL(nodeProfile, clockType, ts2phcProc)
			if err != nil {
				return err
			}
			dprocesses = append(dprocesses, dpllProcesses...)
			dprocesses = append(dprocesses, ts2phcProc)
		case event.Synce4lProcessName:
			proc, err := NewSyncEProcess(env)
			if err != nil {
				return err
			}
			dprocesses = append(dprocesses, proc)
		case event.ChronydProcessName:
			proc, err := NewChronydProcess(env)
			if err != nil {
				return err
			}
			dprocesses = append(dprocesses, proc)
		}

		if len(dprocesses) == 0 {
			continue
		}
		printNodeProfile(nodeProfile)
		dn.processManager.process = append(dn.processManager.process, dprocesses...)
		for _, proc := range dprocesses {
			glog.Infof("Added process %s[%s] to process manager for profile %s", proc.Name(), proc.ConfigName(), *nodeProfile.Name)
		}
	}
	return nil
}

// assembleHAClock builds the composite HA clock for an HA phc2sys profile. It
// creates each member's BC clock and ptp4l processes, then the HA phc2sys process,
// and registers a single HAClock that owns the members. Only the HAClock is
// registered with the clock manager (keyed by phc2sys.{runID}.config, which carries
// the source-selection events); member ptp4l events route to it via its member
// configs, so members publish no standalone node sync state.
func (dn *Daemon) assembleHAClock(haProfileName string, memberNames []string, topology *ProfileTopology) error {
	haProfile := topology.findProfile(haProfileName)
	if haProfile == nil {
		return fmt.Errorf("HA profile %q not found", haProfileName)
	}
	haRunID, ok := topology.profileRunID[haProfileName]
	if !ok {
		return fmt.Errorf("HA profile %q has no run ID", haProfileName)
	}

	var members []clock.HAMember
	for _, memberName := range memberNames {
		if !dn.profileGeneration.Active() {
			return context.Canceled
		}
		memberProfile := topology.findProfile(memberName)
		memberRunID, hasRunID := topology.profileRunID[memberName]
		if memberProfile == nil || !hasRunID {
			glog.Warningf("HA profile %q references member profile %q which is not applied; skipping it", haProfileName, memberName)
			continue
		}

		// HA member BC: owned by the composite HA clock, not registered standalone.
		th := dn.prepareProfile(memberProfile)
		bc, err := clock.NewBC(clockCfgName(memberRunID), false, th)
		if err != nil {
			return err
		}
		members = append(members, clock.HAMember{Profile: memberName, Clock: bc})

		if createErr := dn.createProcesses(memberRunID, memberProfile, topology, event.BC, "", nil); createErr != nil {
			return createErr
		}
	}
	if len(members) == 0 {
		return fmt.Errorf("HA profile %q has no member clocks to compose", haProfileName)
	}

	// HA phc2sys profile disciplines the system clock across the members.
	if !dn.profileGeneration.Active() {
		return context.Canceled
	}
	dn.prepareProfile(haProfile)
	if err := dn.createProcesses(haRunID, haProfile, topology, event.SysClock, "", nil); err != nil {
		return err
	}

	haCfgName := fmt.Sprintf("%s.%d.config", event.Phc2SysProcessName, haRunID)
	haClock, err := clock.NewHA(haCfgName, members...)
	if err != nil {
		return err
	}
	if err = dn.processManager.clockMgr.AddClock(haClock); err != nil {
		return fmt.Errorf("failed to register HA clock for profile %s: %v", haProfileName, err)
	}
	glog.Infof("Registered HA clock %s composing %d member(s) for profile %s", haCfgName, len(members), haProfileName)
	return nil
}

func (*Daemon) inspectProfile(nodeProfile *ptpv1.PtpProfile) (event.ClockType, string, []string, error) {
	var clockType event.ClockType

	profileClockType, profileClockTypefound := nodeProfile.PtpSettings["clockType"]
	var leadingNic string
	var upstreamPorts []string

	if profileClockTypefound {
		switch profileClockType {
		case TGM:
			clockType = event.GM
		case TBC:
			clockType = event.TBC
			leadingNic = nodeProfile.PtpSettings["leadingInterface"]
			if portsStr, ok := nodeProfile.PtpSettings["upstreamPort"]; ok {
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
		// set before the event.Ts2PhcProcessName case where it is used.
		err := ptp4lOutput.PopulatePtp4lConf(nodeProfile.Ptp4lConf, nodeProfile.Ptp4lOpts)
		if err != nil {
			return "", "", nil, err
		}
		clockType = ptp4lOutput.clock_type
	}
	return clockType, leadingNic, upstreamPorts, nil
}

// Validate that all plugin names in the profile match registered plugins
func (dn *Daemon) checkPlugins(nodeProfile *ptpv1.PtpProfile, pluginErrors []error) []error {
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
	return pluginErrors
}

// Check if hardware configs are available for this profile
// If hardware configs arrive later, reconciliation will re-apply the profile
func (dn *Daemon) initHardware(nodeProfile *ptpv1.PtpProfile, pluginErrors []error) []error {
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
	return pluginErrors
}

func processConfigFor(dprocess *ptpProcess, clockType event.ClockType, eventCh chan event.Event) config.ProcessConfig {
	cfg := config.ProcessConfig{
		ClockType:         clockType,
		ConfigName:        dprocess.configName,
		EventChannel:      eventCh,
		InitialPTPState:   event.PTP_FREERUN,
		ProfileGeneration: dprocess.profileGeneration,
	}
	if dprocess.ptpClockThreshold != nil {
		cfg.GMThreshold = config.Threshold{
			Max:             dprocess.ptpClockThreshold.MaxOffsetThreshold,
			Min:             dprocess.ptpClockThreshold.MinOffsetThreshold,
			HoldOverTimeout: dprocess.ptpClockThreshold.HoldOverTimeout,
		}
	}
	return cfg
}

func (dn *Daemon) setupGPSDAndGPSPipe(nodeProfile *ptpv1.PtpProfile, dprocess *ptpProcess) ([]process.Process, error) {
	var gnssInitConfig *ublox.InitConfig
	if nodeProfile.Name != nil && dn.hardwareConfigManager.ReadyHardwareConfigForProfile(*nodeProfile.Name) {
		gnssPort, gnssErr := dn.hardwareConfigManager.GetGNSSSerialPort(nodeProfile)
		if gnssErr != nil {
			if dn.hardwareConfigManager.HasExplicitGNSSMatcher(nodeProfile) {
				return nil, fmt.Errorf("HardwareConfig GNSS selector failed; refusing to start GPSD with a fallback device: %w", gnssErr)
			}
			glog.Warningf("HardwareConfig GNSS device detection failed: %v", gnssErr)
		} else if gnssPort != "" {
			glog.Infof("HardwareConfig GNSS device detected: %s (overriding ts2phc config)", gnssPort)
			dprocess.gnssSerialPort = gnssPort
		}

		gnssInitConfig = dn.hardwareConfigManager.GetGNSSInitConfig(nodeProfile)
		glog.Infof("HardwareConfig GNSS initialization configured: %t", gnssInitConfig != nil)
	}

	if dprocess.gnssSerialPort == "" {
		dprocess.gnssSerialPort = GPSDDefaultGNSSSerialPort
		glog.Warningf("Setting GNSS serial port to %s", dprocess.gnssSerialPort)
	}
	gmInterface := dprocess.ifaces.GetLeadingInterface().Name
	glog.Infof("Working with GNSS serial port %s, leading iface %s", dprocess.gnssSerialPort, gmInterface)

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

	gpsdProcess := NewGpsdProcess(dprocess.gnssSerialPort, gmInterface, dprocess.messageTag, gnssInitConfig, gnssResultsFn, nodeProfile, dn.processManager.eventsIn, processConfigFor(dprocess, dprocess.clockType, dn.processManager.eventsIn))

	// init gpspipe
	gpsPipeProcess := NewGpsPipeProcess(dprocess.messageTag, nodeProfile, dn.processManager.eventsIn, dprocess.configName)
	gpsPipeProcess.(*GpsPipe).profileGeneration = dn.profileGeneration

	// Ts2phc startup condition
	dprocess.conditions = map[process.Action]process.Condition{
		process.ActionStart: process.OnProcessUp{
			Source:     event.GPSPIPE,
			ConfigName: dprocess.configName,
		},
	}

	return []process.Process{gpsdProcess, gpsPipeProcess}, nil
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

func (dn *Daemon) setupDPLL(nodeProfile *ptpv1.PtpProfile, clockType event.ClockType, dprocess *ptpProcess) ([]process.Process, error) {
	// TODO: Try to inject DPLL processes via plugin ?
	var localMaxHoldoverOffSet uint64 = dpll.LocalMaxHoldoverOffSet
	var localHoldoverTimeout uint64 = dpll.LocalHoldoverTimeout
	var maxInSpecOffset uint64 = dpll.MaxInSpecOffset
	var inSyncConditionTh uint64 = dpll.MaxInSpecOffset
	var inSyncConditionTimes uint64 = 1
	var err error

	hardwareConfigInUse := nodeProfile.Name != nil && dn.hardwareConfigManager != nil &&
		dn.hardwareConfigManager.ReadyHardwareConfigForProfile(*nodeProfile.Name)
	sInSyncConditionTh, found1 := nodeProfile.PtpSettings["inSyncConditionThreshold"]
	if found1 {
		inSyncConditionTh, err = strconv.ParseUint(sInSyncConditionTh, 0, 64)
		if err != nil {
			return nil, fmt.Errorf("failed to parse inSyncConditionThreshold: %s", err)
		}
	}

	sInSyncConditionTim, found2 := (*nodeProfile).PtpSettings["inSyncConditionTimes"]
	if found2 {
		inSyncConditionTimes, err = strconv.ParseUint(sInSyncConditionTim, 0, 64)
		if err != nil {
			return nil, fmt.Errorf("failed to parse inSyncConditionTimes: %s", err)
		}
	}

	// In HardwareConfig mode, holdover parameters and flags must come from
	// HardwareConfig (or DPLL defaults), not legacy per-device overrides.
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
		if profileClockType(nodeProfile) == TBC {
			interfacesToUse = hardwareConfigIfaces
		} else {
			// Keep the source classification from ts2phc (notably GNSS vs PPS),
			// but only monitor interfaces whose PHC is represented by HardwareConfig.
			// Preserve ts2phc's source classification for the DPLL event source.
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

	dpllDaemonList := []process.Process{}

	for _, iface := range interfacesToUse {
		var eventSource []event.EventSource
		if iface.Source == event.GNSS || iface.Source == event.PPS ||
			(iface.Source == event.PTP4l && profileClockType(nodeProfile) == TBC) {
			if nodeProfile.PtpSettings[dpll.PtpSettingsDpllIgnoreKey(iface.Name)] == "true" {
				glog.Warningf("Skipping DPLL for %s because it is explicitly ignored", iface.Name)
				continue
			}

			flags := dpll.Flag(0)

			clockIDInterfaceName := iface.Name
			if hardwareConfigInUse && profileClockType(nodeProfile) != TBC {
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

			// Keep per-device settings independent; a later DPLL must not inherit
			// thresholds or flags from the preceding interface.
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
				var i uint64
				i, err = strconv.ParseUint(v, 10, 64)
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
			processCfg := processConfigFor(dprocess, clockType, dn.processManager.eventsIn)
			dpllDaemon := dpll.NewDpll(clockID, deviceLocalMaxHoldoverOffSet, deviceLocalHoldoverTimeout,
				deviceMaxInSpecOffset, iface.Name, eventSource, dpll.NONE, dn.GetPhaseOffsetPinFilter(nodeProfile),
				// Used only in T-BC in-sync condition:
				inSyncConditionTh, inSyncConditionTimes, flags,
				processCfg, nodeProfile, dpll.WithRestartCallback(func() {
					processRestartCounter(event.DpllProcessName, processCfg.ConfigName).Inc()
				}))
			glog.Infof("depending on %s", dpllDaemon.DependsOn())
			updateTBCDPLLThresholdMetrics(Threshold, NodeName, nodeProfile, iface, flags, tbcDPLLThresholds{
				inSyncThreshold: inSyncConditionTh, inSyncSamples: inSyncConditionTimes,
				maxInSpecOffset: deviceMaxInSpecOffset, localMaxHoldoverOffset: deviceLocalMaxHoldoverOffSet,
				localHoldoverTimeout: deviceLocalHoldoverTimeout,
			})
			// Set hardwareconfig handler if hardwareconfig manager is available
			dpllDaemon.SetHardwareConfigHandler(func(devices []*dpllnl.DoDeviceGetReply) error {
				return dn.hardwareConfigManager.ProcessDPLLDeviceNotifications(devices)
			})
			dpllDaemonList = append(dpllDaemonList, dpllDaemon)
		}
	}
	return dpllDaemonList, nil
}

// GetPhaseOffsetPinFilter returns a map of phase offset pin filters from the node profile.
func (dn *Daemon) GetPhaseOffsetPinFilter(nodeProfile *ptpv1.PtpProfile) map[string]map[string]string {
	phaseOffsetPinFilter := map[string]map[string]string{}
	for k, v := range (*nodeProfile).PtpSettings {
		if strings.Contains(k, "phaseOffsetFilter") {
			filterKey := strings.Split(k, ".")
			property := filterKey[len(filterKey)-1]
			clockIDStr := filterKey[len(filterKey)-2]
			if len(phaseOffsetPinFilter[clockIDStr]) == 0 {
				phaseOffsetPinFilter[clockIDStr] = map[string]string{}
			}
			phaseOffsetPinFilter[clockIDStr][property] = v
			continue
		}
	}
	return phaseOffsetPinFilter
}

func getProfileName(profile *ptpv1.PtpProfile) string {
	profileName := "<nil>"
	if profile != nil && profile.Name != nil {
		profileName = *profile.Name
	}
	return profileName
}

// osClockFilterConfig resolves profile settings without putting filter state on
// a process. The shared OsClock owns the configured filter.
func osClockFilterConfig(nodeProfile *ptpv1.PtpProfile) clock.OSClockFilterConfig {
	threshold := float64(getPTPThreshold(nodeProfile).MaxOffsetThreshold)
	cfg := clock.OSClockFilterConfig{
		InSyncThreshold:    threshold,
		OutOfSyncThreshold: threshold,
		Samples:            defaultSysOffsetSamples,
	}
	if th := nodeProfile.PtpClockThreshold; th != nil {
		if th.SysOffsetInSyncThreshold != nil {
			cfg.InSyncThreshold = float64(*th.SysOffsetInSyncThreshold)
		}
		if th.SysOffsetOutOfSyncThreshold != nil {
			cfg.OutOfSyncThreshold = float64(*th.SysOffsetOutOfSyncThreshold)
		}
		if th.SysOffsetSamples != nil && *th.SysOffsetSamples > 0 {
			cfg.Samples = int(*th.SysOffsetSamples)
		} else if th.SysOffsetSamples != nil {
			glog.Warningf("invalid sysOffsetSamples=%d, using default %d", *th.SysOffsetSamples, defaultSysOffsetSamples)
		}
	}
	return cfg
}

// resolvePTPThreshold resolves a profile's clock thresholds (max/min offset in
// ns, holdover timeout in secs), applying the same defaulting as
// cloud-event-proxy's UpdatePTPThreshold. It is the single source of truth for
// both the openshift_ptp_threshold gauge and the BC/OC clock state machine.
func resolvePTPThreshold(nodeProfile *ptpv1.PtpProfile) event.PtpClockThreshold {
	maxOffset, minOffset, holdoverTimeout := int64(100), int64(-100), int64(5)
	if th := nodeProfile.PtpClockThreshold; th != nil {
		if th.MaxOffsetThreshold > 0 {
			maxOffset = th.MaxOffsetThreshold
		}
		if th.MinOffsetThreshold > maxOffset {
			minOffset = maxOffset - 1 // keep min one ns below max
		} else {
			minOffset = th.MinOffsetThreshold
		}
		if th.HoldOverTimeout > 0 {
			holdoverTimeout = th.HoldOverTimeout
		}
	} else if isNtpFailoverEnabled(nodeProfile) {
		maxOffset, minOffset = 1000, -1000
	}
	return event.PtpClockThreshold{
		MaxOffsetThreshold: maxOffset,
		MinOffsetThreshold: minOffset,
		HoldOverTimeout:    holdoverTimeout,
	}
}

func haSocketOpts(topology *ProfileTopology) string {
	socketOptions := []string{}
	for _, profile := range topology.haMemberNames() {
		if runID, ok := topology.profileRunID[profile]; ok {
			socketOptions = append(socketOptions, "-z "+getPtp4lSocket(configPrefix, runID))
		}
	}
	return strings.Join(socketOptions, " ")
}

// populateHAInterfaces sets each HA phc2sys process interface map
func (dn *Daemon) populateHAInterfaces(topology *ProfileTopology) {
	phc2sysProcesses := dn.processManager.findProcessesByName(event.Phc2SysProcessName)
	ptp4lProcesses := dn.processManager.findProcessesByName(event.Ptp4lProcessName)

	if len(phc2sysProcesses) > 1 {
		glog.Warning("there is more than one phc2sys process")
	}

	// note there should only ever be <= 1 phc2sys process but
	// looping also handles the 0 case nicely
	for _, proc := range phc2sysProcesses {
		phc2sysProcess := proc.(*ptpProcess)
		if !topology.isHAProfile(getProfileName(proc.Profile())) {
			continue
		}

		for _, ptp4lProc := range ptp4lProcesses {
			ptp4lProcess, ok := ptp4lProc.(*ptpProcess)
			if !ok {
				continue
			}
			profileName := getProfileName(ptp4lProcess.Profile())
			if topology.isHAMember(profileName) {
				var ifaces []string
				for _, iface := range ptp4lProcess.ifaces {
					ifaces = append(ifaces, iface.Name)
				}
				phc2sysProcess.haProfile[profileName] = ifaces
			}
		}
	}
}
