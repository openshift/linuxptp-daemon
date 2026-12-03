package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/alias"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/network"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/synce"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"

	"github.com/golang/glog"

	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
)

// predefined config section names
const (
	GlobalSectionName  = "[global]"
	NmeaSectionName    = "[nmea]"
	UnicastSectionName = "[unicast_master_table]"
)

// cliArgsSlaveFlagsRegex matches --slaveOnly or --clientOnly with value 1 in command-line arguments
var cliArgsSlaveFlagsRegex = regexp.MustCompile(`--(slaveOnly|clientOnly)(\s+1|=1)(\s|$)`)

// LinuxPTPUpdate controls whether to update linuxPTP conf
// and contains linuxPTP conf to be updated. It's rendered
// and passed to linuxptp instance by daemon.
type LinuxPTPConfUpdate struct {
	mu sync.Mutex // config writers, apply and HardwareConfig reconciliation share the desired profiles

	UpdateCh               chan bool
	NodeProfiles           []ptpv1.PtpProfile
	appliedNodeProfileJSON []byte
	defaultPTP4lConfig     []byte
}

// TriggerRestartForHardwareChange implements HardwareConfigRestartTrigger interface
// This triggers the same restart mechanism used for PtpConfig changes
func (l *LinuxPTPConfUpdate) TriggerRestartForHardwareChange() error {
	glog.Info("Triggering PTP restart due to hardware configuration change")

	// Send the same signal that PtpConfig changes use
	select {
	case l.UpdateCh <- true:
		glog.Info("Successfully sent restart signal for hardware configuration change")
		return nil
	default:
		// Channel might be full, this shouldn't normally happen but handle gracefully
		glog.Warning("UpdateCh channel is full, restart signal may be delayed")
		go func() {
			l.UpdateCh <- true
		}()
		return nil
	}
}

// GetCurrentPTPProfiles implements HardwareConfigRestartTrigger interface
// Returns the names of currently active PTP profiles
func (l *LinuxPTPConfUpdate) GetCurrentPTPProfiles() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.NodeProfiles == nil {
		return []string{}
	}

	profileNames := make([]string, 0, len(l.NodeProfiles))
	for _, profile := range l.NodeProfiles {
		if profile.Name != nil {
			profileNames = append(profileNames, *profile.Name)
		}
	}

	glog.Infof("Current active PTP profiles: %v", profileNames)
	return profileNames
}

func (l *LinuxPTPConfUpdate) profilesSnapshot() []ptpv1.PtpProfile {
	l.mu.Lock()
	defer l.mu.Unlock()
	profiles := make([]ptpv1.PtpProfile, len(l.NodeProfiles))
	for i := range l.NodeProfiles {
		l.NodeProfiles[i].DeepCopyInto(&profiles[i])
	}
	return profiles
}

type ptp4lConfOption struct {
	key   string
	value string
}

type ptp4lConfSection struct {
	sectionName string
	options     []ptp4lConfOption
}

// Ptp4lConf is a structure to represent a parsed ptpconfig,
// which can then be rendered to a string again.
type Ptp4lConf struct {
	sections         []ptp4lConfSection
	profile_name     string
	clock_type       event.ClockType
	gnss_serial_port string // gnss serial port
}

func (conf *Ptp4lConf) getPtp4lConfOptionOrEmptyString(sectionName string, key string) (string, bool) {
	for _, section := range conf.sections {
		if section.sectionName == sectionName {
			for _, option := range section.options {
				if option.key == key {
					return option.value, true
				}
			}
		}
	}

	return "", false
}

func (conf *Ptp4lConf) setPtp4lConfOption(sectionName string, key string, value string, overwrite bool) {
	var updatedSection ptp4lConfSection
	index := -1
	for i, section := range conf.sections {
		if section.sectionName == sectionName {
			updatedSection = section
			index = i
		}
	}
	if index < 0 {
		newSectionOptions := make([]ptp4lConfOption, 0)
		updatedSection = ptp4lConfSection{options: newSectionOptions, sectionName: sectionName}
		index = len(conf.sections)
		conf.sections = append(conf.sections, updatedSection)
	}

	//Stop now if initializing section without option
	if key == "" {
		return
	}
	found := false
	if overwrite {
		for i := range updatedSection.options {
			if updatedSection.options[i].key == key {
				updatedSection.options[i] = ptp4lConfOption{key: key, value: value}
				found = true
			}
		}
	}
	// Append unless already overwrote it.
	if !found {
		updatedSection.options = append(updatedSection.options, ptp4lConfOption{key: key, value: value})
	}

	//Update section in conf
	conf.sections[index] = updatedSection
}

