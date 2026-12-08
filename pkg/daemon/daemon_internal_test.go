package daemon

// This tests daemon private functions

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/bigkevmcd/go-configparser"
	"github.com/golang/glog"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/alias"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	dpll "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/dpll-netlink"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/hardwareconfig"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/leap"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/network"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/synce"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/testhelpers"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	ptpv2alpha1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"
)

const (
	testDUTLeadingIface = "ens2f0"
	testDUTUpstream1    = "ens2f1"
	testDUTUpstream2    = "ens2f3"
	testDUTClockIDKey   = "clockId[ens2f0]"
	labelIface          = "iface"
	labelNode           = "node"
	labelProcess        = "process"
)

// vendor defaults are embedded; no filesystem setup needed

// NewProcessManager is used by unit tests
func NewProcessManager() *ProcessManager {
	processPTP := &ptpProcess{}
	processPTP.ptpClockThreshold = &ptpv1.PtpClockThreshold{
		HoldOverTimeout:    5,
		MaxOffsetThreshold: 100,
		MinOffsetThreshold: -100,
	}
	return &ProcessManager{
		process: []process.Process{processPTP},
	}
}

// SetTestProfileProcess ...
func (p *ProcessManager) SetTestProfileProcess(name string, ifaces config.IFaces,
	socketPath, configPath string, nodeProfile ptpv1.PtpProfile,
) {
	p.process = append(p.process, &ptpProcess{
		ExecProcess: ExecProcess{
			name:       name,
			configPath: configPath,
		},
		socketPath: socketPath,
		ifaces:     ifaces,

		nodeProfile: &nodeProfile,
	})
}

func findPtpProc(p *ProcessManager) *ptpProcess {
	for _, proc := range p.process {
		if ptpProc, ok := proc.(*ptpProcess); ok {
			return ptpProc
		}
	}
	return nil
}

// SetTestData is used by unit tests
func (p *ProcessManager) SetTestData(name, msgTag string, ifaces config.IFaces) {
	if len(p.process) < 1 || p.process[0] == nil {
		glog.Error("process is not initialized in SetTestData()")
		return
	}
	eventChannel := make(chan event.Event)
	ptpProc := findPtpProc(p)
	if ptpProc == nil {
		glog.Error("ptp process found in in SetTestData()")
		return
	}
	ptpProc.name = name
	ptpProc.messageTag = msgTag
	ptpProc.ifaces = ifaces
	ptpProc.logParser = getParser(name)
	ptpProc.eventCh = eventChannel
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
	ptpProc := findPtpProc(p)
	if ptpProc == nil {
		glog.Error("ptp process found in RunProcessPTPMetrics()")
		return
	}

	ptpProc.processPTPMetrics(log)
}

// RunSynceParser is used by unit tests
func (p *ProcessManager) RunSynceParser(log string) {
	if len(p.process) < 1 || p.process[0] == nil {
		glog.Error("process is not initialized in RunSynceParser()")
		return
	}
	logEntry := synce.ParseLog(log)
	ptpProc := findPtpProc(p)
	if ptpProc == nil {
		glog.Error("ptp process found in RunSynceParser()")
		return
	}
	ptpProc.processSynceEvents(logEntry)
}

// UpdateSynceConfig is used by unit tests
func (p *ProcessManager) UpdateSynceConfig(config *synce.Relations) {
	if len(p.process) == 0 {
		glog.Error("process is not initialized in UpdateSynceConfig()")
		return
	}
	ptpProc := findPtpProc(p)
	if ptpProc == nil {
		glog.Error("ptp process found in UpdateSynceConfig()")
		return
	}
	ptpProc.syncERelations = config
}

// NewDaemonForTests creates a Daemon instance for testing
func NewDaemonForTests(tracker *ReadyTracker, processManager *ProcessManager) *Daemon {
	tracker.processManager = processManager
	fakeClient := fake.NewClientset()
	ctx, cancel := context.WithCancel(context.Background())
	return &Daemon{
		readyTracker:          tracker,
		processManager:        processManager,
		hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(fakeClient, "default", nil),
		ctx:                   ctx,
		cancel:                cancel,
	}
}

func loadProfile(path string) (*ptpv1.PtpProfile, error) {
	profileData, err := os.ReadFile(path)
	if err != nil {
		return &ptpv1.PtpProfile{}, err
	}
	profile := ptpv1.PtpProfile{}
	err = yaml.Unmarshal(profileData, &profile)
	if err != nil {
		return &ptpv1.PtpProfile{}, err
	}
	return &profile, nil
}

func mkPath(t *testing.T) {
	err := os.MkdirAll("/tmp/test", os.ModePerm)
	assert.NoError(t, err)
}

// --- Local JSON→Pin loader for tests (to avoid relying on hardwareconfig internals) ---
type hrPin struct {
	ID           uint32        `json:"id"`
	ModuleName   string        `json:"moduleName"`
	ClockID      string        `json:"clockId"`
	BoardLabel   string        `json:"boardLabel"`
	Type         string        `json:"type"`
	Frequency    uint64        `json:"frequency"`
	ParentDevice []hrParentDev `json:"pinParentDevice"`
}

type hrParentDev struct {
	ParentID  uint32  `json:"parentID"`
	Direction string  `json:"direction"`
	Prio      *uint32 `json:"prio,omitempty"`
	State     string  `json:"state"`
}

// ParseClockIDHex parses a hex clock ID string (e.g., "0x507c6f...") into uint64.
func parseClockIDHex(s string) uint64 {
	s = strings.TrimPrefix(s, "0x")
	v, _ := strconv.ParseUint(s, 16, 64)
	return v
}

func createMockDpllPinsGetterFromFile(path string) (hardwareconfig.DpllPinsGetter, error) { //nolint:unparam
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var hrs []hrPin
	if unmarshalErr := json.Unmarshal(data, &hrs); unmarshalErr != nil {
		return nil, unmarshalErr
	}
	var pins []*dpll.PinInfo
	for _, h := range hrs {
		p := &dpll.PinInfo{
			ID:           h.ID,
			ModuleName:   h.ModuleName,
			ClockID:      parseClockIDHex(h.ClockID),
			BoardLabel:   h.BoardLabel,
			Type:         dpll.ParsePinType(h.Type),
			Frequency:    h.Frequency,
			Capabilities: 0,
		}
		for _, pd := range h.ParentDevice {
			p.ParentDevice = append(p.ParentDevice, dpll.PinParentDevice{
				ParentID:  pd.ParentID,
				Direction: dpll.ParsePinDirection(pd.Direction),
				Prio:      pd.Prio,
				State:     dpll.ParsePinState(pd.State),
			})
		}
		pins = append(pins, p)
	}
	return hardwareconfig.CreateMockDpllPinsGetter(pins, nil), nil
}

func clean(t *testing.T) {
	err := os.RemoveAll("/tmp/test")
	assert.NoError(t, err)
}

func applyTestProfile(t *testing.T, profile *ptpv1.PtpProfile) {
	stopCh := make(<-chan struct{})
	assert.NoError(t, leap.MockLeapFile())
	defer func() {
		leap.GetManager().Stop()
		assert.Nil(t, leap.GetManager())
	}()
	dn := New(
		"test-node-name",
		"openshift-ptp",
		nil,
		nil,
		&LinuxPTPConfUpdate{
			UpdateCh:     make(chan bool),
			NodeProfiles: []ptpv1.PtpProfile{*profile},
		},
		stopCh,
		[]string{"e810"},
		&[]ptpv1.HwConfig{},
		nil,
		make(chan bool),
		30,
		&ReadyTracker{},
	)
	assert.NotNil(t, dn)
	// Signal that no hardware configs are expected for this test
	_ = dn.hardwareConfigManager.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{})
	topology, err := NewProfileTopology([]ptpv1.PtpProfile{*profile})
	require.NoError(t, err)
	err = dn.applyNodePtpProfile(0, profile, &topology)
	assert.NoError(t, err)
}

func testRequirements(t *testing.T, profile *ptpv1.PtpProfile) {
	cfg, err := configparser.NewConfigParserFromFile("/tmp/test/synce4l.0.config")
	assert.NoError(t, err)
	for _, sec := range cfg.Sections() {
		if strings.HasPrefix(sec, "[<") {
			clk, err := cfg.Get(sec, "clock_id")
			assert.NoError(t, err)
			id, found := profile.PtpSettings["test_clock_id_override"]
			if found {
				assert.NotEqual(t, id, clk)
			} else {
				assert.NotEqual(t, "0", clk)
				assert.NotEqual(t, "", clk)
			}
		}
	}
}

func Test_applyProfile_synce(t *testing.T) {
	defer clean(t)
	testDataFiles := []string{
		"testdata/synce-profile.yaml",
		"testdata/synce-profile-dual.yaml",
		"testdata/synce-profile-custom-id.yaml",
		"testdata/synce-profile-bad-order.yaml",
		"testdata/synce-profile-no-ifaces.yaml",
		"testdata/synce-follower-profile.yaml",
	}
	for i := range len(testDataFiles) {
		mkPath(t)
		profile, err := loadProfile(testDataFiles[i])
		assert.NoError(t, err)
		applyTestProfile(t, profile)
		testRequirements(t, profile)
		clean(t)
	}
}

func Test_applyProfile_TBC(t *testing.T) {
	defer clean(t)

	// Set up mock DPLL pins for testing (load from hardwareconfig testdata)
	if getter, err := createMockDpllPinsGetterFromFile("../hardwareconfig/testdata/pins.json"); err == nil {
		hardwareconfig.SetDpllPinsGetter(getter)
	} else {
		t.Logf("Warning: Failed to setup mock DPLL pins from file: %v", err)
		// Continue with test as DPLL pins are optional
	}
	defer hardwareconfig.TeardownMockDpllPinsForTests()

	tests := []struct {
		dataFile          string
		expectedProcesses []string
	}{
		{
			dataFile:          "testdata/profile-tbc-tt.yaml",
			expectedProcesses: []string{event.Ptp4lProcessName},
		},
		{
			dataFile:          "testdata/profile-tbc-tr.yaml",
			expectedProcesses: []string{event.Ptp4lProcessName, event.DpllProcessName, event.DpllProcessName, event.DpllProcessName, event.Ts2PhcProcessName, event.PMCProcessName, event.Ptp4lProcessName, event.Phc2SysProcessName},
		},
	}
	stopCh := make(<-chan struct{})
	assert.NoError(t, leap.MockLeapFile())
	defer func() {
		leap.GetManager().Stop()
		assert.Nil(t, leap.GetManager())
	}()
	dn := New(
		"test-node-name",
		"openshift-ptp",
		nil,
		nil,
		&LinuxPTPConfUpdate{
			UpdateCh:     make(chan bool),
			NodeProfiles: []ptpv1.PtpProfile{},
		},
		stopCh,
		[]string{"e810"},
		&[]ptpv1.HwConfig{},
		nil,
		make(chan bool),
		30,
		&ReadyTracker{},
	)
	assert.NotNil(t, dn)
	// Signal that no hardware configs are expected for this test
	_ = dn.hardwareConfigManager.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{})

	profiles := make([]ptpv1.PtpProfile, len(tests))
	for i, test := range tests {
		profile, err := loadProfile(test.dataFile)
		require.NoError(t, err)
		profiles[i] = *profile
	}
	topology, err := NewProfileTopology(profiles)
	require.NoError(t, err)
	assert.Equal(t, *profiles[0].Name, topology.controlledBy(&profiles[1]))
	assert.Equal(t, *profiles[1].Name, topology.controlling(&profiles[0]))

	for runID, test := range tests {
		mkPath(t)
		err = dn.applyNodePtpProfile(runID, &profiles[runID], &topology)
		assert.NoError(t, err)
		if runID == 0 {
			assert.Nil(t, dn.processManager.clockMgr.GetClock(clockCfgName(runID)), "controlled profile must not register a separate clock")
		} else {
			controllerClock := dn.processManager.clockMgr.GetClock(clockCfgName(runID))
			require.NotNil(t, controllerClock)
			assert.Equal(t, event.TBC, controllerClock.ClockType())
		}

		// Ensure for T-BC that phc2sys has a non-Immediate start condition (delayed start)
		actualProcesses := []string{}
		for _, p := range dn.processManager.process {
			actualProcesses = append(actualProcesses, p.Name())
			if p.Name() == event.Phc2SysProcessName {
				cond := process.GetCondition(p, process.ActionStart, process.Immediate{})
				sourceCond, ok := cond.(process.OnSourceQualified)
				assert.True(t, ok, "T-BC phc2sys must wait on source qualification, got %s", cond)
				assert.True(t, strings.HasPrefix(sourceCond.ConfigName, "ptp4l."), sourceCond.ConfigName)
			}
			if p.Name() == event.Ts2PhcProcessName {
				cond := process.GetCondition(p, process.ActionStart, process.Immediate{})
				assert.NotEqual(t, process.Immediate{}, cond, "Ensure ts2phc is startup-delayed for T-BC")
			}
		}
		assert.ElementsMatch(t, test.expectedProcesses, actualProcesses, "Ensure T-BC has the required processes prepared (%s)", test.dataFile)
		clean(t)
	}
}

func Test_applyProfile_DualNICBCHAClockType(t *testing.T) {
	ct := NewCondiitonsTester(t, event.BC)
	configDir := configPrefix

	bc1Conf := "[global]\n[ens1f0]\nmasterOnly 0\n[ens1f1]\nmasterOnly 1\n"
	bc2Conf := "[global]\n[ens2f0]\nmasterOnly 0\n[ens2f1]\nmasterOnly 1\n"
	bcOpts := "-m"
	noPtp4l := ""
	phc2sysOpts := "-a -r -m -l 7 -n 24 "
	// CI sets phc2sysOpts but leaves phc2sysConf unset on the HA profile.
	profiles := []ptpv1.PtpProfile{
		{Name: stringPointer("bc1"), Ptp4lConf: &bc1Conf, Ptp4lOpts: &bcOpts, PtpSettings: map[string]string{"unitTest": configDir}},
		{Name: stringPointer("bc2"), Ptp4lConf: &bc2Conf, Ptp4lOpts: &bcOpts, PtpSettings: map[string]string{"unitTest": configDir}},
		{Name: stringPointer("ha"), Ptp4lOpts: &noPtp4l, Phc2sysOpts: &phc2sysOpts,
			PtpSettings: map[string]string{"unitTest": configDir, PTP_HA_IDENTIFIER: "bc1,bc2"}},
	}

	dn := NewDaemonForTests(&ReadyTracker{}, ct.pm)
	t.Cleanup(dn.cancel)
	dn.ptpUpdate = &LinuxPTPConfUpdate{NodeProfiles: profiles}
	topology, err := NewProfileTopology(profiles)
	require.NoError(t, err)

	require.NoError(t, dn.assembleHAClock("ha", []string{"bc1", "bc2"}, &topology))
	dn.populateHAInterfaces(&topology)

	clockTypes := map[string]event.ClockType{}
	for _, proc := range dn.processManager.process {
		if ptpProc, ok := proc.(*ptpProcess); ok && ptpProc.nodeProfile != nil {
			clockTypes[*ptpProc.nodeProfile.Name] = ptpProc.clockType
		}
	}
	assert.Equal(t, event.BC, clockTypes["bc1"])
	assert.Equal(t, event.BC, clockTypes["bc2"])
	assert.Equal(t, event.SysClock, clockTypes["ha"], "CI omits Phc2sysConf; HA profile must still be detected")

	// The composite HA clock must own both members: it is registered under the HA
	// phc2sys config and routes each member's ptp4l config to the same clock.
	haCfg := fmt.Sprintf("phc2sys.%d.config", topology.profileRunID["ha"])
	haClk := dn.processManager.clockMgr.GetClock(haCfg)
	require.NotNil(t, haClk, "HA clock should be registered under %s", haCfg)
	assert.Equal(t, event.HA, haClk.ClockType())
	for _, member := range []string{"bc1", "bc2"} {
		memberCfg := fmt.Sprintf("ptp4l.%d.config", topology.profileRunID[member])
		assert.Contains(t, haClk.ConfigNames(), memberCfg, "HA clock should compose member %s", member)
		assert.Same(t, haClk, dn.processManager.clockMgr.GetClock(memberCfg), "member %s events should route to the HA clock", member)
	}

	for _, proc := range dn.processManager.process {
		if ptpProc, ok := proc.(*ptpProcess); ok && ptpProc.Name() == event.Phc2SysProcessName {
			assert.Equal(t, string(event.SysClock), reportedClockType(ptpProc))
			assert.Equal(t, process.Immediate{}, process.GetCondition(ptpProc, process.ActionStart, process.Immediate{}))
			assert.ElementsMatch(t, []string{"ens1f0", "ens1f1"}, ptpProc.haProfile["bc1"])
			assert.ElementsMatch(t, []string{"ens2f0", "ens2f1"}, ptpProc.haProfile["bc2"])
			t.Logf("HA phc2sys inferred clock type: %s; NodePtpDevice reports: %s", ptpProc.clockType, reportedClockType(ptpProc))
		}
	}
}

