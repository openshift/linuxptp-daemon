package dpll_test

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clock"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clockmgr"
	nl "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/dpll-netlink"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/testhelpers"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/dpll"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	clockid    = 123454566
	id         = 123456
	moduleName = "test"
)

func TestMain(m *testing.M) {
	teardownTests := testhelpers.SetupTests()
	defer teardownTests()
	os.Exit(m.Run())
}

type DpllTestCase struct {
	reply                     *nl.DoDeviceGetReply
	sourceLost                bool
	source                    event.EventSource
	offset                    int64
	expectedIntermediateState event.PTPState
	expectedState             event.PTPState
	sleep                     time.Duration
	expectedPhaseStatus       int64
	expectedPhaseOffset       int64
	expectedFrequencyStatus   int64
	expectedInSpecState       bool
	desc                      string
}

// mode 1: "manual",	2: "automatic", 3: "holdover", 4: "freerun",
// 1: "unlocked", 2: "locked", 3: "locked-ho-acquired", 4: "holdover"
func getTestData(source event.EventSource, pinType uint32) []DpllTestCase {
	return []DpllTestCase{{
		reply: &nl.DoDeviceGetReply{
			ID:            id,
			ModuleName:    moduleName,
			Mode:          1,
			ModeSupported: []uint32{0},
			LockStatus:    3, //LHAQ,
			ClockID:       clockid,
			Type:          2, //1 pps 2 eec
		},
		sourceLost:                false,
		source:                    source,
		offset:                    dpll.FaultyPhaseOffset,
		expectedIntermediateState: event.PTP_FREERUN,
		expectedState:             event.PTP_FREERUN,
		expectedPhaseStatus:       0, //no phase status event for eec
		expectedPhaseOffset:       dpll.FaultyPhaseOffset * 1000000,
		expectedFrequencyStatus:   3, // LHAQ
		expectedInSpecState:       false,
		desc:                      fmt.Sprintf("1.LHAQ frequency status, unknown Phase status : pin %d ", pinType),
	}, {
		reply: &nl.DoDeviceGetReply{
			ID:            id,
			ModuleName:    moduleName,
			Mode:          1,
			ModeSupported: []uint32{0},
			LockStatus:    3, //LHAQ,
			ClockID:       clockid,
			Type:          1, //1 pps 2 eec
		},
		sourceLost:                false,
		source:                    source,
		offset:                    1,
		expectedIntermediateState: event.PTP_LOCKED,
		expectedState:             event.PTP_LOCKED,
		expectedPhaseStatus:       3, //no phase status event for eec
		expectedPhaseOffset:       50,
		expectedFrequencyStatus:   3, // LHAQ
		expectedInSpecState:       true,
		desc:                      fmt.Sprintf("2. with LHAQ frequency status, reading phase status  : pin %d ", pinType),
	},
		{
			reply: &nl.DoDeviceGetReply{
				ID:            id,
				ModuleName:    moduleName,
				Mode:          1,
				ModeSupported: []uint32{0},
				LockStatus: func() uint32 {
					if pinType == 2 {
						return 4 // holdover
					} else {
						return 4 // holdover
					}
				}(), // holdover,
				ClockID: clockid,
				Type:    pinType, //1 pps 2 eec
			},
			sourceLost:                true,
			sleep:                     2,
			source:                    source,
			offset:                    1,
			expectedIntermediateState: event.PTP_HOLDOVER,
			expectedState:             event.PTP_FREERUN,
			expectedPhaseStatus: func() int64 {
				if pinType == 2 {
					return 3 // LHAQ
				} else {
					return 4 // holdover
				}
			}(), //no phase status event for eec
			expectedPhaseOffset: dpll.FaultyPhaseOffset * 1000000,
			expectedFrequencyStatus: func() int64 {
				if pinType == 2 {
					return 4
				} else {
					return 3
				}
			}(), // holdover to free run
			expectedInSpecState: func() bool {
				if pinType == 2 {
					return false
				} else {
					return true
				}
			}(),
			desc: fmt.Sprintf("3. Holdover frequency/Phase status status times out in 1sec  : pin %d ", pinType),
		},
		{
			reply: &nl.DoDeviceGetReply{
				ID:            id,
				ModuleName:    moduleName,
				Mode:          1,
				ModeSupported: []uint32{0},
				LockStatus:    4, // holdover,
				ClockID:       clockid,
				Type:          pinType, //1 pps 2 eec
			},
			sourceLost:                true,
			sleep:                     2,
			source:                    source,
			offset:                    6,
			expectedIntermediateState: event.PTP_FREERUN,
			expectedState:             event.PTP_FREERUN,
			expectedPhaseStatus: func() int64 {
				if pinType == 2 {
					return 3
				} else {
					return 4
				}
			}(), //no phase status event for eec
			expectedPhaseOffset: dpll.FaultyPhaseOffset * 1000000,
			expectedFrequencyStatus: func() int64 {
				if pinType == 2 {
					return 4
				} else {
					return 3
				}
			}(),
			expectedInSpecState: func() bool {
				if pinType == 2 {
					return false
				} else {
					return true
				}
			}(),
			desc: fmt.Sprintf("4.Out of holdover state.or stays in free run for pps , gns:=declare outofSpec Freerun within a sec : pin %d ", pinType),
		},
	}
}