func NewLinuxPTPConfUpdate() (*LinuxPTPConfUpdate, error) {
	if _, err := os.Stat(PTP4L_CONF_FILE_PATH); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("ptp.conf file doesn't exist")
		} else {
			return nil, fmt.Errorf("unknow error searching for the %s file: %v", PTP4L_CONF_FILE_PATH, err)
		}
	}

	defaultPTP4lConfig, err := os.ReadFile(PTP4L_CONF_FILE_PATH)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %v", PTP4L_CONF_FILE_PATH, err)
	}
	return &LinuxPTPConfUpdate{UpdateCh: make(chan bool, 10), defaultPTP4lConfig: defaultPTP4lConfig}, nil
}

// UpdateConfig updates the PTP configuration from the provided JSON.
// If ptpAuthUpdated is true, the configuration will be reapplied even if the JSON hasn't changed.
// This is used when security files (sa_file) have been updated and PTP processes need to restart.
func (l *LinuxPTPConfUpdate) UpdateConfig(nodeProfilesJSON []byte, ptpAuthUpdated bool) error {
	l.mu.Lock()
	changed, err := l.setProfiles(nodeProfilesJSON, ptpAuthUpdated)
	l.mu.Unlock()
	if changed {
		l.UpdateCh <- true
	}
	return err
}

func (l *LinuxPTPConfUpdate) setProfiles(nodeProfilesJSON []byte, ptpAuthUpdated bool) (bool, error) {
	jsonChanged := !bytes.Equal(l.appliedNodeProfileJSON, nodeProfilesJSON)

	if !jsonChanged && !ptpAuthUpdated {
		glog.Info("UpdateConfig: config unchanged, skipping update")
		return false, nil
	}

	if ptpAuthUpdated {
		glog.Info("UpdateConfig: security files changed, forcing update")
	}

	if nodeProfiles, ok := tryToLoadConfig(nodeProfilesJSON); ok {
		glog.Infof("load profiles: %d profiles loaded", len(nodeProfiles))
		l.appliedNodeProfileJSON = bytes.Clone(nodeProfilesJSON)
		l.NodeProfiles = nodeProfiles
		return true, nil
	}

	if nodeProfiles, ok := tryToLoadOldConfig(nodeProfilesJSON); ok {
		// Support empty old config
		// '{"name":null,"interface":null}'
		if nodeProfiles[0].Name == nil || nodeProfiles[0].Interface == nil {
			glog.Infof("Skip no profile %+v", nodeProfiles[0])
			return false, nil
		}

		glog.Info("load profiles using old method")
		l.appliedNodeProfileJSON = bytes.Clone(nodeProfilesJSON)
		l.NodeProfiles = nodeProfiles
		return true, nil
	}

	return false, fmt.Errorf("unable to load profile config")
}

// Try to load the multiple policy config
func tryToLoadConfig(nodeProfilesJSON []byte) ([]ptpv1.PtpProfile, bool) {
	ptpConfig := []ptpv1.PtpProfile{}
	err := json.Unmarshal(nodeProfilesJSON, &ptpConfig)
	if err != nil {
		return nil, false
	}

	return ptpConfig, true
}

// For backward compatibility we also try to load the one policy scenario
func tryToLoadOldConfig(nodeProfilesJSON []byte) ([]ptpv1.PtpProfile, bool) {
	ptpConfig := &ptpv1.PtpProfile{}
	err := json.Unmarshal(nodeProfilesJSON, ptpConfig)
	if err != nil {
		return nil, false
	}

	return []ptpv1.PtpProfile{*ptpConfig}, true
}