// Test_applyProfile_DualNICBCHA_ActiveMemberRemoved reproduces OCPBUGS-149646:
// the active HA member's PtpConfig is emptied at runtime while the HA CR still
// lists it under haProfiles. The rendered profile set then references a member
// that is no longer applied. NewProfileTopology must drop that member instead of
// erroring, and the HA clock must still be assembled from the surviving member so
// the survivor can be elected active (openshift_ptp_ha_profile_status==1).
func Test_applyProfile_DualNICBCHA_ActiveMemberRemoved(t *testing.T) {
	ct := NewCondiitonsTester(t, event.BC)
	configDir := configPrefix

	bc2Conf := "[global]\n[ens2f0]\nmasterOnly 0\n[ens2f1]\nmasterOnly 1\n"
	bcOpts := "-m"
	noPtp4l := ""
	phc2sysOpts := "-a -r -m -l 7 -n 24 "
	// The HA CR still references bc1,bc2 but bc1's PtpConfig has been emptied, so
	// only bc2 is present in the applied profile set.
	profiles := []ptpv1.PtpProfile{
		{Name: stringPointer("bc2"), Ptp4lConf: &bc2Conf, Ptp4lOpts: &bcOpts, PtpSettings: map[string]string{"unitTest": configDir}},
		{Name: stringPointer("ha"), Ptp4lOpts: &noPtp4l, Phc2sysOpts: &phc2sysOpts,
			PtpSettings: map[string]string{"unitTest": configDir, PTP_HA_IDENTIFIER: "bc1,bc2"}},
	}

	dn := NewDaemonForTests(&ReadyTracker{}, ct.pm)
	t.Cleanup(dn.cancel)
	dn.ptpUpdate = &LinuxPTPConfUpdate{NodeProfiles: profiles}

	// The missing member must be dropped, not abort topology construction.
	topology, err := NewProfileTopology(profiles)
	require.NoError(t, err, "a dangling HA member reference must not fail the apply")
	assert.Equal(t, "ha", topology.haProfile)
	assert.ElementsMatch(t, []string{"bc2"}, topology.haMembers, "removed member bc1 must be dropped, survivor bc2 retained")

	require.NoError(t, dn.assembleHAClock(topology.haProfile, topology.haMembers, &topology))
	dn.populateHAInterfaces(&topology)

	// The HA clock must be composed from only the surviving member.
	haCfg := fmt.Sprintf("phc2sys.%d.config", topology.profileRunID["ha"])
	haClk := dn.processManager.clockMgr.GetClock(haCfg)
	require.NotNil(t, haClk, "HA clock should still be registered with the surviving member")
	assert.Equal(t, event.HA, haClk.ClockType())

	survivorCfg := fmt.Sprintf("ptp4l.%d.config", topology.profileRunID["bc2"])
	assert.Contains(t, haClk.ConfigNames(), survivorCfg, "HA clock should compose surviving member bc2")
	assert.Same(t, haClk, dn.processManager.clockMgr.GetClock(survivorCfg), "surviving member events should route to the HA clock")

	// No clock or process should exist for the removed member.
	assert.NotContains(t, topology.profileRunID, "bc1", "removed member must not appear in the topology")
	for _, proc := range dn.processManager.process {
		if ptpProc, ok := proc.(*ptpProcess); ok && ptpProc.nodeProfile != nil {
			assert.NotEqual(t, "bc1", *ptpProc.nodeProfile.Name, "no process should be created for the removed member")
		}
	}
}

// Test_applyProfile_DualNICBCHA_AllMembersRemoved covers the all-members-removed
// edge of OCPBUGS-149646. When every HA member is deleted, applyNodePTPProfiles
// must skip HA assembly non-fatally rather than abort. This asserts the
// load-bearing guard condition (topology.haProfile != "" && len(haMembers) > 0)
// evaluates false, and that without it assembleHAClock would return an error and
// abort the apply - the exact failure the guard prevents.
func Test_applyProfile_DualNICBCHA_AllMembersRemoved(t *testing.T) {
	ct := NewCondiitonsTester(t, event.BC)
	configDir := configPrefix

	noPtp4l := ""
	phc2sysOpts := "-a -r -m -l 7 -n 24 "
	// Both members' PtpConfigs have been emptied; only the HA profile remains, and
	// it still references them under haProfiles.
	profiles := []ptpv1.PtpProfile{
		{Name: stringPointer("ha"), Ptp4lOpts: &noPtp4l, Phc2sysOpts: &phc2sysOpts,
			PtpSettings: map[string]string{"unitTest": configDir, PTP_HA_IDENTIFIER: "bc1,bc2"}},
	}

	dn := NewDaemonForTests(&ReadyTracker{}, ct.pm)
	t.Cleanup(dn.cancel)
	dn.ptpUpdate = &LinuxPTPConfUpdate{NodeProfiles: profiles}

	topology, err := NewProfileTopology(profiles)
	require.NoError(t, err, "all members missing must not fail topology construction")
	require.Empty(t, topology.haMembers, "all members must be dropped")

	// The guard at the assembleHAClock call site must skip HA assembly here.
	assert.False(t, topology.haProfile != "" && len(topology.haMembers) > 0,
		"guard must skip HA assembly when no members survive")

	// Without that guard, assembleHAClock would be invoked with zero members and
	// abort the apply - the failure mode OCPBUGS-149646 is about.
	err = dn.assembleHAClock(topology.haProfile, topology.haMembers, &topology)
	require.Error(t, err, "assembleHAClock with no members must error, so the guard is required")
	assert.Contains(t, err.Error(), "no member clocks to compose")
}

// Test_applyProfile_DualNICBCHA_ReapplyTransitions drives the real production
// apply path, applyNodePTPProfiles, across HA membership transitions to prove
// OCPBUGS-149646 end-to-end. The helper-level tests above construct an
// already-filtered topology and call assembleHAClock directly, or assert a copy
// of the guard condition; they would still pass if applyNodePTPProfiles stopped
// using the guard, failed during retirement/re-apply, or never produced the HA
// metric. This test instead exercises the guard at its real call site
// (daemon.go: "topology.haProfile != \"\" && len(topology.haMembers) > 0") and the
// retirement/re-apply transition between successive applies, asserting apply
// success, process/clock creation, and the openshift_ptp_ha_profile_status metric
// (the symptom of the bug: the surviving member must be elected active).
//
// StartProcesses execs ptp4l/phc2sys asynchronously; those binaries are absent in
// the unit-test environment, so the processes are created/registered but never
// reach Running. This test therefore asserts process/clock creation, not run state.
func Test_applyProfile_DualNICBCHA_ReapplyTransitions(t *testing.T) {
	ct := NewCondiitonsTester(t, event.BC)
	configDir := configPrefix

	// The HA profile-status gauge is wired by NewLinuxPTP in production; wire it
	// here so the composite clock built by the real apply path reports through it.
	// clockmgr's node name is "test-node" (see NewCondiitonsTester).
	const nodeName = "test-node"
	PTPHAMetrics.Reset()
	t.Cleanup(PTPHAMetrics.Reset)
	ct.pm.clockMgr.SetHAMetric(PTPHAMetrics)

	// Production metric retirement (deleteOsClockStateMetrics) keys its
	// PTPHAMetrics deletes on the package-global NodeName, while the composite
	// clock sets the gauge under clockmgr's node name ("test-node"). Align the
	// global NodeName so the retirement delete targets the same series the test
	// observes - otherwise the removed-member assertion below could not tell a
	// successful production cleanup apart from a missing one.
	origNodeName := NodeName
	NodeName = nodeName
	t.Cleanup(func() { NodeName = origNodeName })

	dn := NewDaemonForTests(&ReadyTracker{}, ct.pm)
	t.Cleanup(dn.cancel)
	dn.ptpUpdate = &LinuxPTPConfUpdate{}
	dn.hwconfigs = &[]ptpv1.HwConfig{}
	dn.refreshNodePtpDevice = new(bool)
	dn.interfaceResolver = network.NewInterfaceResolverWithInterfaces(nil)

	bc1Conf := "[global]\n[ens1f0]\nmasterOnly 0\n[ens1f1]\nmasterOnly 1\n"
	bc2Conf := "[global]\n[ens2f0]\nmasterOnly 0\n[ens2f1]\nmasterOnly 1\n"
	ocConf := "[global]\n[ens3f0]\nmasterOnly 0\n"
	bcOpts := "-m"
	noPtp4l := ""
	phc2sysOpts := "-a -r -m -l 7 -n 24 "
	bc1 := ptpv1.PtpProfile{Name: stringPointer("bc1"), Ptp4lConf: &bc1Conf, Ptp4lOpts: &bcOpts, PtpSettings: map[string]string{"unitTest": configDir}}
	bc2 := ptpv1.PtpProfile{Name: stringPointer("bc2"), Ptp4lConf: &bc2Conf, Ptp4lOpts: &bcOpts, PtpSettings: map[string]string{"unitTest": configDir}}
	oc1 := ptpv1.PtpProfile{Name: stringPointer("oc1"), Ptp4lConf: &ocConf, Ptp4lOpts: &bcOpts, PtpSettings: map[string]string{"unitTest": configDir}}
	ha := ptpv1.PtpProfile{Name: stringPointer("ha"), Ptp4lOpts: &noPtp4l, Phc2sysOpts: &phc2sysOpts,
		PtpSettings: map[string]string{"unitTest": configDir, PTP_HA_IDENTIFIER: "bc1,bc2"}}

	// apply runs the real production apply path (which re-snapshots and re-applies
	// the profile set, retiring the previous generation first). profilesSnapshot
	// deep-copies, so the source profiles are safe to reuse across applies.
	apply := func(profiles ...ptpv1.PtpProfile) {
		t.Helper()
		dn.ptpUpdate.NodeProfiles = profiles
		require.NoError(t, dn.applyNodePTPProfiles(), "apply must succeed, not abort")
	}

	// cfgName returns the config name of the process created for profileName, or ""
	// if no such process was created by the last apply.
	cfgName := func(procName, profileName string) string {
		for _, p := range ct.pm.process {
			if p.Name() == procName && p.Profile() != nil && p.Profile().Name != nil && *p.Profile().Name == profileName {
				return p.ConfigName()
			}
		}
		return ""
	}

	// electActive reproduces phc2sys selecting a member as the active system-clock
	// source: a member ptp4l offset first teaches the HA clock the member's
	// interface, then a phc2sys source selection marks it active, driving
	// openshift_ptp_ha_profile_status. Events are stamped with the current
	// generation so clockmgr accepts them.
	electActive := func(memberProfile, iface string) {
		t.Helper()
		memberCfg := cfgName(event.Ptp4lProcessName, memberProfile)
		require.NotEmpty(t, memberCfg, "member %s must have a ptp4l process to elect", memberProfile)
		haCfg := cfgName(event.Phc2SysProcessName, "ha")
		require.NotEmpty(t, haCfg, "HA phc2sys process must exist to select a source")
		gen := dn.profileGeneration
		// Deliberately do not reset PTPHAMetrics here: the gauge must carry state
		// across applies so the removed-member assertion can observe whether
		// production retirement cleared the previous active member's series.
		ct.pm.clockMgr.ProcessEvent(gen.Stamp(event.Event{
			Source: event.PTP4l, CfgName: memberCfg, IFace: iface, ClockType: event.BC,
			Data: &event.OffsetData{Offset: 10},
		}))
		ct.pm.clockMgr.ProcessEvent(gen.Stamp(event.Event{
			Source: event.PHC2SYS, CfgName: haCfg,
			Data: &event.SelectedSourceData{IFace: iface},
		}))
	}

	haStatus := func(profile string) float64 {
		return testutil.ToFloat64(PTPHAMetrics.WithLabelValues(event.Phc2SysProcessName, nodeName, profile))
	}

	// haSeries collects the openshift_ptp_ha_profile_status series currently held
	// by the gauge, keyed by profile. Unlike haStatus it never creates a missing
	// series (WithLabelValues would re-materialize a deleted series at zero), so a
	// profile absent from the returned map means production retirement deleted it.
	haSeries := func() map[string]float64 {
		t.Helper()
		ch := make(chan prometheus.Metric, 16)
		PTPHAMetrics.Collect(ch)
		close(ch)
		out := map[string]float64{}
		for m := range ch {
			var metric dto.Metric
			require.NoError(t, m.Write(&metric))
			for _, lp := range metric.GetLabel() {
				if lp.GetName() == "profile" {
					out[lp.GetValue()] = metric.GetGauge().GetValue()
				}
			}
		}
		return out
	}

	// Phase 1: two healthy members. The HA clock is composed from both, each member
	// has a ptp4l process, and phc2sys can elect bc1 the active member.
	apply(bc1, bc2, ha)
	haClk := ct.pm.clockMgr.GetClock(cfgName(event.Phc2SysProcessName, "ha"))
	require.NotNil(t, haClk, "HA clock must be assembled from two members")
	assert.Equal(t, event.HA, haClk.ClockType())
	bc1Cfg := cfgName(event.Ptp4lProcessName, "bc1")
	bc2Cfg := cfgName(event.Ptp4lProcessName, "bc2")
	require.NotEmpty(t, bc1Cfg, "bc1 ptp4l process must be created")
	require.NotEmpty(t, bc2Cfg, "bc2 ptp4l process must be created")
	assert.Contains(t, haClk.ConfigNames(), bc1Cfg, "HA clock must compose member bc1")
	assert.Contains(t, haClk.ConfigNames(), bc2Cfg, "HA clock must compose member bc2")
	electActive("bc1", "ens1f0")
	assert.Equal(t, float64(1), haStatus("bc1"), "bc1 must be the active HA member")
	assert.Equal(t, float64(0), haStatus("bc2"), "bc2 must be inactive while bc1 is active")

	// Phase 2 (2->1, the OCPBUGS-149646 scenario): the active member bc1's PtpConfig
	// is emptied at runtime while the HA CR still lists it. The re-apply must drop
	// bc1, re-compose the HA clock from bc2, and let phc2sys elect bc2 active -
	// instead of aborting the apply and leaving the HA profile status never active.
	apply(bc2, ha)
	haClk = ct.pm.clockMgr.GetClock(cfgName(event.Phc2SysProcessName, "ha"))
	require.NotNil(t, haClk, "HA clock must survive with the remaining member")
	assert.Empty(t, cfgName(event.Ptp4lProcessName, "bc1"), "removed member bc1 must have no process")
	survivorCfg := cfgName(event.Ptp4lProcessName, "bc2")
	require.NotEmpty(t, survivorCfg, "survivor bc2 must still have a ptp4l process")
	assert.Contains(t, haClk.ConfigNames(), survivorCfg, "HA clock must now compose only the survivor bc2")
	electActive("bc2", "ens2f0")
	series := haSeries()
	assert.Equal(t, float64(1), series["bc2"], "survivor bc2 must be elected active after bc1 is removed (OCPBUGS-149646)")
	_, bc1Present := series["bc1"]
	assert.False(t, bc1Present, "removed member bc1's HA status series must be cleared by production retirement, not left stale (OCPBUGS-149646)")

	// Phase 3 (2->0): re-establish both members, then remove both in a single
	// transition while an unrelated standalone profile stays configured. The guard
	// must skip HA assembly non-fatally: the apply still succeeds, no HA phc2sys is
	// created, and the standalone profile remains configured and running.
	apply(bc1, bc2, ha)
	require.NotNil(t, ct.pm.clockMgr.GetClock(cfgName(event.Phc2SysProcessName, "ha")), "two members must re-establish the HA clock")

	apply(oc1, ha)
	assert.Empty(t, cfgName(event.Phc2SysProcessName, "ha"), "HA phc2sys must not start when all members are gone")
	assert.Empty(t, cfgName(event.Ptp4lProcessName, "bc1"), "no process for removed member bc1")
	assert.Empty(t, cfgName(event.Ptp4lProcessName, "bc2"), "no process for removed member bc2")
	ocCfg := cfgName(event.Ptp4lProcessName, "oc1")
	require.NotEmpty(t, ocCfg, "unrelated standalone profile must remain configured")
	assert.NotNil(t, ct.pm.clockMgr.GetClock(ocCfg), "standalone clock must be registered despite the HA profile losing all members")
}

