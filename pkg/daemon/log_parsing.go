package daemon

import (
	"math"
	"slices"
	"strings"
	"time"

	v1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"

	"github.com/golang/glog"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/alias"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
)

func convertParserRoleToMetricsRole(role parserconstants.PTPPortRole) ptpPortRole {
	switch role {
	case parserconstants.PortRoleSlave:
		return SLAVE
	case parserconstants.PortRoleMaster:
		return MASTER
	case parserconstants.PortRolePassive:
		return PASSIVE
	case parserconstants.PortRoleFaulty:
		return FAULTY
	case parserconstants.PortRoleListening:
		return LISTENING
	default:
		return UNKNOWN
	}
}

func convertParserClockStateEventPTPState(clockState parserconstants.ClockState) event.PTPState {
	switch clockState {
	case parserconstants.ClockStateFreeRun:
		return event.PTP_FREERUN
	case parserconstants.ClockStateLocked:
		return event.PTP_LOCKED
	case parserconstants.ClockStateHoldover:
		return event.PTP_HOLDOVER
	}
	return event.PTP_NOTSET
}

func getParser(processName string) parser.MetricsExtractor {
	switch processName {
	case event.Ptp4lProcessName:
		return parser.NewPTP4LExtractor()
	case event.Phc2SysProcessName:
		return parser.NewPhc2SysExtractor()
	case event.Ts2PhcProcessName:
		return parser.NewTS2PHCExtractor()
	case event.ChronydProcessName:
		return parser.NewChronydExtractor()
	default:
		glog.Errorf("No parser available for process: %s", processName)
		return nil
	}
}

// processWithParser uses the new parser-based approach for processes with parsers
func processWithParser(process *ptpProcess, output string) {
	// Extract metrics and events using the parser
	metrics, ptpEvent, err := process.logParser.Extract(output)
	if err != nil {
		glog.Errorf("Failed to extract metrics from %s output: %v", process.name, err)
		return
	}

	process.hasCollectedMetrics = true
	process.forwardSourceData(metrics, ptpEvent)
	// Process metrics if available
	if metrics != nil {
		process.offset = metrics.Offset
		processParsedMetrics(process, metrics)
	}

	// Process PTP events if available
	if ptpEvent != nil {
		processParsedEvent(process, ptpEvent)
	}
}