// PopulatePtp4lConf takes as input a PtpProfile.Ptp4lConf string and outputs as ptp4lConf struct
func (conf *Ptp4lConf) PopulatePtp4lConf(config *string, cliArgs *string) error {
	var currentSectionName string
	conf.sections = make([]ptp4lConfSection, 0)
	hasSlaveConfigDefined := false
	if cliArgs != nil {
		args := *cliArgs
		// Check for -s flag (short form for slave mode)
		// Split by spaces and check for exact -s flag to avoid matching substrings like in --slaveOnly
		for _, arg := range strings.Fields(args) {
			if arg == "-s" {
				hasSlaveConfigDefined = true
				break
			}
		}
		// Check for --slaveOnly or --clientOnly with value 1
		if cliArgsSlaveFlagsRegex.MatchString(args) {
			hasSlaveConfigDefined = true
		}
	}
	ifaceCount := 0
	if config != nil {
		for _, line := range strings.Split(*config, "\n") {
			line = strings.TrimSpace(line)
			// Skip empty lines and comments
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			} else if strings.HasPrefix(line, "[") {
				currentLine := strings.Split(line, "]")
				if len(currentLine) < 2 {
					return errors.New("Section missing closing ']': " + line)
				}
				currentSectionName = fmt.Sprintf("%s]", currentLine[0])
				if currentSectionName != GlobalSectionName && currentSectionName != NmeaSectionName && currentSectionName != UnicastSectionName {
					ifaceCount++
				}
				conf.setPtp4lConfOption(currentSectionName, "", "", false)
			} else {
				split := strings.IndexByte(line, ' ')
				if split > 0 {
					key := line[:split]
					value := strings.TrimSpace(line[split:])
					conf.setPtp4lConfOption(currentSectionName, key, value, false)
					if (key == "masterOnly" && value == "0" && currentSectionName != GlobalSectionName) ||
						(key == "serverOnly" && value == "0") ||
						(key == "slaveOnly" && value == "1") ||
						(key == "clientOnly" && value == "1") {
						hasSlaveConfigDefined = true
					}
				}
			}
		}
	}

	if !hasSlaveConfigDefined {
		// No Slave Interfaces defined
		conf.clock_type = event.GM
	} else if ifaceCount > 1 {
		// Multiple interfaces with at least one slave Interface defined
		conf.clock_type = event.BC
	} else {
		// Single slave Interface defined
		conf.clock_type = event.OC
	}

	return nil
}

// ExtendGlobalSection extends Ptp4lConf struct with fields not from ptp4lConf
func (conf *Ptp4lConf) ExtendGlobalSection(profileName string, messageTag string, socketPath string, pProcess string) {
	conf.profile_name = profileName
	conf.setPtp4lConfOption(GlobalSectionName, "message_tag", messageTag, true)
	if socketPath != "" {
		conf.setPtp4lConfOption(GlobalSectionName, "uds_address", socketPath, true)
	}
	if gnssSerialPort, ok := conf.getPtp4lConfOptionOrEmptyString(GlobalSectionName, "ts2phc.nmea_serialport"); ok {
		conf.gnss_serial_port = strings.TrimSpace(gnssSerialPort)
		conf.setPtp4lConfOption(GlobalSectionName, "ts2phc.nmea_serialport", GPSPIPE_SERIALPORT, true)
	}
	if _, ok := conf.getPtp4lConfOptionOrEmptyString(GlobalSectionName, "leapfile"); ok || pProcess == event.Ts2PhcProcessName { // not required to check process if leapfile is always included
		conf.setPtp4lConfOption(GlobalSectionName, "leapfile", fmt.Sprintf("%s/%s", config.DefaultLeapConfigPath, os.Getenv("NODE_NAME")), true)
	}
}

// AddInterfaceSection adds interface to Ptp4lConf
func (conf *Ptp4lConf) AddInterfaceSection(iface string) {
	ifaceSectionName := fmt.Sprintf("[%s]", iface)
	conf.setPtp4lConfOption(ifaceSectionName, "", "", false)
}

// ResolveInterfaceNames resolves interface section names using the given
// resolver. Non-interface sections (global, nmea, unicast_master_table,
// synce device sections) are left unchanged.
func (conf *Ptp4lConf) ResolveInterfaceNames(resolver *network.InterfaceResolver) {
	for i, section := range conf.sections {
		name := section.sectionName
		if name == GlobalSectionName || name == NmeaSectionName || name == UnicastSectionName {
			continue
		}
		inner := getSectionName(name)
		if strings.HasPrefix(inner, "<") || strings.HasPrefix(inner, "{") {
			continue
		}
		resolved, remapped := resolver.Resolve(inner)
		if remapped {
			conf.sections[i].sectionName = fmt.Sprintf("[%s]", resolved)
		}
	}
}