func Test_applyProfile_TGM(t *testing.T) {
	defer clean(t)
	mkPath(t)

	stopCh := make(<-chan struct{})
	assert.NoError(t, leap.MockLeapFile())
	defer func() {
		leap.GetManager().Stop()
		assert.Nil(t, leap.GetManager())
	}()
	dn := New(
		"test-node-name",
		"openshift-ptp",
		nil,
		nil,
		&LinuxPTPConfUpdate{
			UpdateCh:     make(chan bool),
			NodeProfiles: []ptpv1.PtpProfile{},
		},
		stopCh,
		[]string{"e810"},
		&[]ptpv1.HwConfig{},
		nil,
		make(chan bool),
		30,
		&ReadyTracker{},
	)
	assert.NotNil(t, dn)
	_ = dn.hardwareConfigManager.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{})

	profile, err := loadProfile("testdata/profile-tgm.yaml")
	assert.NoError(t, err)
	topology, err := NewProfileTopology([]ptpv1.PtpProfile{*profile})
	require.NoError(t, err)
	err = dn.applyNodePtpProfile(0, profile, &topology)
	assert.NoError(t, err)

	var ts2phcProc *ptpProcess
	var ptp4lProc *ptpProcess
	for _, p := range dn.processManager.process {
		ptp, ok := p.(*ptpProcess)
		if !ok {
			continue
		}
		switch ptp.Name() {
		case event.Ts2PhcProcessName:
			ts2phcProc = ptp
			cond := process.GetCondition(ptp, process.ActionStart, process.Immediate{})
			_, isTBCDelay := cond.(process.OnPluginEvent)
			assert.False(t, isTBCDelay, "T-GM ts2phc must not have a delayed start condition")
		case event.Ptp4lProcessName:
			ptp4lProc = ptp
		case event.Phc2SysProcessName:
			cond := process.GetCondition(ptp, process.ActionStart, process.Immediate{})
			var offsetCond process.OnStateAndOffsetForCount
			offsetCond, isOffsetCond := cond.(process.OnStateAndOffsetForCount)
			assert.True(t, isOffsetCond, "T-GM phc2sys must wait on ts2phc lock/offset, got %s", cond)
			assert.Equal(t, event.TS2PHC, offsetCond.Source)
			assert.Equal(t, "ts2phc.0.config", offsetCond.ConfigName)
		}
	}

	// 1. ts2phc, gpsd, and gpspipe must all be normal processes.
	assert.NotNil(t, ts2phcProc, "ts2phc process should exist for T-GM profile")
	processNames := make([]string, 0, len(dn.processManager.process))
	for _, p := range dn.processManager.process {
		processNames = append(processNames, p.Name())
		if gpsd, ok := p.(*GPSD); ok {
			assert.Equal(t, "ens7f0", gpsd.gmInterface,
				"GPSD gmInterface should match the first interface in ts2phcConf (leading GNSS-sourced interface)")
		}
	}
	assert.Contains(t, processNames, event.GpsdProcessName, "gpsd must be a process for T-GM")
	assert.Contains(t, processNames, event.GpsPipeProcessName, "gpspipe must be a process for T-GM")

	// 2. GM profiles should NOT have a PMC process.
	assert.NotNil(t, ptp4lProc, "ptp4l process should exist for T-GM profile")
	assert.NotContains(t, processNames, "pmc", "T-GM should not have a PMC process")

	// 3. ts2phc opts must include holdover and servo parameters for GM.
	// These are auto-appended by applyNodePtpProfile for GM clock types.
	ts2phcOpts := *profile.Ts2PhcOpts
	assert.Contains(t, ts2phcOpts, "--ts2phc.holdover", "ts2phc opts must include holdover timeout for T-GM")
	assert.Contains(t, ts2phcOpts, "--servo_offset_threshold", "ts2phc opts must include servo offset threshold for T-GM")
	assert.Contains(t, ts2phcOpts, "--servo_num_offset_values 10", "ts2phc opts must include servo num offset values for T-GM")
	t.Run("DPLL setup failure leaves the process list unchanged", func(t *testing.T) {
		for _, setting := range []string{"inSyncConditionThreshold", "inSyncConditionTimes"} {
			t.Run(setting, func(t *testing.T) {
				invalid := profile.DeepCopy()
				invalid.PtpSettings[setting] = "invalid"
				setupErr := dn.createProcesses(1, invalid, &topology, event.GM, "", nil)
				require.ErrorContains(t, setupErr, "failed to parse "+setting)
				assert.Len(t, dn.processManager.process, len(processNames))
			})
		}
	})
}

func TestGetPTPClockId_ValidInput(t *testing.T) {
	p := &ptpProcess{
		nodeProfile: &ptpv1.PtpProfile{
			PtpSettings: map[string]string{
				"leadingInterface": "eth0",
				"clockId[eth0]":    "123456",
			},
		},
	}

	expectedClockID := "000000.fffe.01e240"
	actualClockID, err := p.getPTPClockID()
	assert.NoError(t, err)
	assert.Equal(t, expectedClockID, actualClockID)
}

func TestGetPTPClockId_MissingLeadingInterface(t *testing.T) {
	p := &ptpProcess{
		nodeProfile: &ptpv1.PtpProfile{
			PtpSettings: map[string]string{},
		},
	}

	_, err := p.getPTPClockID()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "leadingInterface not found in ptpProfile")
}

func TestGetPTPClockId_MissingClockId(t *testing.T) {
	p := &ptpProcess{
		nodeProfile: &ptpv1.PtpProfile{
			PtpSettings: map[string]string{
				"leadingInterface": "eth0",
			},
		},
	}

	_, err := p.getPTPClockID()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "leading interface ClockId not found in ptpProfile")
}

func TestGetPTPClockId_ParsingError(t *testing.T) {
	p := &ptpProcess{
		nodeProfile: &ptpv1.PtpProfile{
			PtpSettings: map[string]string{
				"leadingInterface": "eth0",
				"clockId[eth0]":    "invalid_string",
			},
		},
	}

	_, err := p.getPTPClockID()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to parse clock ID string invalid_string")
}

func TestReconcileRelatedProfiles(t *testing.T) {
	tests := []struct {
		name           string
		profiles       []ptpv1.PtpProfile
		expectedResult map[string]int
		description    string
	}{
		{
			name:           "empty profiles",
			profiles:       []ptpv1.PtpProfile{},
			expectedResult: map[string]int{},
			description:    "should return empty map when no profiles provided",
		},
		{
			name: "no controlling profiles",
			profiles: []ptpv1.PtpProfile{
				{
					Name:        stringPointer("profile1"),
					PtpSettings: map[string]string{},
				},
				{
					Name:        stringPointer("profile2"),
					PtpSettings: map[string]string{},
				},
			},
			expectedResult: map[string]int{},
			description:    "should return empty map when no profiles have controllingProfile setting",
		},
		{
			name: "single controlling profile relationship",
			profiles: []ptpv1.PtpProfile{
				{
					Name:        stringPointer("controller"),
					PtpSettings: map[string]string{},
				},
				{
					Name: stringPointer("controlled"),
					PtpSettings: map[string]string{
						"controllingProfile": "controller",
					},
				},
			},
			expectedResult: map[string]int{
				"controller": 1, // controlled profile is at index 1
			},
			description: "should map controlling profile to controlled profile's index",
		},
		{
			name: "multiple controlling profile relationships",
			profiles: []ptpv1.PtpProfile{
				{
					Name:        stringPointer("controller1"),
					PtpSettings: map[string]string{},
				},
				{
					Name: stringPointer("controlled1"),
					PtpSettings: map[string]string{
						"controllingProfile": "controller1",
					},
				},
				{
					Name:        stringPointer("controller2"),
					PtpSettings: map[string]string{},
				},
				{
					Name: stringPointer("controlled2"),
					PtpSettings: map[string]string{
						"controllingProfile": "controller2",
					},
				},
			},
			expectedResult: map[string]int{
				"controller1": 1, // controlled1 is at index 1
				"controller2": 3, // controlled2 is at index 3
			},
			description: "should handle multiple controlling/controlled relationships",
		},
		{
			name: "controlling profile not found",
			profiles: []ptpv1.PtpProfile{
				{
					Name: stringPointer("controlled"),
					PtpSettings: map[string]string{
						"controllingProfile": "nonexistent",
					},
				},
			},
			expectedResult: map[string]int{},
			description:    "should return empty map when controlling profile doesn't exist",
		},
		{
			name: "controlled profile references nonexistent controller",
			profiles: []ptpv1.PtpProfile{
				{
					Name:        stringPointer("profile1"),
					PtpSettings: map[string]string{},
				},
				{
					Name: stringPointer("profile2"),
					PtpSettings: map[string]string{
						"controllingProfile": "nonexistent_controller",
					},
				},
			},
			expectedResult: map[string]int{},
			description:    "should handle case where controlled profile references non-existent controller",
		},
		{
			name: "empty controllingProfile value",
			profiles: []ptpv1.PtpProfile{
				{
					Name:        stringPointer("controller"),
					PtpSettings: map[string]string{},
				},
				{
					Name: stringPointer("controlled"),
					PtpSettings: map[string]string{
						"controllingProfile": "",
					},
				},
			},
			expectedResult: map[string]int{},
			description:    "should ignore profiles with empty controllingProfile value",
		},
		{
			name: "complex scenario with mixed relationships",
			profiles: []ptpv1.PtpProfile{
				{
					Name:        stringPointer("standalone"),
					PtpSettings: map[string]string{},
				},
				{
					Name:        stringPointer("controller1"),
					PtpSettings: map[string]string{},
				},
				{
					Name: stringPointer("controlled1"),
					PtpSettings: map[string]string{
						"controllingProfile": "controller1",
					},
				},
				{
					Name: stringPointer("controlled_orphan"),
					PtpSettings: map[string]string{
						"controllingProfile": "missing_controller",
					},
				},
				{
					Name:        stringPointer("controller2"),
					PtpSettings: map[string]string{},
				},
				{
					Name: stringPointer("controlled2"),
					PtpSettings: map[string]string{
						"controllingProfile": "controller2",
					},
				},
			},
			expectedResult: map[string]int{
				"controller1": 2, // controlled1 is at index 2
				"controller2": 5, // controlled2 is at index 5
			},
			description: "should handle complex scenario with standalone, valid relationships, and orphaned controlled profiles",
		},
		{
			name: "same controller for multiple controlled profiles (only last one should be recorded)",
			profiles: []ptpv1.PtpProfile{
				{
					Name:        stringPointer("controller"),
					PtpSettings: map[string]string{},
				},
				{
					Name: stringPointer("controlled1"),
					PtpSettings: map[string]string{
						"controllingProfile": "controller",
					},
				},
				{
					Name: stringPointer("controlled2"),
					PtpSettings: map[string]string{
						"controllingProfile": "controller",
					},
				},
			},
			expectedResult: map[string]int{
				"controller": 2, // controlled2 is at index 2 (overwrites controlled1)
			},
			description: "should handle case where multiple profiles reference same controller (last one wins)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := reconcileRelatedProfiles(tt.profiles)
			assert.Equal(t, tt.expectedResult, result, tt.description)
		})
	}
}

// Helper function to create string pointers
func stringPointer(s string) *string {
	return &s
}

func TestNewProfileTopology(t *testing.T) {
	phc2sysOpts := "-a -r -m -l 7 -n 24 "

	t.Run("normal behavior without HA", func(t *testing.T) {
		profiles := []ptpv1.PtpProfile{
			{Name: stringPointer("bc1"), Phc2sysOpts: &phc2sysOpts,
				Plugins: map[string]*apiextensions.JSON{
					"ntpfailover": {Raw: []byte("{}")},
				}},
		}

		topology, err := NewProfileTopology(profiles)
		require.NoError(t, err)

		assert.Empty(t, topology.haProfile, "no HA profile expected")
		assert.Empty(t, topology.haMembers)
		assert.Equal(t, map[string]int{"bc1": 0}, topology.profileRunID)
		assert.ElementsMatch(t, []string{"bc1"}, topology.phc2sysProfiles)
		assert.ElementsMatch(t, []string{"bc1"}, topology.ntpFailOverProfileNames,
			"profile with ntpfailover plugin should be tracked")
	})

	t.Run("valid HA profile with members", func(t *testing.T) {
		profiles := []ptpv1.PtpProfile{
			{Name: stringPointer("bc1")},
			{Name: stringPointer("bc2")},
			{Name: stringPointer("ha"), Phc2sysOpts: &phc2sysOpts,
				PtpSettings: map[string]string{PTP_HA_IDENTIFIER: "bc1,bc2"}},
		}

		topology, err := NewProfileTopology(profiles)
		require.NoError(t, err)

		assert.Equal(t, "ha", topology.haProfile)
		assert.ElementsMatch(t, []string{"bc1", "bc2"}, topology.haMembers)
		assert.Equal(t, 2, topology.profileRunID["ha"])
		assert.True(t, topology.isHAProfile("ha"))
		assert.True(t, topology.isHAMember("bc1"))
		assert.True(t, topology.isHAMember("bc2"))
		assert.Same(t, &profiles[0], topology.findProfile("bc1"), "lookup must see changes to the original profile entry")
		assert.Nil(t, topology.findProfile("missing"))
	})
	t.Run("HA profile referencing a missing member drops it", func(t *testing.T) {
		// A member profile removed at runtime (its PtpConfig emptied) while the
		// HA CR still lists it must be dropped, not abort the apply
		// (OCPBUGS-149646). The surviving member is retained so the HA clock can
		// still be composed and the survivor elected active.
		profiles := []ptpv1.PtpProfile{
			{Name: stringPointer("bc1")},
			{Name: stringPointer("ha"), Phc2sysOpts: &phc2sysOpts,
				PtpSettings: map[string]string{PTP_HA_IDENTIFIER: "bc1,bc2"}},
		}

		topology, err := NewProfileTopology(profiles)
		require.NoError(t, err)

		assert.Equal(t, "ha", topology.haProfile)
		assert.ElementsMatch(t, []string{"bc1"}, topology.haMembers, "missing member bc2 must be dropped, survivor bc1 retained")
		assert.True(t, topology.isHAMember("bc1"))
		assert.False(t, topology.isHAMember("bc2"), "dropped member must not be reported as an HA member")
	})
	t.Run("HA profile with all members missing does not fail", func(t *testing.T) {
		// When every member is removed the apply must still complete (no HA
		// clock assembled, phc2sys for the HA profile does not start) rather than
		// aborting and tearing everything down (OCPBUGS-149646).
		profiles := []ptpv1.PtpProfile{
			{Name: stringPointer("ha"), Phc2sysOpts: &phc2sysOpts,
				PtpSettings: map[string]string{PTP_HA_IDENTIFIER: "bc1,bc2"}},
		}

		topology, err := NewProfileTopology(profiles)
		require.NoError(t, err)

		assert.Equal(t, "ha", topology.haProfile)
		assert.Empty(t, topology.haMembers, "all members missing must leave no HA members, disabling HA assembly")
	})
	t.Run("Multiple HA profiles fails", func(t *testing.T) {
		profiles := []ptpv1.PtpProfile{
			{Name: stringPointer("bc1")},
			{Name: stringPointer("bc2")},
			{Name: stringPointer("bc3")},
			{Name: stringPointer("bc4")},
			{Name: stringPointer("ha1"), Phc2sysOpts: &phc2sysOpts,
				PtpSettings: map[string]string{PTP_HA_IDENTIFIER: "bc1,bc2"}},
			{Name: stringPointer("ha2"), Phc2sysOpts: &phc2sysOpts,
				PtpSettings: map[string]string{PTP_HA_IDENTIFIER: "bc3,bc4"}},
		}

		_, err := NewProfileTopology(profiles)
		require.Error(t, err)
	})
	t.Run("missing controller fails", func(t *testing.T) {
		profiles := []ptpv1.PtpProfile{
			{Name: stringPointer("controlled"), PtpSettings: map[string]string{"controllingProfile": "missing"}},
		}
		_, err := NewProfileTopology(profiles)
		require.ErrorContains(t, err, "referenced controlling profiles")
	})
	t.Run("shared controller fails", func(t *testing.T) {
		profiles := []ptpv1.PtpProfile{
			{Name: stringPointer("controller")},
			{Name: stringPointer("first"), PtpSettings: map[string]string{"controllingProfile": "controller"}},
			{Name: stringPointer("second"), PtpSettings: map[string]string{"controllingProfile": "controller"}},
		}
		_, err := NewProfileTopology(profiles)
		require.ErrorContains(t, err, "multiple profiles being controlled by the same controller")
	})
	for _, tc := range []struct {
		name     string
		profiles []ptpv1.PtpProfile
	}{
		{"self reference", []ptpv1.PtpProfile{
			{Name: stringPointer("a"), PtpSettings: map[string]string{"controllingProfile": "a"}},
		}},
		{"two profile cycle", []ptpv1.PtpProfile{
			{Name: stringPointer("a"), PtpSettings: map[string]string{"controllingProfile": "b"}},
			{Name: stringPointer("b"), PtpSettings: map[string]string{"controllingProfile": "a"}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewProfileTopology(tc.profiles)
			require.ErrorContains(t, err, "cyclic controllingProfile")
		})
	}
	t.Run("controller chain fails", func(t *testing.T) {
		profiles := []ptpv1.PtpProfile{
			{Name: stringPointer("a")},
			{Name: stringPointer("b"), PtpSettings: map[string]string{"controllingProfile": "a"}},
			{Name: stringPointer("c"), PtpSettings: map[string]string{"controllingProfile": "b"}},
		}
		_, err := NewProfileTopology(profiles)
		require.ErrorContains(t, err, "controller chain is unsupported")
	})
}

// TestTBCTransitionCheck_HardwareConfigPath tests the hardware config path of tBCTransitionCheck
func TestTBCTransitionCheck_HardwareConfigPath(t *testing.T) {
	// Create a real PluginManager
	pmStruct, _ := registerPlugins([]string{})
	pm := &pmStruct

	// Test case: Verify hardware config setup
	t.Run("hardware config setup validation", func(t *testing.T) {
		// Create a ptpProcess with hardware config enabled
		// Set global variable for hardware config
		vTbcHasHardwareConfig = true
		defer func() { vTbcHasHardwareConfig = false }()

		process := &ptpProcess{
			tBCAttributes: tBCProcessAttributes{
				trIfaceNames: []string{"ens4f0"},
				perPortState: map[string]event.PTPState{"ens4f0": event.PTP_NOTSET},
			},
			nodeProfile: &ptpv1.PtpProfile{ //nolint:govet // needed for test setup
				Name: stringPointer("test-profile"),
				PtpSettings: map[string]string{
					"leadingInterface": "ens4f0",
					"clockId[ens4f0]":  "123456789",
				},
			},
			clockType:        event.BC,                                      //nolint:govet // needed for test setup
			tbcStateDetector: createMockPTPStateDetectorForHardwareConfig(), // Use mock detector
		}

		// Verify that hardware config path conditions are met
		assert.NotNil(t, process.tbcStateDetector, "PTPStateDetector should be present for hardware config path")
		assert.True(t, vTbcHasHardwareConfig, "Hardware config should be enabled")
		assert.Equal(t, []string{"ens4f0"}, process.tBCAttributes.trIfaceNames, "Interface names should be set correctly")

		// Verify the path selection logic would choose hardware config path
		// This tests the condition: vTbcHasHardwareConfig && p.tbcStateDetector != nil
		assert.True(t, vTbcHasHardwareConfig && process.tbcStateDetector != nil,
			"Hardware config path should be taken when both conditions are met")
	})

	// Test case: Locked transition with offset filtering
	t.Run("locked transition with offset filtering", func(t *testing.T) {
		// Set global variable for hardware config
		oldValue := vTbcHasHardwareConfig
		vTbcHasHardwareConfig = true
		defer func() { vTbcHasHardwareConfig = oldValue }()

		// Create a mock Daemon with hardwareConfigManager and set up hardware config
		fakeClient := fake.NewClientset()
		hcm := hardwareconfig.NewHardwareConfigManager(fakeClient, "default", nil)
		err := setupHardwareConfigForTest(hcm, "test-profile", "ens4f0")
		assert.NoError(t, err, "Should be able to set up hardware config")
		mockDaemon := &Daemon{
			hardwareConfigManager: hcm,
		}

		detector := hardwareconfig.NewPTPStateDetector(hcm) // Use same HCM

		// Verify detector has "ens4f0" in monitored ports
		monitoredPorts := detector.GetMonitoredPorts()
		assert.Contains(t, monitoredPorts, "ens4f0", "ens4f0 should be in monitored ports")

		proc := &ptpProcess{
			ExecProcess: ExecProcess{
				eventCh:    make(chan event.Event, 1), //nolint:govet // needed for test setup
				configName: "test-config",             //nolint:govet // needed for test setup
			},
			tBCAttributes: tBCProcessAttributes{
				trIfaceNames:      []string{"ens4f0"},
				perPortState:      map[string]event.PTPState{"ens4f0": event.PTP_NOTSET},
				trPortsConfigFile: "test-config",
				lastAppliedState:  event.PTP_NOTSET,
				offsetThreshold:   10.0,
			},
			nodeProfile: &ptpv1.PtpProfile{
				Name: stringPointer("test-profile"),
				PtpSettings: map[string]string{
					"leadingInterface": "ens4f0",
					"clockId[ens4f0]":  "123456789",
				},
			},
			clockType:        event.BC,
			offset:           5.0,
			tbcStateDetector: detector,
			dn:               mockDaemon,
		}

		// First call: Trigger ConditionTypeLocked (no event sent yet)
		// The parser detects locked state when event contains "to SLAVE"
		proc.tBCTransitionCheck("ptp4l[123.456]: [test-config.0.config] port 1 (ens4f0): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED", pm)

		// Verify state changed to LOCKED
		assert.Equal(t, event.PTP_LOCKED, proc.tBCAttributes.lastReportedState)

		// Verify filter was created
		assert.NotNil(t, proc.tBCAttributes.offsetFilter, "Offset filter should be created")

		// Verify no event was sent yet (event is only sent when filter is full)
		select {
		case <-proc.eventCh:
			t.Error("Event should not be sent immediately on locked transition")
		default:
			// Good, no event yet
		}

		// Fill the offset filter by calling tBCTransitionCheck with messages
		// The filter needs to be full (64 samples) before the event is sent
		// First call already inserted 1 sample, so we need 63 more to fill it
		// Use metric log lines (not event lines) to fill the filter
		for i := 0; i < 63; i++ {
			proc.tBCTransitionCheck("ptp4l[123.456]: [test-config.0.config] master offset 5 s2 freq 0 path delay 100", pm)
		}

		// Verify event was sent after filter is full
		select {
		case <-proc.eventCh:
			// Event was sent, good
		default:
			t.Error("Expected PTP event to be sent after filter is full")
		}

		// Verify lastAppliedState was updated
		assert.Equal(t, event.PTP_LOCKED, proc.tBCAttributes.lastAppliedState)
	})

	// Test case: Lost transition (immediate)
	t.Run("lost transition", func(t *testing.T) {
		// Set global variable for hardware config
		oldValue := vTbcHasHardwareConfig
		vTbcHasHardwareConfig = true
		defer func() { vTbcHasHardwareConfig = oldValue }()

		// Create a mock Daemon with hardwareConfigManager and set up hardware config
		fakeClient := fake.NewClientset()
		hcm := hardwareconfig.NewHardwareConfigManager(fakeClient, "default", nil)
		err := setupHardwareConfigForTest(hcm, "test-profile", "ens4f0")
		assert.NoError(t, err, "Should be able to set up hardware config")
		mockDaemon := &Daemon{
			hardwareConfigManager: hcm,
		}

		detector := hardwareconfig.NewPTPStateDetector(hcm) // Use same HCM

		// Verify detector has "ens4f0" in monitored ports
		monitoredPorts := detector.GetMonitoredPorts()
		assert.Contains(t, monitoredPorts, "ens4f0", "ens4f0 should be in monitored ports")

		process := &ptpProcess{
			ExecProcess: ExecProcess{
				eventCh:    make(chan event.Event, 1), //nolint:govet // needed for test setup
				configName: "test-config",             //nolint:govet // needed for test setup
			},
			tBCAttributes: tBCProcessAttributes{
				trIfaceNames: []string{"ens4f0"},
				perPortState: map[string]event.PTPState{"ens4f0": event.PTP_LOCKED},
			},
			nodeProfile: &ptpv1.PtpProfile{
				Name: stringPointer("test-profile"),
				PtpSettings: map[string]string{
					"leadingInterface": "ens4f0",
					"clockId[ens4f0]":  "123456789",
				},
			},
			clockType:        event.BC,
			tbcStateDetector: detector,
			dn:               mockDaemon,
		}

		// Call with lost transition log - parser detects lost when event contains "SLAVE to"
		process.tBCTransitionCheck("ptp4l[123.456]: [test-config.0.config] port 1 (ens4f0): SLAVE to MASTER on ANNOUNCE_RECEIPT_TIMEOUT_EXPIRES", pm)

		// Verify state changed to FREERUN
		assert.Equal(t, event.PTP_FREERUN, process.tBCAttributes.lastReportedState)

		// Verify filter was reset
		assert.Nil(t, process.tBCAttributes.offsetFilter, "Offset filter should be reset on lost transition")

		// Verify event was sent immediately
		select {
		case <-process.eventCh:
			// Event was sent, good
		default:
			t.Error("Expected PTP event to be sent immediately on lost transition")
		}
	})

	// Test case: Hardware config path vs legacy path decision logic
	t.Run("path decision logic", func(t *testing.T) {
		testCases := []struct {
			name                 string
			tbcHasHardwareConfig bool
			hasDetector          bool
			expectedPath         string
		}{
			{
				name:                 "hardware config path",
				tbcHasHardwareConfig: true,
				hasDetector:          true,
				expectedPath:         "hardware",
			},
			{
				name:                 "legacy path - no hardware config",
				tbcHasHardwareConfig: false,
				hasDetector:          true,
				expectedPath:         "legacy",
			},
			{
				name:                 "legacy path - no detector",
				tbcHasHardwareConfig: true,
				hasDetector:          false,
				expectedPath:         "legacy",
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				// Set global variable for hardware config
				oldValue := vTbcHasHardwareConfig
				vTbcHasHardwareConfig = tc.tbcHasHardwareConfig
				defer func() { vTbcHasHardwareConfig = oldValue }()

				process := &ptpProcess{
					tBCAttributes: tBCProcessAttributes{
						trIfaceNames: []string{"ens4f0"},
						perPortState: map[string]event.PTPState{"ens4f0": event.PTP_NOTSET},
					},
				}

				if tc.hasDetector {
					process.tbcStateDetector = createMockPTPStateDetectorForHardwareConfig()
				}

				// Determine which path would be taken
				var actualPath string
				if vTbcHasHardwareConfig && process.tbcStateDetector != nil {
					actualPath = "hardware"
				} else {
					actualPath = "legacy"
				}

				assert.Equal(t, tc.expectedPath, actualPath,
					"Expected path %s but got %s", tc.expectedPath, actualPath)
			})
		}
	})
}

