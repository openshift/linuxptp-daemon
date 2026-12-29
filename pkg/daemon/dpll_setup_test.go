package daemon

import (
	"testing"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/stretchr/testify/require"
)

func TestHardwareConfigInterfaceForTs2PhcMatchesByPHC(t *testing.T) {
	ts2phcIface := config.Iface{Name: "eth3", PhcId: "/dev/ptp0", Source: event.GNSS}
	hardwareConfigIfaces := config.IFaces{{Name: "hardware-eno1", PhcId: "/dev/ptp0", Source: event.PTP4l}}

	matched, ok := hardwareConfigInterfaceForTs2Phc(ts2phcIface, hardwareConfigIfaces)
	require.True(t, ok)
	require.Equal(t, "hardware-eno1", matched.Name)

	clockID, err := dpllClockIDForInterface(map[string]string{"clockId[hardware-eno1]": "456"}, matched.Name)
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
