package dpll

import (
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	nl "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/dpll-netlink"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/stretchr/testify/require"
)

type holdoverModelFunc func(time.Duration) (int64, error)

func (model holdoverModelFunc) Estimate(elapsed time.Duration) (int64, error) {
	return model(elapsed)
}

func newEstimatorDPLL(t *testing.T, mode event.ClockType, options ...Option) *DpllConfig {
	t.Helper()
	source := event.GNSS
	if mode == event.TBC {
		source = event.PTP4l
	}
	dpll := NewDpll(1, 100, 100, 40, "estimator-test", []event.EventSource{source}, MOCK, nil,
		0, 0, 0, config.ProcessConfig{ClockType: mode, EventChannel: make(chan event.Event, 64)}, nil, options...)
	dpll.phaseOffset = 3
	dpll.inSpec = true
	dpll.state = event.PTP_HOLDOVER
	dpll.holdoverStop = make(chan struct{})
	t.Cleanup(dpll.ticker.Stop)
	return dpll
}

func TestConstructorEstimatorDrivesBothHoldoverWorkers(t *testing.T) {
	for _, mode := range []event.ClockType{event.GM, event.TBC} {
		t.Run(string(mode), func(t *testing.T) {
			var calls atomic.Int32
			option, err := WithHoldoverModel(holdoverModelFunc(func(elapsed time.Duration) (int64, error) {
				calls.Add(1)
				return 50 + int64(elapsed.Seconds())%3, nil
			}))
			require.NoError(t, err)
			dpll := newEstimatorDPLL(t, mode, option)
			events := make(chan event.Event, 64)
			dpll.processConfig.EventChannel = events
			dpll.MaxInSpecOffset = 100
			dpll.phaseStatus, dpll.frequencyStatus = DPLL_LOCKED_HO_ACQ, DPLL_LOCKED_HO_ACQ
			dpll.stateDecision()
			require.Zero(t, calls.Load(), "locked hardware must not evaluate a model")
			dpll.state = event.PTP_HOLDOVER
			stop := make(chan struct{})
			dpll.holdoverStop = stop
			done := make(chan struct{})
			go func() {
				dpll.holdover(stop)
				close(done)
			}()
			t.Cleanup(func() {
				dpll.Lock()
				dpll.stopHoldover()
				dpll.Unlock()
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Fatal("holdover worker did not terminate")
				}
			})
			deadline := time.NewTimer(3 * time.Second)
			defer deadline.Stop()
			for {
				select {
				case sample := <-events:
					data := sample.Data.(*event.DPLLData)
					if data.Offset == nil || *data.Offset < 50 {
						continue
					}
					require.Equal(t, event.PTP_HOLDOVER, data.State)
					require.False(t, data.OutOfSpec)
					require.Positive(t, calls.Load())
					return
				case <-deadline.C:
					t.Fatal("actual holdover worker did not publish the injected nonlinear estimate")
				}
			}
		})
	}
}

func TestSharedDefaultEstimateRoundingAndModePolicy(t *testing.T) {
	for _, mode := range []event.ClockType{event.GM, event.TBC} {
		for _, sample := range []struct {
			elapsed time.Duration
			offset  int64
		}{{1499 * time.Millisecond, 1}, {1500 * time.Millisecond, 2}, {40 * time.Second, 40}, {41 * time.Second, 41}} {
			dpll := newEstimatorDPLL(t, mode)
			terminal := dpll.advanceHoldover(dpll.holdoverStop, sample.elapsed)
			if sample.offset > 40 && mode == event.GM {
				require.True(t, terminal)
				require.Equal(t, event.PTP_FREERUN, dpll.state)
				require.Equal(t, int64(FaultyPhaseOffset), dpll.phaseOffset)
			} else {
				require.False(t, terminal)
				require.Equal(t, event.PTP_HOLDOVER, dpll.state)
				require.Equal(t, sample.offset, dpll.phaseOffset)
			}
			require.Equal(t, sample.offset <= 40, dpll.inSpec)
		}
	}
}

func TestRelockDiscardsInFlightHoldoverEstimate(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	option, err := WithHoldoverModel(holdoverModelFunc(func(time.Duration) (int64, error) {
		close(started)
		<-release
		return 101, nil // Beyond the GNSS holdover's terminal bound.
	}))
	require.NoError(t, err)
	d := newEstimatorDPLL(t, event.GM, option)
	d.frequencyStatus = DPLL_LOCKED
	stop := d.holdoverStop
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.advanceHoldover(stop, time.Second)
	}()
	<-started
	d.applyStateUpdate([]*nl.DoDeviceGetReply{{ClockID: d.clockId, Type: 1, LockStatus: DPLL_LOCKED}}, nil)
	require.Equal(t, event.PTP_LOCKED, d.PTPState())
	finish()
	<-done
	require.Equal(t, event.PTP_LOCKED, d.PTPState())
	require.EqualValues(t, 3, d.PhaseOffset())
	require.Len(t, d.processConfig.EventChannel, 1, "only the relock may publish")
}

