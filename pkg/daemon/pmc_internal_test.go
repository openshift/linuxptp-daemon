package daemon

import (
	expect "github.com/google/goexpect"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/protocol"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
)

// NewTestPMCProcess creates a PMCProcess with injectable dependencies for testing.
func NewTestPMCProcess(
	configFileName, clockType string,
	getMonitorFn func(string) (*expect.GExpect, <-chan error, error),
) *PMCProcess {
	return &PMCProcess{
		configFileName:    configFileName,
		messageTag:        "[" + configFileName + ":{level}]",
		monitorParentData: true,
		parentDSCh:        make(chan protocol.ParentDataSet, 10),
		clockType:         clockType,
		exitCh:            make(chan struct{}, 1),
		getMonitorFn: func(cfg string, _ <-chan struct{}) (*expect.GExpect, <-chan error, error) {
			exp, result, err := getMonitorFn(cfg)
			if err != nil {
				return exp, result, err
			}
			return exp, utils.ExpectCompletion(result), nil
		},
	}
}