func TestDpllConfig_GNSS(t *testing.T) {
	synctest.Test(t, testDpllConfigGNSS)
}

func testDpllConfigGNSS(t *testing.T) {
	dpll.MockDpllReplies = make(chan *nl.DoDeviceGetReply, 1)
	eventChannel := make(chan event.Event, 10)
	d := dpll.NewDpll(clockid, 10, 2, 5, "ens01",
		[]event.EventSource{event.GNSS}, dpll.MOCK, map[string]map[string]string{}, 0, 0, 0,
		config.ProcessConfig{
			ClockType:       "GM",
			ConfigName:      "test",
			EventChannel:    eventChannel,
			GMThreshold:     config.Threshold{Max: 100}, // non-zero Max: isOffsetInRange now does abs(offset) < Max (strict)
			InitialPTPState: event.PTP_FREERUN,
		}, &ptpv1.PtpProfile{})
	nextSample := func(deadline <-chan time.Time) *event.DPLLData {
		select {
		case ev := <-eventChannel:
			return ev.Data.(*event.DPLLData)
		case <-deadline:
			t.Fatal("timed out waiting for a DPLL sample")
			return nil
		}
	}
	for index, tt := range getTestData(event.GNSS, 2) {
		// The ticker and timeout can both publish before the next notification.
		synctest.Wait()
		for len(eventChannel) > 0 {
			<-eventChannel
		}
		d.SetSourceLost(tt.sourceLost)
		d.SetPhaseOffset(tt.expectedPhaseOffset)
		if index == 2 {
			tt.expectedState = event.PTP_HOLDOVER
			tt.expectedPhaseOffset = 10 * 1000000
		}
		if index == 3 {
			tt.expectedIntermediateState = event.PTP_HOLDOVER
		}
		dpll.MockDpllReplies <- tt.reply
		d.MonitorDpllMock()
		deadline := time.After(5 * time.Second)
		sample := nextSample(deadline)
		require.Equal(t, tt.expectedIntermediateState, sample.State, tt.desc)
		for sample.State != tt.expectedState || sample.OutOfSpec == tt.expectedInSpecState {
			sample = nextSample(deadline)
		}
		assert.Equal(t, tt.expectedPhaseStatus, *sample.PhaseStatus, tt.desc)
		assert.Equal(t, tt.expectedFrequencyStatus, *sample.FrequencyStatus, tt.desc)
		assert.Equal(t, tt.expectedPhaseOffset/1000000, *sample.Offset, tt.desc)
		assert.Equal(t, tt.expectedInSpecState, !sample.OutOfSpec)
	}
}