// ResolveChronydInterfaceNames resolves interface-valued chronyd directives.
func (conf *Ptp4lConf) ResolveChronydInterfaceNames(resolver *network.InterfaceResolver) {
	for i := range conf.sections {
		for j := range conf.sections[i].options {
			option := &conf.sections[i].options[j]
			switch option.key {
			case "binddevice", "bindacqdevice":
				if resolved, remapped := resolver.Resolve(option.value); remapped {
					option.value = resolved
				}
			case "hwtimestamp":
				parts := strings.Fields(option.value)
				if len(parts) > 0 && parts[0] != "*" {
					if resolved, remapped := resolver.Resolve(parts[0]); remapped {
						parts[0] = resolved
						option.value = strings.Join(parts, " ")
					}
				}
			}
		}
	}
}

// ResolveTs2PhcInterfaceNames resolves interface-valued ts2phc options.
func (conf *Ptp4lConf) ResolveTs2PhcInterfaceNames(resolver *network.InterfaceResolver) {
	for i := range conf.sections {
		for j := range conf.sections[i].options {
			option := &conf.sections[i].options[j]
			if option.key == "ts2phc.tod_source" && option.value != "generic" && option.value != "nmea" && !strings.HasPrefix(option.value, "/") {
				if resolved, remapped := resolver.Resolve(option.value); remapped {
					option.value = resolved
				}
			}
		}
	}
}

func getSource(isTs2phcMaster string) event.EventSource {
	if ts2phcMaster, err := strconv.ParseBool(strings.TrimSpace(isTs2phcMaster)); err == nil {
		if ts2phcMaster {
			return event.GNSS
		}
	}
	return event.PPS
}

// extractSynceRelations extracts relation of synce device to interfaces
// The sections are ordered in the following way:
//  1. Device section specifies the configuration of a one logical device e.g. 'synce1'.
//     The name must be enclosed in extra angle bracket when defining new device section e.g. [<synce1>]
//     All ports defined by port sections AFTER the device section will create one SyncE device
//     (UNTIL next device section).
//  2. Port section - any other section not starting with < (e.g. [eth0]) is the port section.
//     Multiple port sections are allowed. Each port participates in SyncE communication.
func (conf *Ptp4lConf) extractSynceRelations() *synce.Relations {
	var err error
	r := &synce.Relations{
		Devices: []*synce.Config{},
	}

	ifaces := []string{}
	re, _ := regexp.Compile(`[{}<>\[\] ]+`)
	synceRelationInfo := synce.Config{}

	var extendedTlv, networkOption int = synce.ExtendedTLV_DISABLED, synce.SYNCE_NETWORK_OPT_1
	for _, section := range conf.sections {
		sectionName := section.sectionName
		if strings.HasPrefix(sectionName, "[<") {
			if synceRelationInfo.Name != "" {
				if len(ifaces) > 0 {
					synceRelationInfo.Ifaces = ifaces
				}
				r.AddDeviceConfig(synceRelationInfo)
			}
			synceRelationInfo = synce.Config{
				Name:           "",
				Ifaces:         nil,
				ClockId:        "",
				NetworkOption:  synce.SYNCE_NETWORK_OPT_1,
				ExtendedTlv:    synce.ExtendedTLV_DISABLED,
				ExternalSource: "",
				LastQLState:    make(map[string]*synce.QualityLevelInfo),
				LastClockState: "",
			}
			extendedTlv, networkOption = synce.ExtendedTLV_DISABLED, synce.SYNCE_NETWORK_OPT_1

			synceRelationInfo.Name = re.ReplaceAllString(sectionName, "")
			if networkOptionStr, ok := conf.getPtp4lConfOptionOrEmptyString(sectionName, "network_option"); ok {
				if networkOption, err = strconv.Atoi(strings.TrimSpace(networkOptionStr)); err != nil {
					glog.Errorf("error parsing `network_option`, setting network_option to default 1 : %s", err)
				}
			}
			if extendedTlvStr, ok := conf.getPtp4lConfOptionOrEmptyString(sectionName, "extended_tlv"); ok {
				if extendedTlv, err = strconv.Atoi(strings.TrimSpace(extendedTlvStr)); err != nil {
					glog.Errorf("error parsing `extended_tlv`, setting extended_tlv to default 1 : %s", err)
				}
			}
			synceRelationInfo.NetworkOption = networkOption
			synceRelationInfo.ExtendedTlv = extendedTlv
		} else if strings.HasPrefix(sectionName, "[{") {
			synceRelationInfo.ExternalSource = re.ReplaceAllString(sectionName, "")
		} else if strings.HasPrefix(sectionName, "[") && sectionName != GlobalSectionName {
			iface := re.ReplaceAllString(sectionName, "")
			ifaces = append(ifaces, iface)
		}
	}
	if len(ifaces) > 0 {
		synceRelationInfo.Ifaces = ifaces
	}
	if synceRelationInfo.Name != "" {
		r.AddDeviceConfig(synceRelationInfo)
	}
	return r
}

