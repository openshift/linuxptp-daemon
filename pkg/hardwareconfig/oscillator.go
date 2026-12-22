package hardwareconfig

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/golang/glog"
)

// OscillatorInfo identifies the GNR-D oscillator and its nominal holdover rating.
type OscillatorInfo struct {
	Model           string
	NominalHoldover time.Duration // Zero for an unrecognized rating.
}

const (
	oscillatorDriverDir     = "/sys/bus/i2c/drivers/zl3073x-i2c"
	oscillatorEEPROMAddress = "0x54"
	moduleEEPROMAddress     = "0x51"
)

var (
	// A complete part number ends at padding, binary metadata, or the end of the dump.
	oscillatorModelPattern  = regexp.MustCompile(`(OX-2211-?[A-Z0-9]+(?:-[A-Z0-9]+)*)(?:[^!-~]|$)`)
	oscillatorRatingPattern = regexp.MustCompile(`^OX-2211-?EAE-?(1-?090|5000)(-|$)`)
)

// GetOscillatorInfo returns the model detected for the current HardwareConfig, or the
// zero value if discovery was skipped or failed.
func (hcm *HardwareConfigManager) GetOscillatorInfo() OscillatorInfo {
	hcm.mu.RLock()
	defer hcm.mu.RUnlock()
	return hcm.oscillator
}

func discoverOscillator(configs []enrichedHardwareConfig, pinCache *PinCache, driverDir string) OscillatorInfo {
	if len(configs) == 0 {
		return OscillatorInfo{}
	}
	if _, found := pinCache.zl3073xClockID(); !found {
		return OscillatorInfo{}
	}
	info, err := readOscillator(driverDir)
	if err != nil {
		glog.Warningf("Could not read GNR-D oscillator: %v", err)
		return OscillatorInfo{}
	}
	glog.Infof("Detected GNR-D oscillator model %s", info.Model)
	return info
}

func readOscillator(driverDir string) (OscillatorInfo, error) {
	bus, err := oscillatorI2CBus(driverDir)
	if err != nil {
		return OscillatorInfo{}, err
	}
	var failures []error
	// Prefer the oscillator's EEPROM; the module EEPROM can hold a copy of the part number.
	for _, address := range [...]string{oscillatorEEPROMAddress, moduleEEPROMAddress} {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		// Use SMBus byte-data reads for adapters that do not support raw I2C transfers.
		output, readErr := exec.CommandContext(ctx, "i2cdump", "-y", bus, address, "b").CombinedOutput()
		cancel()
		if readErr != nil {
			failures = append(failures, fmt.Errorf("%s: %w: %s", address, readErr, strings.TrimSpace(string(output))))
			continue
		}
		data, decodeErr := decodeEEPROMDump(string(output))
		if decodeErr != nil {
			failures = append(failures, fmt.Errorf("%s: %w", address, decodeErr))
			continue
		}
		info, parseErr := parseOscillatorModel(data)
		if parseErr == nil {
			return info, nil
		}
		failures = append(failures, fmt.Errorf("%s: %w", address, parseErr))
	}
	return OscillatorInfo{}, fmt.Errorf("read oscillator EEPROM on I2C bus %s: %w", bus, errors.Join(failures...))
}

func oscillatorI2CBus(driverDir string) (string, error) {
	entries, err := os.ReadDir(driverDir)
	if err != nil {
		return "", fmt.Errorf("list bound DPLL I2C devices: %w", err)
	}
	var bus string
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		path := filepath.Join(driverDir, entry.Name())
		target, readErr := os.Readlink(path)
		if readErr != nil {
			return "", fmt.Errorf("resolve DPLL I2C device %s: %w", path, readErr)
		}
		number, ok := strings.CutPrefix(filepath.Base(filepath.Dir(target)), "i2c-")
		if !ok {
			continue
		}
		if _, parseErr := strconv.ParseUint(number, 10, 31); parseErr != nil {
			continue
		}
		if bus != "" && bus != number {
			return "", fmt.Errorf("found bound DPLLs on multiple I2C buses: %s and %s", bus, number)
		}
		bus = number
	}
	if bus == "" {
		return "", fmt.Errorf("no I2C bus found for a bound zl3073x DPLL")
	}
	return bus, nil
}

func decodeEEPROMDump(dump string) ([]byte, error) {
	const bytesPerRow = 16
	const rowCount = 16
	lines := strings.Split(dump, "\n")
	if len(lines) < 1+rowCount {
		return nil, fmt.Errorf("incomplete oscillator EEPROM dump")
	}
	data := make([]byte, 0, rowCount*bytesPerRow)
	for _, line := range lines[1 : 1+rowCount] {
		hexColumns, _, _ := strings.Cut(line, "  ") // The ASCII preview follows a gap.
		fields := strings.Fields(hexColumns)
		if len(fields) != 1+bytesPerRow || fields[0] != fmt.Sprintf("%02x:", len(data)) {
			return nil, fmt.Errorf("invalid oscillator EEPROM row at byte 0x%02x", len(data))
		}
		for _, field := range fields[1:] {
			if field == "XX" {
				// A printable placeholder prevents a failed read from terminating a model match.
				data = append(data, '!')
				continue
			}
			value, err := strconv.ParseUint(field, 16, 8)
			if err != nil || len(field) != 2 {
				return nil, fmt.Errorf("invalid oscillator EEPROM byte %q", field)
			}
			data = append(data, byte(value))
		}
	}
	return data, nil
}

func parseOscillatorModel(data []byte) (OscillatorInfo, error) {
	var model string
	for _, match := range oscillatorModelPattern.FindAllSubmatch(data, -1) {
		candidate := string(match[1])
		if model != "" && model != candidate {
			return OscillatorInfo{}, fmt.Errorf("conflicting oscillator models %q and %q", model, candidate)
		}
		model = candidate
	}
	if model == "" {
		return OscillatorInfo{}, fmt.Errorf("no oscillator model found in EEPROM")
	}
	info := OscillatorInfo{Model: model}
	if match := oscillatorRatingPattern.FindStringSubmatch(model); match != nil {
		info.NominalHoldover = 4 * time.Hour
		if match[1] == "5000" {
			info.NominalHoldover = 8 * time.Hour
		}
	}
	return info, nil
}
