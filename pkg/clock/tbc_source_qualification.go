package clock

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/golang/glog"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
)

var sourceGeneration atomic.Uint64

// PTPPortSource identifies a physical upstream PTP port. Other input kinds can
// implement utils.QualificationSource without depending on PTP port names.
type PTPPortSource struct {
	Port string
}

// Equal reports whether other identifies the same PTP port.
func (s PTPPortSource) Equal(other utils.QualificationSource) bool {
	port, ok := other.(PTPPortSource)
	return ok && s.Port == port.Port
}

// String returns the PTP port's interface name.
func (s PTPPortSource) String() string { return s.Port }

type ptpSourceQualification struct {
	state                   *utils.QualificationState
	configuredUpstreamPorts []string
	lastSelectedPort        string
	available               bool // Remains true across port changes until the source is lost.
	generation              uint64
	observed                bool
	apply                   func(bool) error
}

// A blocked hardware write must not stall the clock loop or reorder transitions.
type sourceActions struct {
	mu      sync.Mutex
	pending []bool
	done    chan struct{}
}

const maxPendingSourceActions = 100

func (c *TBC) enqueueSourceAction(qualified bool) {
	apply := c.ptpSource.apply
	if apply == nil {
		return
	}
	a := &c.sourceActions
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.pending) >= maxPendingSourceActions {
		glog.Errorf("source action queue full for %s: dropping qualified=%t", c.cfgName, qualified)
		return
	}
	a.pending = append(a.pending, qualified)
	if a.done != nil {
		return
	}
	a.done = make(chan struct{})
	go a.run(c.cfgName, apply)
}

func (a *sourceActions) run(cfgName string, apply func(bool) error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for len(a.pending) > 0 {
		next := a.pending[0]
		a.pending = a.pending[1:]
		a.mu.Unlock()
		if err := apply(next); err != nil {
			glog.Errorf("source action for %s qualified=%t: %v", cfgName, next, err)
		}
		a.mu.Lock()
	}
	close(a.done)
	a.done = nil
}

// DrainSourceActions skips queued enables but preserves losses on exit or retirement.
func (c *TBC) DrainSourceActions() {
	a := &c.sourceActions
	a.mu.Lock()
	a.pending = slices.DeleteFunc(a.pending, func(enable bool) bool { return enable })
	a.mu.Unlock()
	c.WaitSourceActions()
}