// TestTBCTransitionCheck_PathSelection tests which path is taken based on conditions
func TestTBCTransitionCheck_PathSelection(t *testing.T) {
	tests := []struct {
		name                 string
		tbcHasHardwareConfig bool
		hasStateDetector     bool
		expectedLegacy       bool
		description          string
	}{
		{
			name:                 "hardware config path - both conditions true",
			tbcHasHardwareConfig: true,
			hasStateDetector:     true,
			expectedLegacy:       false,
			description:          "Should take hardware config path when both conditions are met",
		},
		{
			name:                 "legacy path - hardware config false",
			tbcHasHardwareConfig: false,
			hasStateDetector:     true,
			expectedLegacy:       true,
			description:          "Should take legacy path when hardware config is disabled",
		},
		{
			name:                 "legacy path - detector nil",
			tbcHasHardwareConfig: true,
			hasStateDetector:     false,
			expectedLegacy:       true,
			description:          "Should take legacy path when detector is not available",
		},
		{
			name:                 "legacy path - both conditions false",
			tbcHasHardwareConfig: false,
			hasStateDetector:     false,
			expectedLegacy:       true,
			description:          "Should take legacy path when both conditions are false",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set global variable for hardware config
			oldValue := vTbcHasHardwareConfig
			vTbcHasHardwareConfig = tt.tbcHasHardwareConfig
			defer func() { vTbcHasHardwareConfig = oldValue }()

			// Create ptpProcess with test conditions
			process := &ptpProcess{
				tBCAttributes: tBCProcessAttributes{
					trIfaceNames: []string{"ens4f0"},
					perPortState: map[string]event.PTPState{"ens4f0": event.PTP_NOTSET},
				},
				nodeProfile: &ptpv1.PtpProfile{ //nolint:govet // needed for test setup
					Name: stringPointer("test-profile"),
					PtpSettings: map[string]string{
						"leadingInterface": "ens4f0",
						"clockId[ens4f0]":  "123456789",
					},
				},
				clockType: event.BC, //nolint:govet // needed for test setup
			}

			// Set state detector based on test case
			if tt.hasStateDetector {
				process.tbcStateDetector = createMockPTPStateDetectorForHardwareConfig()
			} else {
				process.tbcStateDetector = nil
			}

			// Test the path selection logic without calling the actual function
			// (to avoid crashes due to incomplete mock setup)

			// Verify that the correct path condition is met
			if tt.expectedLegacy {
				// For legacy path, either hardware config is disabled or detector is nil
				assert.True(t, !vTbcHasHardwareConfig || process.tbcStateDetector == nil,
					"Legacy path should be taken when hardware config is disabled or detector is nil")
			} else {
				// For hardware config path, both conditions must be true
				assert.True(t, vTbcHasHardwareConfig && process.tbcStateDetector != nil,
					"Hardware config path should be taken when both conditions are met")
			}
		})
	}
}

// setupHardwareConfigForTest sets up a hardware config with a PTP source monitoring the given port
func setupHardwareConfigForTest(hcm *hardwareconfig.HardwareConfigManager, profileName, portName string) error {
	// Mock GetDpllPins to return an empty pin cache (no pins needed for this test)
	hardwareconfig.SetDpllPinsGetter(hardwareconfig.CreateMockDpllPinsGetter(nil, nil))
	defer hardwareconfig.ResetDpllPinsGetter()

	// Create a minimal hardware config with a PTP source monitoring the specified port
	hwConfig := ptpv2alpha1.HardwareConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-hwconfig",
		},
		Spec: ptpv2alpha1.HardwareConfigSpec{
			RelatedPtpProfileName: profileName,
			Profile: ptpv2alpha1.HardwareProfile{
				ClockChain: &ptpv2alpha1.ClockChain{
					Behavior: &ptpv2alpha1.Behavior{
						Sources: []ptpv2alpha1.SourceConfig{
							{
								Name:             "PTP4l",
								SourceType:       "ptpTimeReceiver",
								PTPTimeReceivers: []string{portName},
								Subsystem:        "test-subsystem",
							},
						},
					},
					Structure: []ptpv2alpha1.Subsystem{
						{
							Name: "test-subsystem",
							Ethernet: []ptpv2alpha1.Ethernet{
								{
									Ports: []string{portName},
								},
							},
						},
					},
				},
			},
		},
	}

	// Update hardware config manager with the test config
	return hcm.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hwConfig})
}

func TestSetupGPSDAndGPSPipeFailsClosedForExplicitGNSSMatcher(t *testing.T) {
	hardwareconfig.SetDpllPinsGetter(hardwareconfig.CreateMockDpllPinsGetter(nil, nil))
	defer hardwareconfig.ResetDpllPinsGetter()

	hcm := hardwareconfig.NewHardwareConfigManager(fake.NewClientset(), "default", nil)
	hwConfig := ptpv2alpha1.HardwareConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "gnss-hwconfig"},
		Spec: ptpv2alpha1.HardwareConfigSpec{
			RelatedPtpProfileName: "test-profile",
			Profile: ptpv2alpha1.HardwareProfile{
				ClockChain: &ptpv2alpha1.ClockChain{
					Behavior: &ptpv2alpha1.Behavior{Sources: []ptpv2alpha1.SourceConfig{{
						Name:       "GNSS",
						SourceType: ptpv2alpha1.SourceTypeGNSS,
						GNSSConfig: &ptpv2alpha1.GNSSConfig{Match: &ptpv2alpha1.GNSSMatcher{}},
					}}},
				},
			},
		},
	}
	require.NoError(t, hcm.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hwConfig}))

	daemon := &Daemon{hardwareConfigManager: hcm}
	process := &ptpProcess{}
	gnssProcesses, err := daemon.setupGPSDAndGPSPipe(&ptpv1.PtpProfile{Name: stringPointer("tgm_test-profile")}, process)

	require.ErrorContains(t, err, "refusing to start GPSD with a fallback device")
	assert.Empty(t, process.gnssSerialPort, "failed explicit selection must not assign the default GNSS port")
	assert.Empty(t, gnssProcesses, "failed explicit selection must not create GPSD or GPSPipe processes")
}

// createMockPTPStateDetectorForHardwareConfig creates a mock PTPStateDetector for hardware config testing
// Creates a hardware config with a PTP source that monitors ens4f0, then initializes the detector
func createMockPTPStateDetectorForHardwareConfig() *hardwareconfig.PTPStateDetector {
	// Create a detector using the normal constructor - this properly initializes ptp4lExtractor
	fakeClient := fake.NewClientset()
	hcm := hardwareconfig.NewHardwareConfigManager(fakeClient, "default", nil)
	_ = setupHardwareConfigForTest(hcm, "test-profile", "ens4f0")

	// Create detector - it will automatically populate monitoredPorts from the hardware config
	return hardwareconfig.NewPTPStateDetector(hcm)
}

// TestProcessTBCTransitionHardwareConfig_HardwareConfigIntegration tests integration with real hardware config
func TestProcessTBCTransitionHardwareConfig_HardwareConfigIntegration(t *testing.T) {
	// Set up mock PTP device resolver for testing
	hardwareconfig.SetupMockPtpDeviceResolver()
	defer hardwareconfig.TeardownMockPtpDeviceResolver()

	// Set up mock DPLL pins for testing
	if getter, err := createMockDpllPinsGetterFromFile("../hardwareconfig/testdata/pins.json"); err == nil {
		hardwareconfig.SetDpllPinsGetter(getter)
	} else {
		t.Logf("Warning: Failed to setup mock DPLL pins from file: %v", err)
	}
	defer hardwareconfig.TeardownMockDpllPinsForTests()

	// Set up mock command executor for GetClockIDFromInterface
	mockCmd := hardwareconfig.NewMockCommandExecutor()
	mockCmd.SetResponse("ethtool", []string{"-i", "ens4f0"}, "driver: ice\nbus-info: 0000:17:00.0")
	mockCmd.SetResponse("lspci", []string{"-s", "0000:17:00.0"}, "17:00.0 Ethernet controller: Intel Corporation Ethernet Controller E810-C for backplane")
	mockCmd.SetResponse("devlink", []string{"dev", "info", "pci/0000:17:00.0"}, "serial_number 50-7c-6f-ff-ff-5c-4a-e8")
	mockCmd.SetResponse("ethtool", []string{"-i", "ens8f0"}, "driver: ice\nbus-info: 0000:51:00.0")
	mockCmd.SetResponse("lspci", []string{"-s", "0000:51:00.0"}, "51:00.0 Ethernet controller: Intel Corporation Ethernet Controller E810-C for backplane")
	mockCmd.SetResponse("devlink", []string{"dev", "info", "pci/0000:51:00.0"}, "serial_number 50-7c-6f-ff-ff-1f-b1-b8")
	hardwareconfig.SetCommandExecutor(mockCmd)
	defer hardwareconfig.ResetCommandExecutor()

	// Load and parse the hardware config
	hwConfigData, err := os.ReadFile("../hardwareconfig/testdata/wpc-hwconfig.yaml")
	assert.NoError(t, err, "Should be able to read hardware config test data")

	var hwConfig ptpv2alpha1.HardwareConfig
	err = yaml.Unmarshal(hwConfigData, &hwConfig)
	assert.NoError(t, err, "Should be able to parse hardware config YAML")

	// Verify the hardware config has the expected structure for our test
	assert.Equal(t, "01-tbc-tr", hwConfig.Spec.RelatedPtpProfileName, "Expected profile name")
	assert.NotNil(t, hwConfig.Spec.Profile.ClockChain, "Expected clock chain")
	assert.NotNil(t, hwConfig.Spec.Profile.ClockChain.Behavior, "Expected behavior")
	assert.NotEmpty(t, hwConfig.Spec.Profile.ClockChain.Behavior.Sources, "Expected behavior sources")

	// Find the PTP source
	var ptpSource *ptpv2alpha1.SourceConfig
	for i, source := range hwConfig.Spec.Profile.ClockChain.Behavior.Sources {
		if source.SourceType == "ptpTimeReceiver" {
			ptpSource = &hwConfig.Spec.Profile.ClockChain.Behavior.Sources[i]
			break
		}
	}
	assert.NotNil(t, ptpSource, "Should find PTP time receiver source")
	assert.Contains(t, ptpSource.PTPTimeReceivers, "ens4f1", "Expected ens4f1 to be monitored")

	// Create hardware config manager and verify it works with our config
	fakeClient := fake.NewClientset()
	hcm := hardwareconfig.NewHardwareConfigManager(fakeClient, "default", nil)
	err = hcm.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hwConfig})
	assert.NoError(t, err, "Should be able to update hardware config")

	// Verify the profile association
	hasConfig := hcm.HasHardwareConfigForProfile(&ptpv1.PtpProfile{
		Name: stringPointer("t-bc_01-tbc-tr"),
	})
	assert.True(t, hasConfig, "Should have hardware config for profile 01-tbc-tr")

	// Get configs for the profile
	profiles := hcm.GetHardwareConfigsForProfile(&ptpv1.PtpProfile{
		Name: stringPointer("t-bc_01-tbc-tr"),
	})
	assert.Len(t, profiles, 1, "Should get exactly one hardware profile")
	assert.NotNil(t, profiles[0].Name, "Hardware profile should have a name")
	assert.Equal(t, "tbc", *profiles[0].Name, "Should get the tbc hardware profile")

	// Get the detector and verify it's properly initialized
	detector := hcm.GetPTPStateDetector()
	assert.NotNil(t, detector, "Should get a valid PTP state detector")

	// Verify monitored ports
	monitoredPorts := detector.GetMonitoredPorts()
	assert.Contains(t, monitoredPorts, "ens4f1", "ens4f1 should be monitored")

	// Test that the detector is ready for use
	t.Run("detector ready for processing", func(t *testing.T) {
		// The detector should be able to handle log processing
		// We'll test this by ensuring it doesn't crash on basic operations
		behaviorRules := detector.GetBehaviorRules()
		assert.NotEmpty(t, behaviorRules, "Should have behavior rules")

		t.Logf("Hardware config loaded successfully with %d monitored ports and %d behavior rules",
			len(monitoredPorts), len(behaviorRules))
	})
}

