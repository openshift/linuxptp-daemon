package process

import (
	"context"
	"fmt"
	"sync"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
)

// Action is an enumeration for process control operations.
type Action int

// Action enumeration for process control operations.
const (
	ActionStart   Action = iota // launch the process
	ActionStop                  // gracefully stop the process
	ActionRestart               // stop then start
	ActionEnable
	ActionDisable
	ActionRecover // retry a failed start or unexpected exit on the reconciliation tick
)

// State is an enumeration for lifecycle stages of a process.
type State int

// process.State enumeration for lifecycle stages of a process.
const (
	// Created but no actions have been applied
	Created State = iota
	// Process amanger has requested a start but the process is not yet running.
	Starting
	// Process and all go routines are running and no further actions have been requested
	Running
	// Process manager has requested stop but process or other goroutines have not exited yet
	Stopping
	// Stopped by process manager
	Stopped
	// Process exited early
	Dead
)

// String returns the string representation of the State.
func (s State) String() string {
	switch s {
	case Created:
		return "Created"
	case Starting:
		return "Starting"
	case Running:
		return "Running"
	case Stopping:
		return "Stopping"
	case Stopped:
		return "Stopped"
	case Dead:
		return "Dead"
	default:
		return fmt.Sprintf("ProcessState(%d)", int(s))
	}
}

// MarkDead records a failed start while holding the mutex that protects state.
func MarkDead(mu sync.Locker, state *State) {
	mu.Lock()
	defer mu.Unlock()
	if *state != Running && *state != Stopping {
		*state = Dead
	}
}

// Process represents a manageable PTP process with lifecycle control and event-driven conditions.
type Process interface {
	Name() string
	ConfigName() string
	Start(ctx context.Context) error
	Stop() error
	MarkDead() // record a failed start unless the process is running or stopping
	Conditions() map[Action]Condition
	State() State
	Profile() *ptpv1.PtpProfile    // Should go away
	ClockType() event.ClockType    // Should go away
	DependentProcesses() []Process // Should go away
	SyncInitialState()
}