// WaitSourceActions joins the current batch without holding the clock manager lock.
func (c *TBC) WaitSourceActions() {
	a := &c.sourceActions
	a.mu.Lock()
	done := a.done
	a.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (qlf *ptpSourceQualification) resetGeneration() {
	qlf.state.Reset()
	qlf.available = false
	qlf.generation = sourceGeneration.Add(1)
	qlf.observed = false
}

// EndSourceRun revokes the exited run. Its caller must finish terminal loss
// outside the clock loop, before ptp4l resets its pins or restarts.
func (c *TBC) EndSourceRun(generation uint64) (string, func()) {
	qlf := c.ptpSource
	if qlf == nil || qlf.generation != generation {
		return "", nil
	}
	qlf.resetGeneration()
	c.evaluateState(nil)
	return qlf.lastSelectedPort, func() {
		c.DrainSourceActions()
		if qlf.apply != nil {
			if err := qlf.apply(false); err != nil {
				glog.Errorf("terminal source loss for %s: %v", c.cfgName, err)
			}
		}
	}
}

func (qlf *ptpSourceQualification) source() utils.QualificationSource {
	if qlf.lastSelectedPort == "" {
		return nil
	}
	return PTPPortSource{Port: qlf.lastSelectedPort}
}

// ConfigureSourceQualification installs the upstream policy before processes start.
func (c *TBC) ConfigureSourceQualification(configuredUpstreamPorts []string, policy utils.QualificationConfig, apply func(bool) error) (uint64, error) {
	state, err := utils.NewQualificationState(policy)
	if err == nil && len(configuredUpstreamPorts) == 0 {
		err = fmt.Errorf("source qualification requires upstream TR ports")
	}
	c.sourceActions.mu.Lock()
	defer c.sourceActions.mu.Unlock()
	if c.sourceActions.done != nil {
		return 0, fmt.Errorf("source hardware actions still running for %s", c.cfgName)
	}
	c.ptpSource = nil
	if err != nil {
		return 0, err
	}
	generation := sourceGeneration.Add(1)
	c.ptpSource = &ptpSourceQualification{
		state: state, configuredUpstreamPorts: slices.Clone(configuredUpstreamPorts), generation: generation, apply: apply,
	}
	return generation, nil
}

// SourceQualification returns clock-owned upstream readiness, independently of aggregate InSync.
func (c *TBC) SourceQualification(cfg string) (event.SourceQualification, bool) {
	qlf := c.ptpSource
	if qlf == nil || cfg != c.cfgName {
		return event.SourceQualification{}, false
	}
	return event.SourceQualification{SourceType: event.PTP4l, IFace: qlf.lastSelectedPort, Generation: qlf.generation,
		QualificationResult: utils.QualificationResult{Source: qlf.source(), Qualified: qlf.state.Qualified()}}, true
}

// ObserveSource evaluates a raw observation and queues hardware transitions in order.
func (c *TBC) ObserveSource(ev event.Event, observation *event.PTPSourceObservation) event.SourceQualification {
	qlf := c.ptpSource
	if qlf == nil || ev.Source != event.PTP4l || ev.CfgName != c.cfgName || observation.Generation != qlf.generation {
		return event.SourceQualification{}
	}
	wasAvailable := qlf.available
	var result utils.QualificationResult
	var disqualifyingOffset *float64
	switch {
	case observation.SourceLost:
		qlf.available = false
		result = qlf.state.Reset()
	case observation.PortRole != nil:
		role := *observation.PortRole
		if !slices.Contains(qlf.configuredUpstreamPorts, ev.IFace) || role != parserconstants.PortRoleSlave {
			return event.SourceQualification{}
		}
		if qlf.lastSelectedPort == ev.IFace && qlf.available {
			return event.SourceQualification{}
		}
		previousPort := qlf.lastSelectedPort
		qlf.lastSelectedPort = ev.IFace
		d := c.GetData(event.PTP4l)
		if qlf.available {
			// A port switch without source loss continues the same servo stream.
			qlf.state.SwitchSource(qlf.source())
			for _, detail := range d.Details {
				if detail.IFace == previousPort {
					detail.IFace = ev.IFace
				}
			}
			result = utils.QualificationResult{Source: qlf.source(), Qualified: qlf.state.Qualified()}
		} else {
			qlf.available = true
			d.Details = nil
			d.Window = utils.NewWindow(event.WindowSize)
			result = qlf.state.Reset()
		}
	default:
		if observation.ServoState == "" || (ev.IFace != "" && ev.IFace != "master" && ev.IFace != qlf.lastSelectedPort) {
			return event.SourceQualification{}
		}
		result = qlf.state.Evaluate(utils.QualificationSample{Source: qlf.source(), Offset: observation.Offset, ServoState: observation.ServoState,
			SourceAvailable: qlf.available && (observation.ServoState == "s2" || observation.ServoState == "s3")})
		if result.Changed && !result.Qualified {
			disqualifyingOffset = &observation.Offset
		}
	}
	if observation.ClockID != "" {
		c.leadingClockData.clockID = observation.ClockID
	}
	inputChanged := !qlf.observed || result.Changed
	qlf.observed = true
	decision := event.SourceQualification{SourceType: event.PTP4l, IFace: qlf.lastSelectedPort, Generation: qlf.generation, QualificationResult: result}
	if result.Changed || qlf.available != wasAvailable || observation.SourceLost {
		c.evaluateState(disqualifyingOffset)
	}
	if inputChanged {
		if result.Changed {
			glog.Infof("PTPSourceQualified config=%s port=%s qualified=%t reason=%q samples=%d", c.cfgName, decision.IFace, result.Qualified, result.Reason, result.Samples)
		}
		c.enqueueSourceAction(result.Qualified)
	}
	return decision
}