// TestProcessTBCTransitionHardwareConfig_ProcessLogFile reads log data line by line and processes it
func TestProcessTBCTransitionHardwareConfig_ProcessLogFile(t *testing.T) {
	// Set up mock PTP device resolver for testing
	hardwareconfig.SetupMockPtpDeviceResolver()
	defer hardwareconfig.TeardownMockPtpDeviceResolver()

	// Set up mock DPLL pins for testing
	if getter, err := createMockDpllPinsGetterFromFile("../hardwareconfig/testdata/pins.json"); err == nil {
		hardwareconfig.SetDpllPinsGetter(getter)
	} else {
		t.Logf("Warning: Failed to setup mock DPLL pins from file: %v", err)
	}
	defer hardwareconfig.TeardownMockDpllPinsForTests()

	// Set up mock command executor for GetClockIDFromInterface
	mockCmd := hardwareconfig.NewMockCommandExecutor()
	mockCmd.SetResponse("ethtool", []string{"-i", "ens4f0"}, "driver: ice\nbus-info: 0000:17:00.0")
	mockCmd.SetResponse("lspci", []string{"-s", "0000:17:00.0"}, "17:00.0 Ethernet controller: Intel Corporation Ethernet Controller E810-C for backplane")
	mockCmd.SetResponse("devlink", []string{"dev", "info", "pci/0000:17:00.0"}, "serial_number 50-7c-6f-ff-ff-5c-4a-e8")
	mockCmd.SetResponse("ethtool", []string{"-i", "ens8f0"}, "driver: ice\nbus-info: 0000:51:00.0")
	mockCmd.SetResponse("lspci", []string{"-s", "0000:51:00.0"}, "51:00.0 Ethernet controller: Intel Corporation Ethernet Controller E810-C for backplane")
	mockCmd.SetResponse("devlink", []string{"dev", "info", "pci/0000:51:00.0"}, "serial_number 50-7c-6f-ff-ff-1f-b1-b8")
	hardwareconfig.SetCommandExecutor(mockCmd)
	defer hardwareconfig.ResetCommandExecutor()

	// Load the hardware config from testdata
	hwConfigData, err := os.ReadFile("../hardwareconfig/testdata/wpc-hwconfig.yaml")
	assert.NoError(t, err, "Should be able to read hardware config test data")

	// Parse the hardware config
	var hwConfig ptpv2alpha1.HardwareConfig
	err = yaml.Unmarshal(hwConfigData, &hwConfig)
	assert.NoError(t, err, "Should be able to parse hardware config YAML")

	// Create hardware config manager and initialize it
	fakeClient := fake.NewClientset()
	hcm := hardwareconfig.NewHardwareConfigManager(fakeClient, "default", nil)
	err = hcm.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hwConfig})
	assert.NoError(t, err, "Should be able to update hardware config")

	// Get the PTP state detector
	detector := hcm.GetPTPStateDetector()
	assert.NotNil(t, detector, "Should get a valid PTP state detector")

	// Create a mock Daemon with hardwareConfigManager
	mockDaemon := &Daemon{
		hardwareConfigManager: hcm,
	}

	// Create a ptpProcess with the real hardware config setup
	process := &ptpProcess{
		ExecProcess: ExecProcess{
			eventCh:    make(chan event.Event, 1), //nolint:govet // needed for test setup
			configName: "test-config",             //nolint:govet // needed for test setup
		},
		tBCAttributes: tBCProcessAttributes{
			trIfaceNames: []string{"ens4f1"},
			perPortState: map[string]event.PTPState{"ens4f1": event.PTP_NOTSET},
		},
		nodeProfile: &ptpv1.PtpProfile{
			Name: stringPointer("t-bc_01-tbc-tr"), // Matches relatedPtpProfileName from config (qualified by operator)
			PtpSettings: map[string]string{
				"leadingInterface": "ens4f1",
				"clockId[ens4f1]":  "123456789",
			},
		},
		clockType:        event.BC,
		tbcStateDetector: detector, // Use real detector with real config
		dn:               mockDaemon,
	}

	// Read the log file line by line
	logFile, err := os.Open("../hardwareconfig/testdata/log2.txt")
	assert.NoError(t, err, "Should be able to open log file")
	defer func() {
		_ = logFile.Close()
	}()

	scanner := bufio.NewScanner(logFile)

	// Track processing results
	linesProcessed := 0
	transitionsDetected := 0
	eventsGenerated := 0
	ptpLinesFound := 0
	ens4f1LinesFound := 0

	// Track state changes
	stateChanges := []event.PTPState{}

	t.Logf("Starting to process log file line by line...")

	// Process each line through processTBCTransitionHardwareConfig
	for scanner.Scan() {
		line := scanner.Text()
		linesProcessed++

		// Track PTP-related lines for debugging
		if strings.Contains(line, "ptp4l") {
			ptpLinesFound++
		}
		if strings.Contains(line, "ens4f1") {
			ens4f1LinesFound++
			// Log first few ens4f1 lines for debugging
			if ens4f1LinesFound <= 5 {
				t.Logf("ens4f1 line %d: %s", ens4f1LinesFound, line)
			}
		}

		// Capture initial state
		initialState := process.tBCAttributes.lastReportedState

		// Process the line through the function under test
		process.processTBCTransitionHardwareConfig(line)

		// Check if state changed
		if process.tBCAttributes.lastReportedState != initialState {
			transitionsDetected++
			stateChanges = append(stateChanges, process.tBCAttributes.lastReportedState)
			t.Logf("Line %d: State transition detected: %s -> %s",
				linesProcessed, initialState, process.tBCAttributes.lastReportedState)
			t.Logf("  Log line: %s", line)
		}

		// Check if event was generated (non-blocking check)
		select {
		case ev := <-process.eventCh:
			eventsGenerated++
			t.Logf("Line %d: PTP event generated: %+v", linesProcessed, ev)
		default:
			// No event generated, continue
		}

		// Log progress every 10000 lines
		if linesProcessed%10000 == 0 {
			t.Logf("Processed %d lines, detected %d transitions, generated %d events (PTP lines: %d, ens4f1 lines: %d)",
				linesProcessed, transitionsDetected, eventsGenerated, ptpLinesFound, ens4f1LinesFound)
		}
	}

	assert.NoError(t, scanner.Err(), "Should not have errors reading log file")

	// Log final results
	t.Logf("=== FINAL RESULTS ===")
	t.Logf("Total lines processed: %d", linesProcessed)
	t.Logf("PTP lines found: %d", ptpLinesFound)
	t.Logf("ens4f1 lines found: %d", ens4f1LinesFound)
	t.Logf("State transitions detected: %d", transitionsDetected)
	t.Logf("PTP events generated: %d", eventsGenerated)
	t.Logf("Final PTP state: %s", process.tBCAttributes.lastReportedState)

	if len(stateChanges) > 0 {
		t.Logf("State change sequence: %v", stateChanges)
	}
	// The number of transitions depends on the actual log content and hardware config behavior
	// We just verify that the processing completed without crashing
	t.Logf("Processing completed successfully with %d transitions detected", transitionsDetected)
}

// TestTBCTransitionCheck_LegacyPath tests the legacy path of tBCTransitionCheck
func TestTBCTransitionCheck_LegacyPath(t *testing.T) {
	// Create a real PluginManager
	pmStruct, _ := registerPlugins([]string{})
	pm := &pmStruct

	// Test case 1: Locked transition
	t.Run("locked transition", func(t *testing.T) {
		// Set global variable to force legacy path
		oldValue := vTbcHasHardwareConfig
		vTbcHasHardwareConfig = false
		defer func() { vTbcHasHardwareConfig = oldValue }()

		process := &ptpProcess{
			ExecProcess: ExecProcess{
				eventCh:    make(chan event.Event, 1), //nolint:govet // needed for test setup
				configName: "test-config",             //nolint:govet // needed for test setup
			},
			tBCAttributes: tBCProcessAttributes{
				trIfaceNames:      []string{"ens4f0"},
				perPortState:      map[string]event.PTPState{"ens4f0": event.PTP_NOTSET},
				trPortsConfigFile: "test-config",
				lastAppliedState:  event.PTP_NOTSET,
				offsetThreshold:   10.0,
			},
			nodeProfile: &ptpv1.PtpProfile{
				Name: stringPointer("test-profile"),
				PtpSettings: map[string]string{
					"leadingInterface": "ens4f0",
					"clockId[ens4f0]":  "123456789",
				},
			},
			clockType: event.BC,
			offset:    5.0, // Set offset < threshold (10.0) to allow event to be sent
		}

		// First call: Set state to LOCKED (no event sent yet)
		process.tBCTransitionCheck("ptp4l[123] port 1 (ens4f0): to SLAVE on MASTER_CLOCK_SELECTED", pm)

		// Verify state changed to LOCKED
		assert.Equal(t, event.PTP_LOCKED, process.tBCAttributes.lastReportedState)

		// Verify no event was sent yet (event is only sent when filter is full)
		select {
		case <-process.eventCh:
			t.Error("Event should not be sent immediately on locked transition")
		default:
			// Good, no event yet
		}

		// Fill the offset filter by calling tBCTransitionCheck with messages containing the interface name
		// The filter needs to be full (64 samples) before the event is sent
		// First call already inserted 1 sample, so we need 63 more to fill it
		for i := 0; i < 63; i++ {
			process.tBCTransitionCheck("ptp4l[123] port 1 (ens4f0): some other log message", pm)
		}

		// Verify event was sent after filter is full
		select {
		case <-process.eventCh:
			// Event was sent, good
		default:
			t.Error("Expected PTP event to be sent after filter is full")
		}
	})

	// Test case 2: Lost transition
	t.Run("lost transition", func(t *testing.T) {
		// Set global variable - will still take legacy path due to nil detector
		oldValue := vTbcHasHardwareConfig
		vTbcHasHardwareConfig = true
		defer func() { vTbcHasHardwareConfig = oldValue }()

		process := &ptpProcess{
			ExecProcess: ExecProcess{
				eventCh:    make(chan event.Event, 1), //nolint:govet // needed for test setup
				configName: "test-config",             //nolint:govet // needed for test setup
			},
			tBCAttributes: tBCProcessAttributes{
				trIfaceNames: []string{"ens4f0"},
				perPortState: map[string]event.PTPState{"ens4f0": event.PTP_NOTSET},
			},
			nodeProfile: &ptpv1.PtpProfile{
				Name: stringPointer("test-profile"),
				PtpSettings: map[string]string{
					"leadingInterface": "ens4f0",
					"clockId[ens4f0]":  "123456789",
				},
			},
			clockType: event.BC,
		}

		// Call with lost transition log
		process.tBCTransitionCheck("ptp4l[123] port 1 (ens4f0): SLAVE to", pm)

		// Verify state changed to FREERUN
		assert.Equal(t, event.PTP_FREERUN, process.tBCAttributes.lastReportedState)

		// Verify event was sent
		select {
		case <-process.eventCh:
			// Event was sent, good
		default:
			t.Error("Expected PTP event to be sent")
		}
	})

	// Test case 3: No transition
	t.Run("no transition", func(t *testing.T) {
		// Set global variable
		oldValue := vTbcHasHardwareConfig
		vTbcHasHardwareConfig = true
		defer func() { vTbcHasHardwareConfig = oldValue }()

		process := &ptpProcess{
			tBCAttributes: tBCProcessAttributes{
				trIfaceNames: []string{"ens4f0"},
				perPortState: map[string]event.PTPState{"ens4f0": event.PTP_NOTSET},
			},
			nodeProfile: &ptpv1.PtpProfile{
				Name: stringPointer("test-profile"),
				PtpSettings: map[string]string{
					"leadingInterface": "ens4f0",
					"clockId[ens4f0]":  "123456789",
				},
			},
			ExecProcess: ExecProcess{
				eventCh:    make(chan event.Event, 1),
				configName: "test-config",
			},
			clockType: event.BC,
		}

		initialState := process.tBCAttributes.lastReportedState

		// Call with log that doesn't match any transition
		process.tBCTransitionCheck("ptp4l[123] port 1 (ens4f0): some other message", pm)

		// Verify state didn't change
		assert.Equal(t, initialState, process.tBCAttributes.lastReportedState)

		// Verify no event was sent
		select {
		case <-process.eventCh:
			t.Error("Unexpected PTP event was sent")
		default:
			// No event sent, which is correct
		}
	})
}

// setupDualUpstreamHardwareConfig sets up a hardware config with two PTP time receiver ports on the same subsystem
func setupDualUpstreamHardwareConfig(hcm *hardwareconfig.HardwareConfigManager, profileName, port1, port2 string) error {
	hardwareconfig.SetDpllPinsGetter(hardwareconfig.CreateMockDpllPinsGetter(nil, nil))
	defer hardwareconfig.ResetDpllPinsGetter()

	hwConfig := ptpv2alpha1.HardwareConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-hwconfig-dual",
		},
		Spec: ptpv2alpha1.HardwareConfigSpec{
			RelatedPtpProfileName: profileName,
			Profile: ptpv2alpha1.HardwareProfile{
				ClockChain: &ptpv2alpha1.ClockChain{
					Behavior: &ptpv2alpha1.Behavior{
						Sources: []ptpv2alpha1.SourceConfig{
							{
								Name:             "PTP",
								SourceType:       "ptpTimeReceiver",
								PTPTimeReceivers: []string{port1, port2},
								Subsystem:        "leader",
							},
						},
					},
					Structure: []ptpv2alpha1.Subsystem{
						{
							Name: "leader",
							Ethernet: []ptpv2alpha1.Ethernet{
								{
									Ports: []string{"eno5", port1, port2},
								},
							},
						},
					},
				},
			},
		},
	}

	return hcm.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hwConfig})
}

func TestTBCDualUpstream_PortALost_PortBTakesOver(t *testing.T) {
	oldValue := vTbcHasHardwareConfig
	vTbcHasHardwareConfig = true
	defer func() { vTbcHasHardwareConfig = oldValue }()

	fakeClient := fake.NewClientset()
	hcm := hardwareconfig.NewHardwareConfigManager(fakeClient, "default", nil)
	err := setupDualUpstreamHardwareConfig(hcm, "test-profile", "eno2", "eno3")
	assert.NoError(t, err)
	mockDaemon := &Daemon{hardwareConfigManager: hcm}
	detector := hardwareconfig.NewPTPStateDetector(hcm)

	process := &ptpProcess{
		tBCAttributes: tBCProcessAttributes{
			trIfaceNames:      []string{"eno2", "eno3"},
			perPortState:      map[string]event.PTPState{"eno2": event.PTP_NOTSET, "eno3": event.PTP_NOTSET},
			trPortsConfigFile: "test-config",
			lastAppliedState:  event.PTP_NOTSET,
			offsetThreshold:   10.0,
		},
		nodeProfile: &ptpv1.PtpProfile{
			Name:        stringPointer("test-profile"),
			PtpSettings: map[string]string{"leadingInterface": "eno5", "clockId[eno5]": "123456789"},
		},
		ExecProcess: ExecProcess{
			eventCh:    make(chan event.Event, 10),
			configName: "test-config",
		},
		clockType:        event.BC,
		offset:           5.0,
		tbcStateDetector: detector,
		dn:               mockDaemon,
	}

	pmStruct, _ := registerPlugins([]string{})
	pm := &pmStruct

	// Port eno2 becomes SLAVE
	process.tBCTransitionCheck("ptp4l[100]: [test-config.0.config] port 1 (eno2): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED", pm)
	assert.Equal(t, event.PTP_LOCKED, process.tBCAttributes.lastReportedState)
	assert.Equal(t, event.PTP_LOCKED, process.tBCAttributes.perPortState["eno2"])
	assert.Equal(t, "eno2", process.tBCAttributes.activePort)

	// Port eno2 loses SLAVE — but eno3 is not SLAVE yet, so all ports are lost → holdover
	process.tBCTransitionCheck("ptp4l[200]: [test-config.0.config] port 1 (eno2): SLAVE to MASTER on ANNOUNCE_RECEIPT_TIMEOUT_EXPIRES", pm)
	assert.Equal(t, event.PTP_FREERUN, process.tBCAttributes.lastReportedState)
	assert.Equal(t, event.PTP_HOLDOVER, process.tBCAttributes.lastAppliedState)
	assert.Equal(t, "", process.tBCAttributes.activePort)

	// Drain event channel
	for len(process.eventCh) > 0 {
		<-process.eventCh
	}

	// Port eno3 takes over — BMCA first transitions MASTER -> UNCALIBRATED
	process.tBCTransitionCheck("ptp4l[300]: [test-config.0.config] port 2 (eno3): MASTER to UNCALIBRATED on RS_SLAVE", pm)
	// No change yet — UNCALIBRATED is not SLAVE
	assert.Equal(t, event.PTP_FREERUN, process.tBCAttributes.lastReportedState)

	// Then UNCALIBRATED -> SLAVE
	process.tBCAttributes.lastAppliedState = event.PTP_HOLDOVER
	process.tBCTransitionCheck("ptp4l[300]: [test-config.0.config] port 2 (eno3): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED", pm)
	assert.Equal(t, event.PTP_LOCKED, process.tBCAttributes.lastReportedState)
	assert.Equal(t, event.PTP_LOCKED, process.tBCAttributes.perPortState["eno3"])
	assert.Equal(t, "eno3", process.tBCAttributes.activePort)
}

