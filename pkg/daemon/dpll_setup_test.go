package daemon

import (
	"testing"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/dpll"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/hardwareconfig"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	ptpv2alpha1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestHardwareConfigInterfaceForTs2PhcMatchesByPHC(t *testing.T) {
	ts2phcIface := config.Iface{Name: "eth3", PhcId: "/dev/ptp0", Source: event.GNSS}
	hardwareConfigIfaces := config.IFaces{{Name: "eno1", PhcId: "/dev/ptp0", Source: event.PTP4l}}

	matched, ok := hardwareConfigInterfaceForTs2Phc(ts2phcIface, hardwareConfigIfaces)
	require.True(t, ok)
	require.Equal(t, "eno1", matched.Name)

	clockID, err := dpllClockIDForInterface(map[string]string{"clockId[eno1]": "456"}, matched.Name)
	require.NoError(t, err)
	require.Equal(t, uint64(456), clockID)
}

func TestHardwareConfigInterfaceForTs2PhcDoesNotMatchDifferentPHC(t *testing.T) {
	ts2phcIface := config.Iface{Name: "eno1", PhcId: "/dev/ptp0", Source: event.GNSS}
	hardwareConfigIfaces := config.IFaces{{Name: "eno1", PhcId: "/dev/ptp1", Source: event.PTP4l}}

	_, ok := hardwareConfigInterfaceForTs2Phc(ts2phcIface, hardwareConfigIfaces)
	require.False(t, ok)
}

func TestDPLLClockIDForInterface(t *testing.T) {
	tests := []struct {
		name     string
		settings map[string]string
		wantID   uint64
		wantErr  bool
	}{
		{name: "missing", settings: map[string]string{}, wantErr: true},
		{name: "empty", settings: map[string]string{"clockId[eno1]": " "}, wantErr: true},
		{name: "invalid", settings: map[string]string{"clockId[eno1]": "not-a-clock-id"}, wantErr: true},
		{name: "explicit zero", settings: map[string]string{"clockId[eno1]": "0"}, wantID: 0},
		{name: "valid", settings: map[string]string{"clockId[eno1]": "123"}, wantID: 123},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := dpllClockIDForInterface(tt.settings, "eno1")
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantID, got)
		})
	}
}

func setupHardwareConfigForDPLLSetupTest(t *testing.T, hcm *hardwareconfig.HardwareConfigManager, profileName, portName string) {
	hardwareconfig.SetDpllPinsGetter(hardwareconfig.CreateMockDpllPinsGetter(nil, nil))
	t.Cleanup(hardwareconfig.ResetDpllPinsGetter)

	hwConfig := ptpv2alpha1.HardwareConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "dpll-setup-test-hwconfig"},
		Spec: ptpv2alpha1.HardwareConfigSpec{
			RelatedPtpProfileName: profileName,
			Profile: ptpv2alpha1.HardwareProfile{
				ClockChain: &ptpv2alpha1.ClockChain{
					Behavior: &ptpv2alpha1.Behavior{
						Sources: []ptpv2alpha1.SourceConfig{{
							Name:             "PTP4l",
							SourceType:       "ptpTimeReceiver",
							PTPTimeReceivers: []string{portName},
							Subsystem:        "dpll-setup-test-subsystem",
						}},
					},
					Structure: []ptpv2alpha1.Subsystem{{
						Name:     "dpll-setup-test-subsystem",
						Ethernet: []ptpv2alpha1.Ethernet{{Ports: []string{portName}}},
					}},
				},
			},
		},
	}
	require.NoError(t, hcm.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hwConfig}))
}

func TestSetupDPLLUsesHardwareConfigForAllDevices(t *testing.T) {
	profileName := "hardware-config-dpll-mode"
	ct := NewCondiitonsTester(t, event.GM)
	dn := NewDaemonForTests(&ReadyTracker{}, ct.pm)
	t.Cleanup(dn.cancel)
	setupHardwareConfigForDPLLSetupTest(t, dn.hardwareConfigManager, profileName, "leader")

	profile := &ptpv1.PtpProfile{
		Name:        utils.ToPtr("test_" + profileName),
		Ptp4lOpts:   utils.ToPtr(""),
		Phc2sysOpts: utils.ToPtr(""),
		PtpSettings: map[string]string{
			"clockType":         TGM,
			"clockId[leader]":   "123",
			"clockId[follower]": "456", // Valid ID; HardwareConfig still excludes this interface.
			// HardwareConfig is authoritative; these legacy values must not be
			// applied to only the DPLL that happens to have a clock ID.
			dpll.LocalMaxHoldoverOffSetStr: "10",
			dpll.LocalHoldoverTimeoutStr:   "20",
			dpll.MaxInSpecOffsetStr:        "30",
		},
	}
	proc := &ptpProcess{
		nodeProfile: profile,
		clockType:   event.GM,
		ifaces: config.IFaces{
			{Name: "leader", Source: event.GNSS},
			{Name: "follower", Source: event.GNSS},
		},
	}

	dpllProcesses, err := dn.setupDPLL(profile, event.GM, proc)
	require.NoError(t, err)
	require.Len(t, dpllProcesses, 1, "only the interface represented by HardwareConfig should get a DPLL device")
	device := dpllProcesses[0].(*dpll.DpllConfig)
	require.Equal(t, "leader", device.IFace())
	require.Equal(t, uint64(dpll.LocalMaxHoldoverOffSet), device.LocalMaxHoldoverOffSet,
		"legacy profile values must not be mixed into HardwareConfig DPLL setup")
	require.Equal(t, uint64(dpll.LocalHoldoverTimeout), device.LocalHoldoverTimeout)
	require.Equal(t, uint64(dpll.MaxInSpecOffset), device.MaxInSpecOffset)
}

func TestSetupDPLLDoesNotReusePreviousClockID(t *testing.T) {
	ct := NewCondiitonsTester(t, event.GM)
	dn := NewDaemonForTests(&ReadyTracker{}, ct.pm)
	t.Cleanup(dn.cancel)
	profile := &ptpv1.PtpProfile{
		Name:        utils.ToPtr("test_legacy-dpll-missing-id"),
		PtpSettings: map[string]string{"clockType": TGM, "clockId[leader]": "123"},
	}
	proc := &ptpProcess{
		nodeProfile: profile,
		clockType:   event.GM,
		ifaces: config.IFaces{
			{Name: "leader", Source: event.GNSS},
			{Name: "follower", Source: event.GNSS},
		},
	}

	dpllProcesses, err := dn.setupDPLL(profile, event.GM, proc)
	require.NoError(t, err)
	require.Len(t, dpllProcesses, 1, "the follower without a clock ID must not inherit the leader's ID")
	require.Equal(t, "leader", dpllProcesses[0].(*dpll.DpllConfig).IFace())
}