func TestDpllConfig_PPS(t *testing.T) {
	dpll.MockDpllReplies = make(chan *nl.DoDeviceGetReply, 1)
	assert.True(t, dpll.MockDpllReplies != nil)
	eChannel := make(chan event.Event, 10)
	// event has to be running before dpll is started
	eventProcessor := clockmgr.Init("node", eChannel, nil, nil, nil, nil)
	eventChannel := make(chan event.Event, 10)
	d := dpll.NewDpll(clockid, 10, 2, 5, "ens01",
		[]event.EventSource{event.GNSS}, dpll.MOCK, map[string]map[string]string{}, 0, 0, 0,
		config.ProcessConfig{
			ClockType:       "GM",
			ConfigName:      "test",
			EventChannel:    eventChannel,
			GMThreshold:     config.Threshold{Max: 100}, // non-zero Max: isOffsetInRange now does abs(offset) < Max (strict)
			InitialPTPState: event.PTP_FREERUN,
		}, &ptpv1.PtpProfile{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go eventProcessor.ProcessEvents(ctx)

	fmt.Println("starting Mock replies ")
	for _, tt := range getTestData(event.PPS, 1) {
		d.SetSourceLost(tt.sourceLost)
		d.SetPhaseOffset(tt.expectedPhaseOffset)
		d.SetDependsOn([]event.EventSource{tt.source})
		dpll.MockDpllReplies <- tt.reply
		d.MonitorDpllMock()
		time.Sleep(tt.sleep * time.Second)
		assert.Equal(t, tt.expectedPhaseStatus, d.PhaseStatus(), tt.desc)
		assert.Equal(t, tt.expectedFrequencyStatus, d.FrequencyStatus(), tt.desc)
		assert.Equal(t, tt.expectedPhaseOffset/1000000, d.PhaseOffset(), tt.desc)
		assert.Equal(t, tt.expectedState, d.PTPState(), tt.desc)
		assert.Equal(t, tt.expectedInSpecState, d.InSpec(), tt.desc)

	}
}

func TestDpllConfig_Partial(t *testing.T) {
	dpll.MockDpllReplies = make(chan *nl.DoDeviceGetReply, 1)
	assert.True(t, dpll.MockDpllReplies != nil)
	eChannel := make(chan event.Event, 10)
	// event has to be running before dpll is started
	eventProcessor := clockmgr.Init("node", eChannel, nil, nil, nil, nil)
	eventChannel := make(chan event.Event, 10)
	d := dpll.NewDpll(clockid, 10, 2, 5, "ens01",
		[]event.EventSource{event.GNSS}, dpll.MOCK, map[string]map[string]string{}, 0, 0, dpll.FlagOnlyPhaseStatus,
		config.ProcessConfig{
			ClockType:       "GM",
			ConfigName:      "test",
			EventChannel:    eventChannel,
			GMThreshold:     config.Threshold{},
			InitialPTPState: event.PTP_FREERUN,
		}, &ptpv1.PtpProfile{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go eventProcessor.ProcessEvents(ctx)

	fmt.Println("starting Mock replies ")
	// Test with a state that gives PhaseStatus LHAQ
	reply := &nl.DoDeviceGetReply{
		ID:            id,
		ModuleName:    moduleName,
		Mode:          1,
		ModeSupported: []uint32{0},
		LockStatus:    2, // locked,
		ClockID:       clockid,
		Type:          1, // pps
	}
	d.SetSourceLost(false)
	d.SetPhaseOffset(clock.FaultyPhaseOffset) // Ignored due to flag but set anyway
	d.SetDependsOn([]event.EventSource{event.GNSS})
	dpll.MockDpllReplies <- reply
	d.MonitorDpllMock()

	assert.Equal(t, int64(2), d.PhaseStatus(), "phase status should be locked")
	assert.Equal(t, event.PTP_LOCKED, d.PTPState(), "state should be locked based only on phase status")
}

func TestSysfs(t *testing.T) {
	//indexStr := fmt.Sprintf("/sys/class/net/%s/ifindex", "lo")
	//fContent, err := os.ReadFile(indexStr)
	//assert.Nil(t, err)
	fcontentStr := strings.ReplaceAll("-26644444444444444", "\n", "")
	index, err2 := strconv.ParseInt(fcontentStr, 10, 64)
	assert.Nil(t, err2)
	assert.GreaterOrEqual(t, index, int64(-26644444444444444))
}

type dpllTestCase struct {
	localMaxHoldoverOffSet uint64
	localHoldoverTimeout   uint64
	maxInSpecOffset        uint64
	expectedSlope          float64
	expectedTimeout        int64
}

func TestSlopeAndTimer(t *testing.T) {

	testCase := []dpllTestCase{
		{
			localMaxHoldoverOffSet: 6000,       // in ns
			localHoldoverTimeout:   100,        // in sec
			maxInSpecOffset:        100,        // in ns
			expectedSlope:          6000 / 100, // 60ns rate of change
			expectedTimeout:        2,          // 100/60 = 2 sec (maxInSpecOffset /slope)
		},
	}
	for _, tt := range testCase {
		d := dpll.NewDpll(100, tt.localMaxHoldoverOffSet, tt.localHoldoverTimeout, tt.maxInSpecOffset,
			"test", []event.EventSource{}, dpll.MOCK, map[string]map[string]string{}, 0, 0, 0, config.ProcessConfig{}, &ptpv1.PtpProfile{})
		assert.Equal(t, tt.localMaxHoldoverOffSet, d.LocalMaxHoldoverOffSet, "localMaxHoldover offset")
		assert.Equal(t, tt.localHoldoverTimeout, d.LocalHoldoverTimeout, "Local holdover timeout")
		assert.Equal(t, tt.maxInSpecOffset, d.MaxInSpecOffset, "Max In Spec Offset")
		assert.Equal(t, tt.expectedTimeout, d.Timer(), "Timer in secs")
		assert.Equal(t, tt.expectedSlope, d.Slope(), "Slope")
	}
}