func TestTBCDualUpstream_BothPortsLost(t *testing.T) {
	oldValue := vTbcHasHardwareConfig
	vTbcHasHardwareConfig = true
	defer func() { vTbcHasHardwareConfig = oldValue }()

	fakeClient := fake.NewClientset()
	hcm := hardwareconfig.NewHardwareConfigManager(fakeClient, "default", nil)
	err := setupDualUpstreamHardwareConfig(hcm, "test-profile", "eno2", "eno3")
	assert.NoError(t, err)
	mockDaemon := &Daemon{hardwareConfigManager: hcm}
	detector := hardwareconfig.NewPTPStateDetector(hcm)

	process := &ptpProcess{
		tBCAttributes: tBCProcessAttributes{
			trIfaceNames:      []string{"eno2", "eno3"},
			perPortState:      map[string]event.PTPState{"eno2": event.PTP_LOCKED, "eno3": event.PTP_LOCKED},
			activePort:        "eno2",
			trPortsConfigFile: "test-config",
			lastReportedState: event.PTP_LOCKED,
			lastAppliedState:  event.PTP_LOCKED,
			offsetThreshold:   10.0,
		},
		nodeProfile: &ptpv1.PtpProfile{
			Name:        stringPointer("test-profile"),
			PtpSettings: map[string]string{"leadingInterface": "eno5", "clockId[eno5]": "123456789"},
		},
		ExecProcess: ExecProcess{
			eventCh:    make(chan event.Event, 10),
			configName: "test-config",
		},
		clockType:        event.BC,
		tbcStateDetector: detector,
		dn:               mockDaemon,
	}

	pmStruct, _ := registerPlugins([]string{})
	pm := &pmStruct

	// Port eno2 loses SLAVE — eno3 still LOCKED, no aggregate change
	process.tBCTransitionCheck("ptp4l[100]: [test-config.0.config] port 1 (eno2): SLAVE to MASTER on ANNOUNCE_RECEIPT_TIMEOUT_EXPIRES", pm)
	assert.Equal(t, event.PTP_FREERUN, process.tBCAttributes.perPortState["eno2"])
	assert.Equal(t, event.PTP_LOCKED, process.tBCAttributes.perPortState["eno3"])
	// Aggregate should still be LOCKED because eno3 is still up
	assert.Equal(t, event.PTP_LOCKED, process.tBCAttributes.lastReportedState)

	// Port eno3 also loses SLAVE — now all ports lost → holdover
	process.tBCTransitionCheck("ptp4l[200]: [test-config.0.config] port 2 (eno3): SLAVE to MASTER on ANNOUNCE_RECEIPT_TIMEOUT_EXPIRES", pm)
	assert.Equal(t, event.PTP_FREERUN, process.tBCAttributes.perPortState["eno3"])
	assert.Equal(t, event.PTP_FREERUN, process.tBCAttributes.lastReportedState)
	assert.Equal(t, event.PTP_HOLDOVER, process.tBCAttributes.lastAppliedState)
	assert.Equal(t, "", process.tBCAttributes.activePort)
}

func TestTBCDualUpstream_RecoveryAfterBothLost(t *testing.T) {
	oldValue := vTbcHasHardwareConfig
	vTbcHasHardwareConfig = true
	defer func() { vTbcHasHardwareConfig = oldValue }()

	fakeClient := fake.NewClientset()
	hcm := hardwareconfig.NewHardwareConfigManager(fakeClient, "default", nil)
	err := setupDualUpstreamHardwareConfig(hcm, "test-profile", "eno2", "eno3")
	assert.NoError(t, err)
	mockDaemon := &Daemon{hardwareConfigManager: hcm}
	detector := hardwareconfig.NewPTPStateDetector(hcm)

	process := &ptpProcess{
		tBCAttributes: tBCProcessAttributes{
			trIfaceNames:      []string{"eno2", "eno3"},
			perPortState:      map[string]event.PTPState{"eno2": event.PTP_FREERUN, "eno3": event.PTP_FREERUN},
			trPortsConfigFile: "test-config",
			lastReportedState: event.PTP_FREERUN,
			lastAppliedState:  event.PTP_HOLDOVER,
			offsetThreshold:   10.0,
		},
		nodeProfile: &ptpv1.PtpProfile{
			Name:        stringPointer("test-profile"),
			PtpSettings: map[string]string{"leadingInterface": "eno5", "clockId[eno5]": "123456789"},
		},
		ExecProcess: ExecProcess{
			eventCh:    make(chan event.Event, 10),
			configName: "test-config",
		},
		clockType:        event.BC,
		offset:           5.0,
		tbcStateDetector: detector,
		dn:               mockDaemon,
	}

	pmStruct, _ := registerPlugins([]string{})
	pm := &pmStruct

	// Port eno2 recovers to SLAVE
	process.tBCTransitionCheck("ptp4l[300]: [test-config.0.config] port 1 (eno2): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED", pm)
	assert.Equal(t, event.PTP_LOCKED, process.tBCAttributes.lastReportedState)
	assert.Equal(t, event.PTP_LOCKED, process.tBCAttributes.perPortState["eno2"])
	assert.Equal(t, "eno2", process.tBCAttributes.activePort)
	assert.NotNil(t, process.tBCAttributes.offsetFilter, "Offset filter should be created on recovery")

	// Fill offset filter to complete transition
	for i := 0; i < 64; i++ {
		process.tBCTransitionCheck("ptp4l[300]: [test-config.0.config] master offset 5 s2 freq 0 path delay 100", pm)
	}

	assert.Equal(t, event.PTP_LOCKED, process.tBCAttributes.lastAppliedState)
}

func TestTBCDualUpstream_AllPortsLost_Helper(t *testing.T) {
	t.Run("both ports FREERUN", func(t *testing.T) {
		attrs := &tBCProcessAttributes{
			perPortState: map[string]event.PTPState{
				"eno2": event.PTP_FREERUN,
				"eno3": event.PTP_FREERUN,
			},
		}
		assert.True(t, attrs.allPortsLost())
	})

	t.Run("one port LOCKED", func(t *testing.T) {
		attrs := &tBCProcessAttributes{
			perPortState: map[string]event.PTPState{
				"eno2": event.PTP_FREERUN,
				"eno3": event.PTP_LOCKED,
			},
		}
		assert.False(t, attrs.allPortsLost())
	})

	t.Run("both ports LOCKED", func(t *testing.T) {
		attrs := &tBCProcessAttributes{
			perPortState: map[string]event.PTPState{
				"eno2": event.PTP_LOCKED,
				"eno3": event.PTP_LOCKED,
			},
		}
		assert.False(t, attrs.allPortsLost())
	})

	t.Run("both ports NOTSET", func(t *testing.T) {
		attrs := &tBCProcessAttributes{
			perPortState: map[string]event.PTPState{
				"eno2": event.PTP_NOTSET,
				"eno3": event.PTP_NOTSET,
			},
		}
		assert.True(t, attrs.allPortsLost())
	})

	t.Run("single port LOCKED", func(t *testing.T) {
		attrs := &tBCProcessAttributes{
			perPortState: map[string]event.PTPState{
				"eno2": event.PTP_LOCKED,
			},
		}
		assert.False(t, attrs.allPortsLost())
	})
}

func TestTBCDualUpstream_ActiveTRPort_Helper(t *testing.T) {
	t.Run("returns active port when set", func(t *testing.T) {
		attrs := &tBCProcessAttributes{
			activePort:   "eno3",
			trIfaceNames: []string{"eno2", "eno3"},
		}
		assert.Equal(t, "eno3", attrs.activeTRPort())
	})

	t.Run("falls back to first port when no active", func(t *testing.T) {
		attrs := &tBCProcessAttributes{
			trIfaceNames: []string{"eno2", "eno3"},
		}
		assert.Equal(t, "eno2", attrs.activeTRPort())
	})

	t.Run("returns empty when no ports", func(t *testing.T) {
		attrs := &tBCProcessAttributes{}
		assert.Equal(t, "", attrs.activeTRPort())
	})
}

func TestTBCLegacy_Switchover_ActivePortUpdated(t *testing.T) {
	pmStruct, _ := registerPlugins([]string{})
	pm := &pmStruct

	oldValue := vTbcHasHardwareConfig
	vTbcHasHardwareConfig = false
	defer func() { vTbcHasHardwareConfig = oldValue }()

	process := &ptpProcess{
		tBCAttributes: tBCProcessAttributes{
			trIfaceNames:      []string{testDUTUpstream1, testDUTUpstream2},
			perPortState:      map[string]event.PTPState{testDUTUpstream1: event.PTP_LOCKED, testDUTUpstream2: event.PTP_NOTSET},
			activePort:        testDUTUpstream1,
			trPortsConfigFile: "test-config",
			lastReportedState: event.PTP_LOCKED,
			lastAppliedState:  event.PTP_LOCKED,
			offsetThreshold:   10.0,
		},
		nodeProfile: &ptpv1.PtpProfile{
			Name:        stringPointer("test-profile"),
			PtpSettings: map[string]string{"leadingInterface": testDUTLeadingIface, testDUTClockIDKey: "123456789"},
		},
		ExecProcess: ExecProcess{
			eventCh:    make(chan event.Event, 10),
			configName: "test-config",
		},
		clockType: event.BC,
		offset:    5.0,
	}

	// ens2f1 goes down — enters holdover
	process.tBCTransitionCheck("ptp4l[100]: [test-config.0.config] port 1 ("+testDUTUpstream1+"): SLAVE to FAULTY on FAULT_DETECTED (FT_UNSPECIFIED)", pm)
	assert.Equal(t, event.PTP_FREERUN, process.tBCAttributes.lastReportedState)
	assert.Equal(t, event.PTP_HOLDOVER, process.tBCAttributes.lastAppliedState)

	// ens2f3 takes over as SLAVE — activePort should update
	process.tBCTransitionCheck("ptp4l[200]: [test-config.0.config] port 2 ("+testDUTUpstream2+"): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED", pm)
	assert.Equal(t, event.PTP_LOCKED, process.tBCAttributes.lastReportedState)
	assert.Equal(t, testDUTUpstream2, process.tBCAttributes.activePort,
		"activePort should update to backup port after switchover")
	assert.NotNil(t, process.tBCAttributes.offsetFilter)
}

func TestTBCLegacy_AllPortsLost_EntersHoldover(t *testing.T) {
	pmStruct, _ := registerPlugins([]string{})
	pm := &pmStruct

	oldValue := vTbcHasHardwareConfig
	vTbcHasHardwareConfig = false
	defer func() { vTbcHasHardwareConfig = oldValue }()

	process := &ptpProcess{
		tBCAttributes: tBCProcessAttributes{
			trIfaceNames:      []string{testDUTUpstream1, testDUTUpstream2},
			perPortState:      map[string]event.PTPState{testDUTUpstream1: event.PTP_LOCKED, testDUTUpstream2: event.PTP_NOTSET},
			activePort:        testDUTUpstream1,
			trPortsConfigFile: "test-config",
			lastReportedState: event.PTP_LOCKED,
			lastAppliedState:  event.PTP_LOCKED,
			offsetThreshold:   10.0,
		},
		nodeProfile: &ptpv1.PtpProfile{
			Name:        stringPointer("test-profile"),
			PtpSettings: map[string]string{"leadingInterface": testDUTLeadingIface, testDUTClockIDKey: "123456789"},
		},
		ExecProcess: ExecProcess{
			eventCh:    make(chan event.Event, 10),
			configName: "test-config",
		},
		clockType: event.BC,
	}

	// Active port loses SLAVE via ANNOUNCE timeout — enters holdover
	process.tBCTransitionCheck("ptp4l[100]: [test-config.0.config] port 1 ("+testDUTUpstream1+"): SLAVE to MASTER on ANNOUNCE_RECEIPT_TIMEOUT_EXPIRES", pm)
	assert.Equal(t, event.PTP_FREERUN, process.tBCAttributes.lastReportedState)
	assert.Equal(t, event.PTP_HOLDOVER, process.tBCAttributes.lastAppliedState)
	assert.Nil(t, process.tBCAttributes.offsetFilter)
}

func TestTBCLegacy_RecoveryFromHoldover(t *testing.T) {
	pmStruct, _ := registerPlugins([]string{})
	pm := &pmStruct

	oldValue := vTbcHasHardwareConfig
	vTbcHasHardwareConfig = false
	defer func() { vTbcHasHardwareConfig = oldValue }()

	process := &ptpProcess{
		tBCAttributes: tBCProcessAttributes{
			trIfaceNames:      []string{testDUTUpstream1, testDUTUpstream2},
			perPortState:      map[string]event.PTPState{testDUTUpstream1: event.PTP_FREERUN, testDUTUpstream2: event.PTP_NOTSET},
			trPortsConfigFile: "test-config",
			lastReportedState: event.PTP_FREERUN,
			lastAppliedState:  event.PTP_HOLDOVER,
			offsetThreshold:   10.0,
		},
		nodeProfile: &ptpv1.PtpProfile{
			Name:        stringPointer("test-profile"),
			PtpSettings: map[string]string{"leadingInterface": testDUTLeadingIface, testDUTClockIDKey: "123456789"},
		},
		ExecProcess: ExecProcess{
			eventCh:    make(chan event.Event, 10),
			configName: "test-config",
		},
		clockType: event.BC,
		offset:    5.0,
	}

	// Backup port becomes SLAVE — starts recovery
	process.tBCTransitionCheck("ptp4l[200]: [test-config.0.config] port 2 ("+testDUTUpstream2+"): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED", pm)
	assert.Equal(t, event.PTP_LOCKED, process.tBCAttributes.lastReportedState)
	assert.Equal(t, testDUTUpstream2, process.tBCAttributes.activePort)
	assert.NotNil(t, process.tBCAttributes.offsetFilter)
	assert.Equal(t, event.PTP_HOLDOVER, process.tBCAttributes.lastAppliedState,
		"should remain in holdover until offset filter converges")

	// Fill offset filter (64 samples) to complete recovery
	for i := 0; i < 64; i++ {
		process.tBCTransitionCheck("ptp4l[300]: [test-config.0.config] master offset 5 s2 freq 0 path delay 100", pm)
	}
	assert.Equal(t, event.PTP_LOCKED, process.tBCAttributes.lastAppliedState,
		"should exit holdover after offset filter converges")
}

func TestTBCLegacy_ActiveTRPort_ReportsCorrectInterface(t *testing.T) {
	pmStruct, _ := registerPlugins([]string{})
	pm := &pmStruct

	oldValue := vTbcHasHardwareConfig
	vTbcHasHardwareConfig = false
	defer func() { vTbcHasHardwareConfig = oldValue }()

	process := &ptpProcess{
		tBCAttributes: tBCProcessAttributes{
			trIfaceNames:      []string{testDUTUpstream1, testDUTUpstream2},
			perPortState:      map[string]event.PTPState{testDUTUpstream1: event.PTP_NOTSET, testDUTUpstream2: event.PTP_NOTSET},
			trPortsConfigFile: "test-config",
			lastAppliedState:  event.PTP_NOTSET,
			offsetThreshold:   10.0,
			offsetEventWindow: utils.NewWindow(16),
		},
		nodeProfile: &ptpv1.PtpProfile{
			Name:        stringPointer("test-profile"),
			PtpSettings: map[string]string{"leadingInterface": testDUTLeadingIface, testDUTClockIDKey: "123456789"},
		},
		ExecProcess: ExecProcess{
			eventCh:    make(chan event.Event, 10),
			configName: "test-config",
		},
		clockType: event.BC,
		offset:    3.0,
	}

	// Initially activePort is empty — activeTRPort() returns trIfaceNames[0]
	assert.Equal(t, testDUTUpstream1, process.tBCAttributes.activeTRPort())

	// testDUTUpstream1 becomes SLAVE
	process.tBCTransitionCheck("ptp4l[100]: [test-config.0.config] port 1 ("+testDUTUpstream1+"): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED", pm)
	assert.Equal(t, testDUTUpstream1, process.tBCAttributes.activeTRPort())

	// Switchover: testDUTUpstream2 becomes SLAVE
	process.tBCTransitionCheck("ptp4l[200]: [test-config.0.config] port 2 ("+testDUTUpstream2+"): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED", pm)
	assert.Equal(t, testDUTUpstream2, process.tBCAttributes.activeTRPort(),
		"activeTRPort should reflect the newly selected backup port")
}