func processParsedMetrics(process *ptpProcess, ptpMetrics *parser.Metrics) {
	configName := strings.Replace(strings.Replace(process.messageTag, "]", "", 1), "[", "", 1)
	if configName != "" {
		configName = strings.Split(configName, MessageTagSuffixSeperator)[0]
	}

	// ptp4l logs a follower's offset as "master offset ..." with no interface
	// token. Resolve that parser placeholder to the physical follower when known;
	// otherwise do not publish a metric with iface="master".
	var masterIfaceResolved bool
	ptpMetrics.Iface, masterIfaceResolved = resolvePTP4lMasterIface(configName, process.name, ptpMetrics.Iface)

	// Convert interface from possible clock id
	iface := process.ifaces.GetPhcID2IFace(ptpMetrics.Iface)
	if iface != clockRealTime {
		iface = alias.GetAlias(iface)
	}

	// Update PTP metrics using the parsed data. The synthetic master interface
	// is not a valid Prometheus iface label until it resolves to a real follower.
	if masterIfaceResolved {
		updatePTPMetrics(ptpMetrics.Source, process.name, iface, ptpMetrics.Offset, ptpMetrics.MaxOffset, ptpMetrics.FreqAdj, ptpMetrics.Delay)
	}

	// Update clock state metrics if available. BC/OC clock_state is owned by the
	// BCClock state machine (emitted from clockmgr as process="ptp4l"), so the
	// log parser must not also emit it here. The HA phc2sys (clockType SysClock)
	// is likewise owned by clockmgr, which mirrors the composite/E3 state to the
	// CLOCK_REALTIME gauge (see emitOSClockState); excluding it here keeps clockmgr
	// the single writer so the gauge does not go stale when phc2sys stops logging
	// samples on HA dual-down.
	if masterIfaceResolved && ptpMetrics.ClockState != "" &&
		process.clockType != event.BC && process.clockType != event.OC &&
		(process.name != event.Phc2SysProcessName || process.clockType != event.SysClock) &&
		process.sourceQualification == nil {
		updateClockStateMetrics(process.name, iface, string(ptpMetrics.ClockState), ptpMetrics.ServoState)
	}

	// Handle master offset source tracking
	if ptpMetrics.Source == "master" && configName != "" {
		masterOffsetSource.set(configName, process.name)
	}

	// if state is HOLDOVER do not update the state
	state := convertParserClockStateEventPTPState(ptpMetrics.ClockState)

	// TODO: Split metrics handling into process-specific handlers, sharing the
	// threshold rule where needed. Ultimately, forward raw observations and let
	// clock objects own state evaluation, as OsClock already does for phc2sys.
	// transition to FREERUN if offset is outside configured thresholds
	if process.name != event.Phc2SysProcessName && shouldFreeRun(state, ptpMetrics.Offset, process.ptpClockThreshold) {
		state = event.PTP_FREERUN
	}

	switch process.name {
	case event.Ptp4lProcessName:
		if masterIfaceResolved && ptpMetrics.Iface != "" && configName != "" {
			masterOffsetIface.set(configName, ptpMetrics.Iface)
		}

		// sendPtp4lOffsetEvent handles T-BC: windowed offset averaging,
		// rate-limited to 1/sec, using tBCAttributes. It no-ops for simple
		// OC/BC (offsetEventWindow is nil), so we send the event directly below.
		process.sendPtp4lOffsetEvent()
		// Only forward the offset to the BC/OC state machine once the follower
		// interface is known. ptp4l logs the follower's offset as "master
		// offset ..."; until the SLAVE port transition populates slaveIface the
		// resolution above leaves Iface=="master", which is not a real interface
		// and must not become the clock's leading interface.
		if (process.clockType == event.BC || process.clockType == event.OC) && masterIfaceResolved && ptpMetrics.Iface != master {
			select {
			case process.eventCh <- process.profileGeneration.Stamp(event.Event{
				Source:    event.PTP4l,
				CfgName:   configName,
				IFace:     ptpMetrics.Iface,
				ClockType: process.clockType,
				Time:      time.Now().UnixMilli(),
				Data: &event.OffsetData{
					State:  state,
					Offset: int64(ptpMetrics.Offset),
				},
			}):
			default:
			}
		}
	case event.Ts2PhcProcessName:
		// Send event for ts2phc
		eventSource := process.ifaces.GetEventSource(process.ifaces.GetPhcID2IFace(ptpMetrics.Iface))
		// Preserve the state transition when the offset is unavailable, but
		// never convert NaN to an integer or publish it as a measured offset.
		var data event.EventData = &event.StateData{State: state}
		if !math.IsNaN(ptpMetrics.Offset) {
			od := &event.OffsetData{
				State:  state,
				Offset: int64(ptpMetrics.Offset),
			}
			if eventSource == event.GNSS {
				od.NMEALocked = utils.ToPtr(true)
			}
			data = od
		}
		select {
		case process.eventCh <- process.profileGeneration.Stamp(event.Event{
			Source:     event.TS2PHC,
			CfgName:    configName,
			IFace:      ptpMetrics.Iface, // use real interface name in event/log
			ClockType:  process.clockType,
			Time:       time.Now().UnixMilli(),
			WriteToLog: eventSource == event.GNSS,
			Reset:      false,
			Data:       data,
		}):
		default:
		}
	case event.Phc2SysProcessName:
		select {
		case process.eventCh <- process.profileGeneration.Stamp(event.Event{
			Source:    event.PHC2SYS,
			CfgName:   configName,
			IFace:     ptpMetrics.Iface,
			ClockType: process.clockType,
			Time:      time.Now().UnixMilli(),
			Data: &event.OffsetData{
				State:  state,
				Offset: int64(ptpMetrics.Offset),
			},
		}):
		default:
		}
	case event.ChronydProcessName:
		select {
		case process.eventCh <- process.profileGeneration.Stamp(event.Event{
			Source:    event.CHRONYD,
			CfgName:   configName,
			IFace:     ptpMetrics.Iface,
			ClockType: process.clockType,
			Time:      time.Now().UnixMilli(),
			Data: &event.OffsetData{
				State:  state,
				Offset: int64(ptpMetrics.Offset),
			},
		}):
		default:
		}
	}
}

// processParsedEvent handles PTP events extracted by the parser
func processParsedEvent(process *ptpProcess, ptpEvent *parser.PTPEvent) {
	switch process.name {
	case event.Phc2SysProcessName:
		processPhc2sysSelectedSource(process, ptpEvent)
	case event.Ptp4lProcessName:
		processPtp4lEvent(process, ptpEvent)
	case event.Ts2PhcProcessName:
		process.processTS2PhcEvent(ptpEvent)
	}
}

