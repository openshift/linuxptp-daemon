package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
)

// TestProcessParsedMetrics_CLOCKREALTIMEOwnership verifies which clock types let
// the phc2sys log parser write clock_state{process="phc2sys",iface="CLOCK_REALTIME"}.
//
// clockmgr owns this series for BC/OC (as process="ptp4l") and, per OCPBUGS-149648,
// for HA (clockType SysClock), where it mirrors the composite/E3 state. The log
// parser must therefore skip BC/OC/SysClock. GM and T-BC are not HA and keep a
// live phc2sys log stream, so the parser remains their writer.
func TestProcessParsedMetrics_CLOCKREALTIMEOwnership(t *testing.T) {
	InitializeOffsetMaps()
	for _, tt := range []struct {
		clockType  event.ClockType
		wantWrites bool
	}{
		{event.GM, true},         // GM phc2sys keeps logging CLOCK_REALTIME: parser writes.
		{event.TBC, true},        // T-BC phc2sys (clockType T-BC) also logs: parser writes.
		{event.SysClock, false},  // HA phc2sys: clockmgr owns the series (the fix).
		{event.BC, false},        // Pre-existing: clockmgr owns BC clock_state.
		{event.OC, false},        // Pre-existing: clockmgr owns OC clock_state.
		{event.ClockUnset, true}, // No clock type: unchanged default (parser writes).
	} {
		t.Run(string(tt.clockType)+"/"+boolName(tt.wantWrites), func(t *testing.T) {
			previousNodeName := NodeName
			NodeName = "clock-realtime-ownership-" + string(tt.clockType)
			labels := []string{event.Phc2SysProcessName, NodeName, clockRealTime}
			ClockState.DeleteLabelValues(labels...)
			t.Cleanup(func() {
				ClockState.DeleteLabelValues(labels...)
				NodeName = previousNodeName
			})

			process := &ptpProcess{
				ExecProcess:       ExecProcess{name: event.Phc2SysProcessName, eventCh: make(chan event.Event, 10)},
				clockType:         tt.clockType,
				ptpClockThreshold: &ptpv1.PtpClockThreshold{MaxOffsetThreshold: 100},
			}
			processParsedMetrics(process, &parser.Metrics{
				Iface:      clockRealTime,
				Offset:     10,
				ClockState: constants.ClockStateLocked,
			})

			wrote := ClockState.DeleteLabelValues(labels...)
			assert.Equal(t, tt.wantWrites, wrote,
				"clockType %s: parser writing CLOCK_REALTIME clock_state = %v, want %v", tt.clockType, wrote, tt.wantWrites)
		})
	}
}

func boolName(b bool) string {
	if b {
		return "writes"
	}
	return "excluded"
}