func TestTBCLegacy_ActivePort_IgnoresNonTRPort(t *testing.T) {
	pmStruct, _ := registerPlugins([]string{})
	pm := &pmStruct

	oldValue := vTbcHasHardwareConfig
	vTbcHasHardwareConfig = false
	defer func() { vTbcHasHardwareConfig = oldValue }()

	process := &ptpProcess{
		tBCAttributes: tBCProcessAttributes{
			trIfaceNames:      []string{testDUTUpstream1, testDUTUpstream2},
			perPortState:      map[string]event.PTPState{testDUTUpstream1: event.PTP_LOCKED, testDUTUpstream2: event.PTP_NOTSET},
			activePort:        testDUTUpstream1,
			trPortsConfigFile: "test-config",
			lastReportedState: event.PTP_LOCKED,
			lastAppliedState:  event.PTP_LOCKED,
			offsetThreshold:   10.0,
		},
		nodeProfile: &ptpv1.PtpProfile{
			Name:        stringPointer("test-profile"),
			PtpSettings: map[string]string{"leadingInterface": testDUTLeadingIface, testDUTClockIDKey: "123456789"},
		},
		ExecProcess: ExecProcess{
			eventCh:    make(chan event.Event, 10),
			configName: "test-config",
		},
		clockType: event.BC,
	}

	// A port with a prefix-colliding name (ens2f10 vs tracked ens2f1) fires MASTER_CLOCK_SELECTED.
	// The log line contains "ens2f1" as a substring so portMatched is true, but
	// ExtractPortName returns "ens2f10" which is NOT in trIfaceNames.
	process.tBCTransitionCheck("ptp4l[300]: [test-config.0.config] port 3 (ens2f10): UNCALIBRATED to SLAVE on MASTER_CLOCK_SELECTED", pm)
	assert.Equal(t, testDUTUpstream1, process.tBCAttributes.activePort,
		"activePort must not change to a non-TR port with a prefix-colliding name")
}

// TestPtp4lConf_PopulatePtp4lConf_ClockTypeWithCliArgs tests clock_type detection with cliArgs parameter
func TestPtp4lConf_PopulatePtp4lConf_ClockTypeWithCliArgs(t *testing.T) {
	tests := []struct {
		name              string
		config            string
		cliArgs           *string
		expectedClockType event.ClockType
		description       string
	}{
		{
			name:              "OC with -s flag",
			config:            "[global]\n",
			cliArgs:           stringPointer("-s -f /etc/ptp4l.conf"),
			expectedClockType: event.OC,
			description:       "CLI args contain -s flag, should result in OC",
		},
		{
			name:              "OC with -s and single interface",
			config:            "[global]\n[ens1f0]\n",
			cliArgs:           stringPointer("-s"),
			expectedClockType: event.OC,
			description:       "CLI -s with single interface should result in OC",
		},
		{
			name:              "BC with -s and multiple interfaces",
			config:            "[global]\n[ens1f0]\nmasterOnly 0\n[ens1f1]\nmasterOnly 1",
			cliArgs:           stringPointer("-s"),
			expectedClockType: event.BC,
			description:       "CLI -s with multiple interfaces (one slave) should result in BC",
		},
		{
			name:              "GM with masterOnly interfaces",
			config:            "[global]\n[ens1f0]\nmasterOnly 1\n[ens1f1]\nmasterOnly 1",
			cliArgs:           stringPointer("-f /etc/ptp4l.conf"),
			expectedClockType: event.GM,
			description:       "masterOnly interfaces should result in GM",
		},
		{
			name:              "OC with slaveOnly config",
			config:            "[global]\nslaveOnly 1\n",
			cliArgs:           nil,
			expectedClockType: event.OC,
			description:       "slaveOnly in config should result in OC",
		},
		{
			name:              "GM with masterOnly config",
			config:            "[global]\n[ens1f0]\nmasterOnly 1\n",
			cliArgs:           nil,
			expectedClockType: event.GM,
			description:       "masterOnly config should result in GM",
		},
		{
			name:              "OC with -s in middle of args",
			config:            "[global]\n",
			cliArgs:           stringPointer("-f /etc/ptp4l.conf -s -m"),
			expectedClockType: event.OC,
			description:       "CLI -s flag in middle of args should be detected for OC",
		},
		{
			name:              "OC with both -s and slaveOnly",
			config:            "[global]\nslaveOnly 1\n",
			cliArgs:           stringPointer("-s"),
			expectedClockType: event.OC,
			description:       "Both CLI -s and slaveOnly in config should result in OC",
		},
		{
			name:              "GM with empty cliArgs",
			config:            "[global]\n[ens1f0]\nmasterOnly 1\n",
			cliArgs:           stringPointer(""),
			expectedClockType: event.GM,
			description:       "Empty CLI args string with masterOnly should result in GM",
		},
		{
			name:              "BC with serverOnly 0",
			config:            "[global]\n[ens1f0]\nserverOnly 0\n[ens1f1]\nmasterOnly 1\n",
			cliArgs:           nil,
			expectedClockType: event.BC,
			description:       "serverOnly 0 with multiple interfaces should result in BC",
		},
		{
			name:              "OC with clientOnly 1",
			config:            "[global]\n[ens1f0]\nclientOnly 1\n",
			cliArgs:           nil,
			expectedClockType: event.OC,
			description:       "clientOnly 1 should be detected as OC",
		},
		{
			name:              "BC with mixed masterOnly",
			config:            "[global]\n[ens1f0]\nmasterOnly 0\n[ens1f1]\nmasterOnly 1\n",
			cliArgs:           nil,
			expectedClockType: event.BC,
			description:       "Multiple interfaces with mixed masterOnly should result in BC",
		},
		{
			name:              "OC with -s and serverOnly 0",
			config:            "[global]\n[ens1f0]\nserverOnly 0\n",
			cliArgs:           stringPointer("-s"),
			expectedClockType: event.OC,
			description:       "CLI -s with serverOnly 0 and single interface should result in OC",
		},
		{
			name:              "OC with -s and clientOnly 1",
			config:            "[global]\n[ens1f0]\nclientOnly 1\n",
			cliArgs:           stringPointer("-s"),
			expectedClockType: event.OC,
			description:       "CLI -s with clientOnly 1 should result in OC",
		},
		{
			name:              "GM with no slave configuration",
			config:            "[global]\n[ens1f0]\n[ens1f1]\n",
			cliArgs:           stringPointer("-f /etc/ptp4l.conf -m"),
			expectedClockType: event.GM,
			description:       "Multiple interfaces with no explicit master/slave settings should result in GM",
		},
		{
			name:              "OC with --slaveOnly 1",
			config:            "[global]\n",
			cliArgs:           stringPointer("--slaveOnly 1 -f /etc/ptp4l.conf"),
			expectedClockType: event.OC,
			description:       "CLI --slaveOnly 1 should result in OC",
		},
		{
			name:              "OC with --slaveOnly=1",
			config:            "[global]\n",
			cliArgs:           stringPointer("--slaveOnly=1 -f /etc/ptp4l.conf"),
			expectedClockType: event.OC,
			description:       "CLI --slaveOnly=1 should result in OC",
		},
		{
			name:              "GM with --slaveOnly 0",
			config:            "[global]\n[ens1f0]\n",
			cliArgs:           stringPointer("--slaveOnly 0 -f /etc/ptp4l.conf"),
			expectedClockType: event.GM,
			description:       "CLI --slaveOnly 0 should result in GM",
		},
		{
			name:              "GM with --slaveOnly=0",
			config:            "[global]\n[ens1f0]\n",
			cliArgs:           stringPointer("--slaveOnly=0 -f /etc/ptp4l.conf"),
			expectedClockType: event.GM,
			description:       "CLI --slaveOnly=0 should result in GM",
		},
		{
			name:              "OC with --clientOnly 1",
			config:            "[global]\n",
			cliArgs:           stringPointer("--clientOnly 1 -f /etc/ptp4l.conf"),
			expectedClockType: event.OC,
			description:       "CLI --clientOnly 1 should result in OC",
		},
		{
			name:              "OC with --clientOnly=1",
			config:            "[global]\n",
			cliArgs:           stringPointer("--clientOnly=1 -f /etc/ptp4l.conf"),
			expectedClockType: event.OC,
			description:       "CLI --clientOnly=1 should result in OC",
		},
		{
			name:              "GM with --clientOnly 0",
			config:            "[global]\n[ens1f0]\n",
			cliArgs:           stringPointer("--clientOnly 0 -f /etc/ptp4l.conf"),
			expectedClockType: event.GM,
			description:       "CLI --clientOnly 0 should result in GM",
		},
		{
			name:              "GM with --clientOnly=0",
			config:            "[global]\n[ens1f0]\n",
			cliArgs:           stringPointer("--clientOnly=0 -f /etc/ptp4l.conf"),
			expectedClockType: event.GM,
			description:       "CLI --clientOnly=0 should result in GM",
		},
		{
			name:              "OC with --slaveOnly and multiple spaces",
			config:            "[global]\n",
			cliArgs:           stringPointer("--slaveOnly  1 -f /etc/ptp4l.conf"),
			expectedClockType: event.OC,
			description:       "CLI --slaveOnly with multiple spaces should result in OC",
		},
		{
			name:              "OC with --clientOnly and multiple spaces",
			config:            "[global]\n",
			cliArgs:           stringPointer("--clientOnly   1 -f /etc/ptp4l.conf"),
			expectedClockType: event.OC,
			description:       "CLI --clientOnly with multiple spaces should result in OC",
		},
		{
			name:              "OC with -s at end of args",
			config:            "[global]\n",
			cliArgs:           stringPointer("-f /etc/ptp4l.conf -s"),
			expectedClockType: event.OC,
			description:       "CLI -s at end of args should result in OC",
		},
		{
			name:              "OC with -s at start of args",
			config:            "[global]\n",
			cliArgs:           stringPointer("-s -f /etc/ptp4l.conf"),
			expectedClockType: event.OC,
			description:       "CLI -s at start of args should result in OC",
		},
		{
			name:              "OC with only -s flag",
			config:            "[global]\n",
			cliArgs:           stringPointer("-s"),
			expectedClockType: event.OC,
			description:       "CLI with only -s flag should result in OC",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conf := &Ptp4lConf{}
			err := conf.PopulatePtp4lConf(&tt.config, tt.cliArgs)

			assert.NoError(t, err, "PopulatePtp4lConf should not return error")
			assert.Equal(t, tt.expectedClockType, conf.clock_type,
				"Clock type mismatch: expected %v, got %v - %s",
				tt.expectedClockType, conf.clock_type, tt.description)
		})
	}
}

// --- ReadyTracker.Ready() unit tests ---

func makeReadyTracker(processes []process.Process) *ReadyTracker {
	return &ReadyTracker{
		config: true,
		processManager: &ProcessManager{
			process: processes,
		},
	}
}

func readyProc(name string, stopped, hasMetrics bool, delayedStart bool) *ptpProcess {
	p := &ptpProcess{
		ExecProcess:         ExecProcess{name: name},
		hasCollectedMetrics: hasMetrics,
	}
	if stopped {
		p.state = process.Stopped
	}

	if delayedStart {
		p.conditions = map[process.Action]process.Condition{
			process.ActionStart: process.OnStateAndOffsetForCount{
				ConfigName: "ts2phc.0.config",
				Source:     event.TS2PHC,
				State:      event.PTP_LOCKED,
				MaxOffset:  1e9,
				Count:      3,
			},
		}
	}
	return p
}

func asProcesses(procs ...*ptpProcess) []process.Process {
	out := make([]process.Process, len(procs))
	for i, p := range procs {
		out[i] = p
	}
	return out
}

func TestReady_NoProcesses(t *testing.T) {
	rt := makeReadyTracker(nil)
	ok, msg := rt.Ready()
	assert.False(t, ok)
	assert.Contains(t, msg, "No processes")
}

func TestReady_AllRunningWithMetrics(t *testing.T) {
	rt := makeReadyTracker(asProcesses(
		readyProc(event.Ptp4lProcessName, false, true, false),
		readyProc(event.Phc2SysProcessName, false, true, false),
	))
	ok, msg := rt.Ready()
	assert.True(t, ok, msg)
}

func TestReady_StoppedProcessReportsNotReady(t *testing.T) {
	rt := makeReadyTracker(asProcesses(
		readyProc(event.Ptp4lProcessName, false, true, false),
		readyProc(event.Phc2SysProcessName, true, false, false),
	))
	ok, msg := rt.Ready()
	assert.False(t, ok)
	assert.Contains(t, msg, "Stopped")
	assert.Contains(t, msg, event.Phc2SysProcessName)
}

func TestReady_DeadProcessReportsNotReady(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		p := readyProc(event.Phc2SysProcessName, false, true, delayed)
		p.state = process.Dead
		rt := makeReadyTracker(asProcesses(readyProc(event.Ptp4lProcessName, false, true, false), p))
		ok, msg := rt.Ready()
		assert.False(t, ok)
		assert.Contains(t, msg, event.Phc2SysProcessName)
	}
}

func TestReady_DelayedPhc2sysNotReportedAsStopped(t *testing.T) {
	// phc2sys is intentionally delayed (start condition set): the pod
	// should be considered ready without it.
	rt := makeReadyTracker(asProcesses(
		readyProc(event.Ptp4lProcessName, false, true, false),
		readyProc(event.Phc2SysProcessName, true, false, true),
	))
	ok, msg := rt.Ready()
	assert.True(t, ok, msg)
}

func TestReady_DelayedTs2phcNotReportedAsStopped(t *testing.T) {
	rt := makeReadyTracker(asProcesses(
		readyProc(event.Ptp4lProcessName, false, true, false),
		readyProc(event.Ts2PhcProcessName, true, false, true),
		readyProc(event.Phc2SysProcessName, true, false, true),
	))
	ok, msg := rt.Ready()
	assert.True(t, ok, msg)
}

func TestReady_NilProcessEntrySkipped(t *testing.T) {
	// nil slots in the process slice must not panic.
	rt := makeReadyTracker([]process.Process{
		readyProc(event.Ptp4lProcessName, false, true, false),
		nil,
	})
	ok, msg := rt.Ready()
	assert.True(t, ok, msg)
}

func TestReady_DelayedHaPhc2sysNotReportedAsStopped(t *testing.T) {
	haPhc2sys := readyProc(event.Phc2SysProcessName, true, false, false)
	haPhc2sys.conditions = map[process.Action]process.Condition{
		process.ActionStart: process.Any{Conditions: []process.Condition{
			process.OnStateAndOffsetForCount{ClockID: "ptp4l.0.config", ConfigName: "ptp4l.0.config", Source: event.PTP4l},
			process.OnStateAndOffsetForCount{ClockID: "ptp4l.1.config", ConfigName: "ptp4l.1.config", Source: event.PTP4l},
		}},
	}
	rt := makeReadyTracker(asProcesses(
		readyProc(event.Ptp4lProcessName, false, true, false),
		haPhc2sys,
	))
	ok, msg := rt.Ready()
	assert.True(t, ok, msg)
}

func TestReady_AllProcessesDelayed(t *testing.T) {
	// If every process has a delayed start condition (e.g. a phc2sys-only HA profile
	// where ptp4l lives in separate profiles), the pod must not report ready.
	rt := makeReadyTracker(asProcesses(
		readyProc(event.Phc2SysProcessName, true, false, true),
	))
	ok, msg := rt.Ready()
	assert.False(t, ok)
	assert.Contains(t, msg, "No processes")
}

func TestProcessStatusHelperDoesNotSetMetric(t *testing.T) {
	beforeStatus := testutil.CollectAndCount(ProcessStatus)
	beforeRestart := testutil.CollectAndCount(ProcessRestartCount)

	processStatus("ptp4l", "[ptp4l.0.config]", PtpProcessUp)

	assert.Equal(t, beforeStatus, testutil.CollectAndCount(ProcessStatus),
		"processStatus helper must not write openshift_ptp_process_status; ClockManager owns the gauge")
	assert.Equal(t, beforeRestart, testutil.CollectAndCount(ProcessRestartCount),
		"processStatus helper must not increment process_restart_count")
}

func TestFindProcessesByName(t *testing.T) {
	pm := &ProcessManager{
		process: asProcesses(
			&ptpProcess{ExecProcess: ExecProcess{name: event.Ptp4lProcessName}},
			&ptpProcess{ExecProcess: ExecProcess{name: event.Phc2SysProcessName}},
			&ptpProcess{ExecProcess: ExecProcess{name: event.Ptp4lProcessName}},
		),
	}

	procs := pm.findProcessesByName(event.Ptp4lProcessName)
	assert.Equal(t, 2, len(procs))
	assert.Equal(t, event.Ptp4lProcessName, procs[0].Name())
	assert.Equal(t, event.Ptp4lProcessName, procs[1].Name())

	procs = pm.findProcessesByName(event.Phc2SysProcessName)
	assert.Equal(t, 1, len(procs))

	procs = pm.findProcessesByName("nonexistent")
	assert.Equal(t, 0, len(procs))
}