func TestRenewedHoldoverDiscardsRetiredEstimate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		var once sync.Once
		option, err := WithHoldoverModel(holdoverModelFunc(func(time.Duration) (int64, error) {
			once.Do(func() { close(started) })
			<-release
			return 101, nil
		}))
		require.NoError(t, err)
		d := newEstimatorDPLL(t, event.GM, option)
		t.Cleanup(func() {
			d.Lock()
			d.stopHoldover()
			d.Unlock()
			d.workers.Wait()
		})
		d.frequencyStatus = DPLL_LOCKED
		oldStop := d.holdoverStop
		done := make(chan struct{})
		go func() { d.advanceHoldover(oldStop, time.Second); close(done) }()
		<-started
		d.applyStateUpdate([]*nl.DoDeviceGetReply{{ClockID: d.clockId, Type: 1, LockStatus: DPLL_LOCKED}}, nil)
		require.Equal(t, event.PTP_LOCKED, d.PTPState())
		d.applyStateUpdate([]*nl.DoDeviceGetReply{{ClockID: d.clockId, Type: 1, LockStatus: DPLL_HOLDOVER}}, nil)
		d.RLock()
		newStop := d.holdoverStop
		d.RUnlock()
		require.NotNil(t, newStop)
		require.NotEqual(t, oldStop, newStop)
		finish()
		<-done
		require.Equal(t, event.PTP_HOLDOVER, d.PTPState())
		require.EqualValues(t, 3, d.PhaseOffset())
	})
}

func TestSharedEstimatorInjectionValidation(t *testing.T) {
	var typedNil *linearHoldoverModel
	var nilFunction holdoverModelFunc
	for _, model := range []HoldoverModel{nil, typedNil, nilFunction} {
		_, err := WithHoldoverModel(model)
		require.Error(t, err)
	}
	option, err := WithHoldoverModel(holdoverModelFunc(func(time.Duration) (int64, error) { return 59, nil }))
	require.NoError(t, err)
	for _, mode := range []event.ClockType{event.GM, event.TBC} {
		dpll := newEstimatorDPLL(t, mode, nil, option)
		dpll.MaxInSpecOffset = 100
		require.False(t, dpll.advanceHoldover(dpll.holdoverStop, 3*time.Second))
		require.Equal(t, int64(59), dpll.phaseOffset)
	}
}

func TestLegacyEstimatorErrorsAndUnsignedLimits(t *testing.T) {
	for _, mode := range []event.ClockType{event.GM, event.TBC} {
		for _, model := range []HoldoverModel{
			holdoverModelFunc(func(time.Duration) (int64, error) { return 0, errors.New("estimate failed") }),
			holdoverModelFunc(func(time.Duration) (int64, error) { return -1, nil }),
			defaultHoldoverModel(math.MaxUint64, 1),
		} {
			option, err := WithHoldoverModel(model)
			require.NoError(t, err)
			dpll := newEstimatorDPLL(t, mode, option)
			require.True(t, dpll.advanceHoldover(dpll.holdoverStop, time.Second))
			require.Equal(t, event.PTP_FREERUN, dpll.state)
			require.False(t, dpll.inSpec)
		}
		zeroDrift := newEstimatorDPLL(t, mode, func(d *DpllConfig) { d.LocalMaxHoldoverOffSet = 0 })
		require.False(t, zeroDrift.advanceHoldover(zeroDrift.holdoverStop, time.Second))
		require.Zero(t, zeroDrift.phaseOffset)
		negativeElapsed := newEstimatorDPLL(t, mode)
		require.True(t, negativeElapsed.advanceHoldover(negativeElapsed.holdoverStop, -time.Second))
	}
}

func TestSharedEstimatorLegacyTimeoutAndAbsentOffset(t *testing.T) {
	for _, mode := range []event.ClockType{event.GM, event.TBC} {
		var calls atomic.Int32
		option, err := WithHoldoverModel(holdoverModelFunc(func(time.Duration) (int64, error) {
			calls.Add(1)
			return 59, nil
		}))
		require.NoError(t, err)
		disabled := newEstimatorDPLL(t, mode, option)
		disabled.LocalHoldoverTimeout = 0
		disabled.holdover(disabled.holdoverStop)
		require.Zero(t, calls.Load())
		require.Equal(t, event.PTP_FREERUN, disabled.state)
		require.False(t, disabled.inSpec)
		require.Nil(t, disabled.holdoverStop)
		require.Equal(t, int64(FaultyPhaseOffset), disabled.phaseOffset)
		noOffset := newEstimatorDPLL(t, mode, option)
		events := make(chan event.Event, 64)
		noOffset.processConfig.EventChannel = events
		noOffset.flags = FlagNoPhaseOffset
		require.False(t, noOffset.advanceHoldover(noOffset.holdoverStop, time.Second))
		data := (<-events).Data.(*event.DPLLData)
		require.Nil(t, data.Offset)
		require.False(t, data.OutOfSpec)
	}
}