func processPtp4lEvent(process *ptpProcess, ptpEvent *parser.PTPEvent) {
	if ptpEvent.LocalClockSelected && process.sourceQualification != nil {
		masterOffsetIface.set(process.configName, "")
		slaveIface.set(process.configName, "")
		return
	}
	// Update interface role metrics
	if ptpEvent.PortID > 0 && ptpEvent.PortID <= len(process.ifaces) {
		configName := strings.Replace(strings.Replace(process.messageTag, "]", "", 1), "[", "", 1)
		configName = strings.Split(configName, MessageTagSuffixSeperator)[0]

		interfaceName := process.ifaces[ptpEvent.PortID-1].Name
		role := convertParserRoleToMetricsRole(ptpEvent.Role)
		UpdateInterfaceRoleMetrics(process.name, interfaceName, role)
		if configName == "" {
			return
		}

		// Handle role-specific logic
		switch ptpEvent.Role {
		case parserconstants.PortRoleSlave:
			if process.sourceQualification != nil && !slices.Contains(process.tBCAttributes.trIfaceNames, interfaceName) {
				break
			}
			masterOffsetIface.set(configName, interfaceName)
			slaveIface.set(configName, interfaceName)
			deleteMasterPlaceholderMetrics(process.name)
		case parserconstants.PortRoleFaulty, parserconstants.PortRoleListening:
			if process.sourceQualification != nil {
				break
			}
			// The active slave port lost its source: FAULTY = the port/link faulted; LISTENING = the master went away
			// (announce timeout) while the link stayed up. Both mean the servo has no offset to track.
			stateChanged := slaveIface.isFollowerIface(configName, interfaceName)
			sourceIsPtp4l := masterOffsetSource.get(configName) == event.Ptp4lProcessName
			if stateChanged && sourceIsPtp4l {
				// Set fault metrics and clear slave & master offset interfaces
				updatePTPMetrics(master, process.name, masterOffsetIface.get(configName).alias, faultyOffset, faultyOffset, 0, 0)
				updatePTPMetrics(phc, event.Phc2SysProcessName, clockRealTime, faultyOffset, faultyOffset, 0, 0)
				if process.clockType == event.BC || process.clockType == event.OC {
					// Forward the raw fact (source lost) to the BCClock; it owns the
					// LOCKED→HOLDOVER decision and the holdover timer. Do not emit
					// clock_state here — clockmgr emits it from the BCClock verdict.
					select {
					case process.eventCh <- process.profileGeneration.Stamp(event.Event{
						Source:    event.PTP4l,
						CfgName:   configName,
						IFace:     interfaceName,
						ClockType: process.clockType,
						Time:      time.Now().UnixMilli(),
						Data:      &event.OffsetData{SourceLost: true},
					}):
					default:
					}
				} else {
					updateClockStateMetrics(process.name, masterOffsetIface.get(configName).alias, FREERUN, "")
				}
				masterOffsetIface.set(configName, "")
				slaveIface.set(configName, "")
			}
		}
	}
}

// processPhc2sysSelectedSource forwards an HA phc2sys source-selection
// ("selecting X as [out-of-domain] source clock") to the clock pipeline as a
// SelectedSourceData event. The HA clock consumes it to track its active member.
func processPhc2sysSelectedSource(process *ptpProcess, ptpEvent *parser.PTPEvent) {
	if ptpEvent.Iface == "" {
		return
	}
	configName := strings.Replace(strings.Replace(process.messageTag, "]", "", 1), "[", "", 1)
	configName = strings.Split(configName, MessageTagSuffixSeperator)[0]
	if configName == "" {
		return
	}
	select {
	case process.eventCh <- process.profileGeneration.Stamp(event.Event{
		Source:    event.PHC2SYS,
		CfgName:   configName,
		IFace:     ptpEvent.Iface,
		ClockType: process.clockType,
		Time:      time.Now().UnixMilli(),
		Data:      &event.SelectedSourceData{IFace: ptpEvent.Iface},
	}):
	default:
	}
}

// shouldFreeRun returns true if we’re not already in HOLDOVER or FREERUN
// and the current offset breaches maxOffsetThreshold: abs(offset) >= maxOffsetThreshold.
func shouldFreeRun(
	currentState event.PTPState,
	rawOffset float64,
	th *v1.PtpClockThreshold,
) bool {
	if currentState == event.PTP_HOLDOVER || currentState == event.PTP_FREERUN {
		return false
	}

	return math.Abs(rawOffset) >= float64(th.MaxOffsetThreshold)
}