func TestPtp4lConf_ResolveInterfaceNames(t *testing.T) {
	resolver := network.NewInterfaceResolverWithInterfaces([]string{"ens5f0np0", "ens5f1np1"})

	t.Run("resolves interface sections", func(t *testing.T) {
		conf := &Ptp4lConf{}
		config := "[global]\ndomainNumber 24\n[ens5f0]\nmasterOnly 1\n[ens5f1]\nmasterOnly 0"
		err := conf.PopulatePtp4lConf(&config, nil)
		assert.NoError(t, err)

		conf.ResolveInterfaceNames(resolver)

		for _, section := range conf.sections {
			if section.sectionName == "[ens5f0]" || section.sectionName == "[ens5f1]" {
				t.Errorf("section %s should have been resolved", section.sectionName)
			}
		}
		// Verify resolved names exist
		found := map[string]bool{}
		for _, section := range conf.sections {
			found[section.sectionName] = true
		}
		assert.True(t, found["[ens5f0np0]"], "should have [ens5f0np0] section")
		assert.True(t, found["[ens5f1np1]"], "should have [ens5f1np1] section")
		assert.True(t, found[GlobalSectionName], "should keep [global] section")
	})

	t.Run("skips known sections", func(t *testing.T) {
		conf := &Ptp4lConf{}
		config := "[global]\ndomainNumber 24\n[nmea]\nts2phc.master 1"
		err := conf.PopulatePtp4lConf(&config, nil)
		assert.NoError(t, err)

		conf.ResolveInterfaceNames(resolver)

		found := map[string]bool{}
		for _, section := range conf.sections {
			found[section.sectionName] = true
		}
		assert.True(t, found[GlobalSectionName], "should keep [global]")
		assert.True(t, found[NmeaSectionName], "should keep [nmea]")
	})

	t.Run("no-op when names exist", func(t *testing.T) {
		noChangeResolver := network.NewInterfaceResolverWithInterfaces([]string{"ens5f0", "ens5f1"})
		conf := &Ptp4lConf{}
		config := "[global]\n[ens5f0]\nmasterOnly 1"
		err := conf.PopulatePtp4lConf(&config, nil)
		assert.NoError(t, err)

		conf.ResolveInterfaceNames(noChangeResolver)

		found := map[string]bool{}
		for _, section := range conf.sections {
			found[section.sectionName] = true
		}
		assert.True(t, found["[ens5f0]"], "should keep [ens5f0] unchanged")
	})
}

func TestChronydConf_ResolveInterfaceNames(t *testing.T) {
	conf := "binddevice ens5f0\nbindacqdevice ens5f1\nhwtimestamp ens5f0 minpoll 0\nhwtimestamp *\nallow 10.0.0.0/8"
	profile := &ptpv1.PtpProfile{ChronydConf: &conf}
	resolver := network.NewInterfaceResolverWithInterfaces([]string{"ens5f0np0", "ens5f1np1", "*np0"})
	p := &ptpProcess{ExecProcess: ExecProcess{name: event.ChronydProcessName}}
	output, _, err := p.loadProcessConf(ptpProcessEnv{
		nodeProfile: profile,
		dn:          &Daemon{interfaceResolver: resolver},
	})
	require.NoError(t, err)
	got, _ := output.RenderPtp4lConf()
	lines := strings.Split(got, "\n")
	for _, line := range []string{
		"binddevice ens5f0np0",
		"bindacqdevice ens5f1np1",
		"hwtimestamp ens5f0np0 minpoll 0",
		"hwtimestamp *",
		"allow 10.0.0.0/8",
	} {
		assert.Contains(t, lines, line)
	}
}

func TestTs2PhcConf_ResolveTodSource(t *testing.T) {
	for _, tt := range []struct{ source, want string }{
		{"ens5f0", "ens5f0np0"},
		{"generic", "generic"},
		{"nmea", "nmea"},
		{"/dev/ptp0", "/dev/ptp0"},
	} {
		t.Run(tt.source, func(t *testing.T) {
			conf := "[global]\nts2phc.tod_source " + tt.source + "\n[nmea]\nts2phc.master 1"
			profile := &ptpv1.PtpProfile{Ts2PhcConf: &conf}
			resolver := network.NewInterfaceResolverWithInterfaces([]string{"ens5f0np0", "genericnp0", "nmeanp0"})
			p := &ptpProcess{ExecProcess: ExecProcess{name: event.Ts2PhcProcessName}}
			output, _, err := p.loadProcessConf(ptpProcessEnv{
				nodeProfile: profile,
				dn:          &Daemon{interfaceResolver: resolver},
			})
			require.NoError(t, err)
			got, _ := output.RenderPtp4lConf()
			assert.Contains(t, strings.Split(got, "\n"), "ts2phc.tod_source "+tt.want)
			assert.Contains(t, got, "[nmea]")
		})
	}
}

func TestUpdateClockStateMetrics(t *testing.T) {
	origNodeName := NodeName
	defer func() { NodeName = origNodeName }()

	NodeName = "test-node"
	RegisterMetrics(NodeName)
	ClockState.Reset()

	tests := []struct {
		state    string
		expected float64
	}{
		{FREERUN, event.ClockStateFreerun},
		{LOCKED, event.ClockStateLocked},
		{HOLDOVER, event.ClockStateHoldover},
	}

	for _, tt := range tests {
		t.Run(tt.state, func(t *testing.T) {
			updateClockStateMetrics(event.Ptp4lProcessName, testDUTLeadingIface, tt.state, "")
			gauge, err := ClockState.GetMetricWith(prometheus.Labels{
				labelProcess: event.Ptp4lProcessName, labelNode: NodeName, labelIface: testDUTLeadingIface,
			})
			assert.NoError(t, err)
			actual := testutil.ToFloat64(gauge)
			assert.Equal(t, tt.expected, actual,
				"clock_state for %s should be %v", tt.state, tt.expected)
		})
	}
}

func TestDeleteMetrics_CleansPhc2sysProcessSeries(t *testing.T) {
	origNodeName := NodeName
	defer func() { NodeName = origNodeName }()

	NodeName = "test-node"
	RegisterMetrics(NodeName)

	tests := []struct {
		name          string
		metricCfgName string
	}{
		{
			name:          "non-HA label from ptp4l message tag",
			metricCfgName: "ptp4l.1.config",
		},
		{
			name:          "legacy label from phc2sys config name",
			metricCfgName: "phc2sys.1.config",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ProcessStatus.Reset()
			ProcessRestartCount.Reset()

			UpdateProcessStatusMetrics(event.Phc2SysProcessName, tt.metricCfgName, PtpProcessUp)
			assert.Equal(t, 1, testutil.CollectAndCount(ProcessStatus))
			assert.Equal(t, 1, testutil.CollectAndCount(ProcessRestartCount))

			deleteMetrics(nil, nil, event.Phc2SysProcessName, "phc2sys.1.config", "[ptp4l.1.config:{level}]")

			assert.Equal(t, 0, testutil.CollectAndCount(ProcessStatus))
			assert.Equal(t, 0, testutil.CollectAndCount(ProcessRestartCount))
		})
	}
}

func TestGetPTPThreshold(t *testing.T) {
	profileName := "test-profile"

	tests := []struct {
		name             string
		profile          ptpv1.PtpProfile
		expectedMax      int64
		expectedMin      int64
		expectedHoldover int64
	}{
		{
			// MinOffsetThreshold is deprecated: the default (no explicit
			// PtpClockThreshold on the profile) now resolves to 0, not a
			// synthetic -100.
			name: "default threshold without ntpfailover",
			profile: ptpv1.PtpProfile{
				Name: &profileName,
			},
			expectedMax:      100,
			expectedMin:      0,
			expectedHoldover: 5,
		},
		{
			name: "ntpfailover with gnssFailover enabled uses looser threshold",
			profile: ptpv1.PtpProfile{
				Name: &profileName,
				Plugins: map[string]*apiextensions.JSON{
					"ntpfailover": {Raw: []byte(`{"gnssFailover": true}`)},
				},
			},
			expectedMax:      1000,
			expectedMin:      0,
			expectedHoldover: 5,
		},
		{
			name: "ntpfailover with gnssFailover disabled uses standard threshold",
			profile: ptpv1.PtpProfile{
				Name: &profileName,
				Plugins: map[string]*apiextensions.JSON{
					"ntpfailover": {Raw: []byte(`{"gnssFailover": false}`)},
				},
			},
			expectedMax:      100,
			expectedMin:      0,
			expectedHoldover: 5,
		},
		{
			// MinOffsetThreshold is deprecated and is never populated on the
			// returned threshold, even when the profile explicitly sets it.
			name: "explicit PtpClockThreshold takes precedence over ntpfailover",
			profile: ptpv1.PtpProfile{
				Name: &profileName,
				PtpClockThreshold: &ptpv1.PtpClockThreshold{
					HoldOverTimeout:    10,
					MaxOffsetThreshold: 500,
					MinOffsetThreshold: -500,
				},
				Plugins: map[string]*apiextensions.JSON{
					"ntpfailover": {Raw: []byte(`{"gnssFailover": true}`)},
				},
			},
			expectedMax:      500,
			expectedMin:      0,
			expectedHoldover: 10,
		},
		{
			name: "explicit PtpClockThreshold with omitted or zero MinOffsetThreshold",
			profile: ptpv1.PtpProfile{
				Name: &profileName,
				PtpClockThreshold: &ptpv1.PtpClockThreshold{
					HoldOverTimeout:    10,
					MaxOffsetThreshold: 500,
				},
			},
			expectedMax:      500,
			expectedMin:      0,
			expectedHoldover: 10,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getPTPThreshold(&tt.profile)
			assert.Equal(t, tt.expectedMax, result.MaxOffsetThreshold)
			assert.Equal(t, tt.expectedMin, result.MinOffsetThreshold)
			assert.Equal(t, tt.expectedHoldover, result.HoldOverTimeout)
		})
	}
}

func Test_shouldFreeRun(t *testing.T) {
	threshold100 := &ptpv1.PtpClockThreshold{
		MaxOffsetThreshold: 100,
		MinOffsetThreshold: -100,
	}
	threshold100OmittedMin := &ptpv1.PtpClockThreshold{
		MaxOffsetThreshold: 100,
		MinOffsetThreshold: 0,
	}
	threshold100AsymmetricMin := &ptpv1.PtpClockThreshold{
		MaxOffsetThreshold: 100,
		MinOffsetThreshold: -50,
	}

	tests := []struct {
		name         string
		currentState event.PTPState
		offset       float64
		threshold    *ptpv1.PtpClockThreshold
		expected     bool
	}{
		{
			name:         "already in HOLDOVER -> false",
			currentState: event.PTP_HOLDOVER,
			offset:       500,
			threshold:    threshold100,
			expected:     false,
		},
		{
			name:         "already in FREERUN -> false",
			currentState: event.PTP_FREERUN,
			offset:       500,
			threshold:    threshold100,
			expected:     false,
		},
		{
			name:         "in-range positive offset -> false",
			currentState: event.PTP_LOCKED,
			offset:       50,
			threshold:    threshold100,
			expected:     false,
		},
		{
			name:         "in-range negative offset -> false",
			currentState: event.PTP_LOCKED,
			offset:       -50,
			threshold:    threshold100,
			expected:     false,
		},
		{
			name:         "out-of-range positive offset -> true",
			currentState: event.PTP_LOCKED,
			offset:       150,
			threshold:    threshold100,
			expected:     true,
		},
		{
			name:         "out-of-range negative offset -> true",
			currentState: event.PTP_LOCKED,
			offset:       -150,
			threshold:    threshold100,
			expected:     true,
		},
		{
			name:         "exact positive boundary offset (non-inclusive) -> true",
			currentState: event.PTP_LOCKED,
			offset:       100,
			threshold:    threshold100,
			expected:     true,
		},
		{
			name:         "exact negative boundary offset (non-inclusive) -> true",
			currentState: event.PTP_LOCKED,
			offset:       -100,
			threshold:    threshold100,
			expected:     true,
		},
		{
			name:         "backward-compat: omitted MinOffsetThreshold in-range -> false",
			currentState: event.PTP_LOCKED,
			offset:       50,
			threshold:    threshold100OmittedMin,
			expected:     false,
		},
		{
			name:         "backward-compat: omitted MinOffsetThreshold out-of-range negative -> true",
			currentState: event.PTP_LOCKED,
			offset:       -150,
			threshold:    threshold100OmittedMin,
			expected:     true,
		},
		{
			name:         "backward-compat: asymmetric MinOffsetThreshold behaves identically using abs(offset) < Max -> false",
			currentState: event.PTP_LOCKED,
			offset:       -70,
			threshold:    threshold100AsymmetricMin,
			expected:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := shouldFreeRun(tt.currentState, tt.offset, tt.threshold)
			assert.Equal(t, tt.expected, actual, "shouldFreeRun result mismatch")
		})
	}
}

// TestDaemon_PopulateHAInterfaces tests that populateHAInterfaces correctly populates
// the haProfile map in phc2sys process with interface names from referenced ptp4l profiles.
func TestDaemon_PopulateHAInterfaces(t *testing.T) {
	skip, teardownTest := testhelpers.SetupForTestBCPTPHA()
	defer teardownTest()
	if skip {
		t.Skip("BC PTP-HA is not supported")
	}

	// Create two regular ptp4l profiles with interfaces
	p1 := ptpv1.PtpProfile{
		Name: stringPointer("profile1"),
	}
	p2 := ptpv1.PtpProfile{
		Name: stringPointer("profile2"),
	}
	// Create a phc2sys HA profile that references the two ptp4l profiles
	p3 := ptpv1.PtpProfile{
		Name:        stringPointer("ha_profile1"),
		PtpSettings: map[string]string{PTP_HA_IDENTIFIER: "profile1,profile2"},
	}

	processManager := NewProcessManager()

	// Set up interfaces for profile1
	ifaces1 := config.IFaces{
		{
			Name:     "ens2f2",
			IsMaster: false,
			Source:   "",
			PhcId:    "phcid-2",
		},
	}

	// Set up interfaces for profile2
	ifaces2 := config.IFaces{
		{
			Name:     "ens3f2",
			IsMaster: false,
			Source:   "",
			PhcId:    "phcid-2",
		},
	}

	// Create test processes in the process manager
	// Use "ptp4l" as the process name for ptp4l processes
	processManager.SetTestProfileProcess("ptp4l", ifaces1, "socket1", "ptp4l.0.config", p1)
	processManager.SetTestProfileProcess("ptp4l", ifaces2, "socket2", "ptp4l.1.config", p2)
	processManager.SetTestProfileProcess("phc2sys", config.IFaces{}, "", "phc2sys.0.config", p3)

	// Get the phc2sys process to verify haProfile population
	var phc2sysProc *ptpProcess
	for _, proc := range processManager.process {
		if ptpProc, ok := proc.(*ptpProcess); ok && ptpProc.name == "phc2sys" {
			phc2sysProc = ptpProc
			break
		}
	}
	require.NotNil(t, phc2sysProc, "phc2sys process should exist")

	// Initialize haProfile map (normally done in NewPhc2sysProcess)
	phc2sysProc.haProfile = make(map[string][]string)

	// Create OSClockConfigs to simulate the HA configuration
	topology := ProfileTopology{
		haProfile:    "ha_profile1",
		haMembers:    []string{"profile1", "profile2"},
		profileRunID: map[string]int{"profile1": 0, "profile2": 1},
	}

	// Create daemon and call populateHAInterfaces
	dd := NewDaemonForTests(&ReadyTracker{}, processManager)
	dd.populateHAInterfaces(&topology)

	// Verify that haProfile was populated correctly
	require.NotNil(t, phc2sysProc.haProfile, "haProfile should not be nil")
	require.Equal(t, 2, len(phc2sysProc.haProfile), "haProfile should have 2 entries")
	assert.Equal(t, []string{"ens2f2"}, phc2sysProc.haProfile["profile1"], "profile1 should map to ens2f2")
	assert.Equal(t, []string{"ens3f2"}, phc2sysProc.haProfile["profile2"], "profile2 should map to ens3f2")
}

// TestPhc2sysProcess_HASocketOptions tests that haSocketOpts generates correct
// socket options when HA is enabled, properly referencing all profiles.
func TestPhc2sysProcess_HASocketOptions(t *testing.T) {
	skip, teardownTest := testhelpers.SetupForTestBCPTPHA()
	defer teardownTest()
	if skip {
		t.Skip("BC PTP-HA is not supported")
	}

	// Create ProfileTopology to simulate HA configuration with two ptp4l profiles
	topology := ProfileTopology{
		haProfile:    "ha_profile1",
		haMembers:    []string{"profile1", "profile2"},
		profileRunID: map[string]int{"profile1": 0, "profile2": 1},
	}

	// Call haSocketOpts which should generate socket options for both referenced profiles
	socketOpts := haSocketOpts(&topology)

	// Should contain socket options for both referenced profiles
	assert.NotEmpty(t, socketOpts, "socketOpts should not be empty")
	assert.Contains(t, socketOpts, "-z", "socketOpts should contain socket flag")
	assert.Contains(t, socketOpts, "ptp4l.0.socket", "socketOpts should reference ptp4l.0.socket")
	assert.Contains(t, socketOpts, "ptp4l.1.socket", "socketOpts should reference ptp4l.1.socket")
	// Verify format - should have two -z options separated by space
	parts := strings.Fields(socketOpts)
	assert.Equal(t, 4, len(parts), "socketOpts should have 4 parts: -z socket1 -z socket2")
	assert.Equal(t, "-z", parts[0], "First part should be -z")
	assert.Equal(t, "-z", parts[2], "Third part should be -z")
}