// RenderSyncE4lConf outputs synce4l config as string
func (conf *Ptp4lConf) RenderSyncE4lConf(ptpSettings map[string]string) (configOut string, relations *synce.Relations) {
	configOut = fmt.Sprintf("#profile: %s\n", conf.profile_name)
	relations = conf.extractSynceRelations()
	relations.AddClockIds(ptpSettings)
	deviceIdx := 0

	for i, section := range conf.sections {
		configOut = fmt.Sprintf("%s\n%s", configOut, section.sectionName)
		if strings.HasPrefix(section.sectionName, "[<") {
			if _, found := conf.getPtp4lConfOptionOrEmptyString(section.sectionName, "clock_id"); !found {
				conf.setPtp4lConfOption(section.sectionName, "clock_id", relations.Devices[deviceIdx].ClockId, true)
				deviceIdx++
			}
		}
		for _, option := range conf.sections[i].options {
			k := option.key
			v := option.value
			configOut = fmt.Sprintf("%s\n%s %s", configOut, k, v)
		}
	}
	return
}

func getSectionName(name string) string {
	name = strings.ReplaceAll(name, "[", "")
	name = strings.ReplaceAll(name, "]", "")
	return name
}

// RenderPtp4lConf outputs ptp4l config as string
func (conf *Ptp4lConf) RenderPtp4lConf() (configOut string, ifaces config.IFaces) {
	configOut = fmt.Sprintf("#profile: %s\n", conf.profile_name)
	var nmea_source event.EventSource

	for _, section := range conf.sections {
		configOut = fmt.Sprintf("%s\n%s", configOut, section.sectionName)

		if section.sectionName == NmeaSectionName {
			if source, ok := conf.getPtp4lConfOptionOrEmptyString(section.sectionName, "ts2phc.master"); ok {
				nmea_source = getSource(source)
			}
		}
		if section.sectionName != GlobalSectionName && section.sectionName != NmeaSectionName && section.sectionName != UnicastSectionName {
			iface := config.Iface{Name: getSectionName(section.sectionName)}
			iface.PhcId = network.GetPhcId(iface.Name)

			if source, ok := conf.getPtp4lConfOptionOrEmptyString(section.sectionName, "ts2phc.master"); ok {
				iface.Source = getSource(source)
				// when a [nmea] section with `ts2phc.master 1` exists, each interface with `ts2phc.master 0`
				// marks a time sink whose PHC is disciplined by the [nmea] GNSS master, and should be labeled as GNSS.
				// This requires that the [nmea] section precedes the interface section in the config
				if iface.Source == event.PPS && nmea_source == event.GNSS {
					iface.Source = event.GNSS
				}
			} else {
				// if not defined here, use source defined at nmea section
				iface.Source = nmea_source
			}
			if masterOnly, ok := conf.getPtp4lConfOptionOrEmptyString(section.sectionName, "masterOnly"); ok {
				// TODO add error handling
				iface.IsMaster, _ = strconv.ParseBool(strings.TrimSpace(masterOnly))
			}
			ifaces = append(ifaces, iface)
			alias.AddInterface(iface.PhcId, iface.Name)
		}
		for _, option := range section.options {
			k := option.key
			v := option.value
			configOut = fmt.Sprintf("%s\n%s %s", configOut, k, v)
		}
	}
	alias.CalculateAliases()
	return configOut, ifaces
}
