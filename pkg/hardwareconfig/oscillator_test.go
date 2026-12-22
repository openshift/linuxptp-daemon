package hardwareconfig

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dpll "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/dpll-netlink"
	ptpv2alpha1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	"github.com/stretchr/testify/require"
)

func TestDiscoverOscillator(t *testing.T) {
	driverDir := t.TempDir()
	require.NoError(t, os.Symlink("../../../../devices/pci0000:00/0000:00:1f.4/i2c-1/i2c-6/i2c-PRP0001:01", filepath.Join(driverDir, "i2c-PRP0001:01")))
	require.NoError(t, os.Symlink("../../../../module/zl3073x_i2c", filepath.Join(driverDir, "module")))

	const model4h = "OX-2211EAE1090-HFE-2"
	const model8h = "OX-2211-EAE-5000-10M0000000"
	const unknownRating = "OX-2211EAE10901-HFE-2"
	const bothAddresses = "0x54\n0x51"
	const i2cdump = `#!/bin/sh
case "$*" in
	"-y 6 0x54 b") dump="$MOCK_OSCILLATOR_EEPROM" ;;
	"-y 6 0x51 b") dump="$MOCK_MODULE_EEPROM" ;;
	*) exit 2 ;;
esac
printf '%s\n' "$3" >> "$0.calls"
[ -n "$dump" ] || exit 1
printf '%s\n' "$dump"
`
	dump4h := testEEPROMDump(0, "\x01\x00VI\x00"+model4h+"           \x00")
	dump8h := testEEPROMDump(0, "\x01\x00VI\x00"+model8h+"    \x00")
	// The module EEPROM has a field header before the model at offset 0x9c.
	moduleDump := testEEPROMDump(0x9b, "\xe0"+model8h+"     \x01\x54\x02\xe0")
	moduleDump = strings.Replace(moduleDump, "00: 00", "00: XX", 1)
	want4h := OscillatorInfo{Model: model4h, NominalHoldover: 4 * time.Hour}
	want8h := OscillatorInfo{Model: model8h, NominalHoldover: 8 * time.Hour}

	for _, tc := range []struct {
		name      string
		hwDef     string
		module    string
		dump54    string
		dump51    string
		wantReads string
		want      OscillatorInfo
	}{
		{
			name: "new OEM with zl3073x prefers oscillator EEPROM", hwDef: "example/new-platform", module: testModuleZl3073x,
			dump54: dump4h, dump51: moduleDump, wantReads: "0x54", want: want4h,
		},
		{
			name: "8h oscillator EEPROM", hwDef: HwDefHPEEL140Gen12, module: testModuleZl3073x,
			dump54: dump8h, wantReads: "0x54", want: want8h,
		},
		{
			name: "model moved within oscillator EEPROM", hwDef: HwDefDellXR8720t, module: testModuleZl3073x,
			dump54: testEEPROMDump(0x73, model4h), wantReads: "0x54", want: want4h,
		},
		{
			name: "module EEPROM when oscillator EEPROM is absent", hwDef: HwDefHPEEL140Gen12, module: testModuleZl3073x,
			dump51: moduleDump, wantReads: bothAddresses, want: want8h,
		},
		{
			name: "module EEPROM when oscillator EEPROM has no model", hwDef: HwDefDellXR8720t, module: testModuleZl3073x,
			dump54: testEEPROMDump(0, "not a model"), dump51: moduleDump, wantReads: bothAddresses, want: want8h,
		},
		{
			name: "unknown rating", hwDef: HwDefDellXR8720t, module: testModuleZl3073x,
			dump54: testEEPROMDump(0x05, unknownRating), wantReads: "0x54", want: OscillatorInfo{Model: unknownRating},
		},
		{name: "read failed", hwDef: HwDefHPEEL140Gen12, module: testModuleZl3073x, wantReads: bothAddresses},
		{name: "other DPLL module", hwDef: HwDefDellXR8720t, module: testModuleIce, dump54: dump4h},
		{name: "no DPLL inventory", hwDef: HwDefDellXR8720t, dump54: dump4h},
		{name: "no HardwareConfig", module: testModuleZl3073x, dump54: dump4h},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var configs []enrichedHardwareConfig
			if tc.hwDef != "" {
				var config enrichedHardwareConfig
				config.Spec.Profile.ClockChain = &ptpv2alpha1.ClockChain{
					Structure: []ptpv2alpha1.Subsystem{{HardwareSpecificDefinitions: tc.hwDef}},
				}
				configs = append(configs, config)
			}
			var pinCache *PinCache
			if tc.module != "" {
				pinCache = buildPinCacheFromPins([]*dpll.PinInfo{{ClockID: 1, ModuleName: tc.module, PackageLabel: "REF0N"}})
			}

			dir := t.TempDir()
			binary := filepath.Join(dir, "i2cdump")
			require.NoError(t, os.WriteFile(binary, []byte(i2cdump), 0o755))
			require.NoError(t, os.WriteFile(binary+".calls", nil, 0o600))
			t.Setenv("PATH", dir)
			t.Setenv("MOCK_OSCILLATOR_EEPROM", tc.dump54)
			t.Setenv("MOCK_MODULE_EEPROM", tc.dump51)

			require.Equal(t, tc.want, discoverOscillator(configs, pinCache, driverDir))
			calls, err := os.ReadFile(binary + ".calls")
			require.NoError(t, err)
			require.Equal(t, tc.wantReads, strings.TrimSpace(string(calls)))
		})
	}
}

func testEEPROMDump(offset int, contents string) string {
	var data [256]byte
	copy(data[offset:], contents)
	var dump strings.Builder
	dump.WriteString("     0  1  2  3  4  5  6  7  8  9  a  b  c  d  e  f    0123456789abcdef\n")
	for row := 0; row < len(data); row += 16 {
		fmt.Fprintf(&dump, "%02x: % x    ................\n", row, data[row:row+16])
	}
	return dump.String()
}

func TestOscillatorI2CBusRejectsAmbiguousAdapters(t *testing.T) {
	driverDir := t.TempDir()
	require.NoError(t, os.Symlink("../../../../devices/i2c-4/4-0074", filepath.Join(driverDir, "4-0074")))
	require.NoError(t, os.Symlink("../../../../devices/i2c-6/6-0074", filepath.Join(driverDir, "6-0074")))

	_, err := oscillatorI2CBus(driverDir)
	require.ErrorContains(t, err, "multiple I2C buses")
}

func TestParseOscillatorModelRejectsUnreadableByte(t *testing.T) {
	// i2cdump marks a failed read as XX, which must not appear to terminate the part number.
	dump := testEEPROMDump(0, "OX-2211EAE1090-HFE-2")
	dump = strings.Replace(dump, "30 2d 48", "30 XX 48", 1)
	data, err := decodeEEPROMDump(dump)
	require.NoError(t, err)
	_, err = parseOscillatorModel(data)
	require.ErrorContains(t, err, "no oscillator model found")
}

func TestParseOscillatorModelRejectsConflictingModels(t *testing.T) {
	data := []byte("OX-2211EAE1090-HFE-2\x00OX-2211-EAE-5000-10M0000000")
	_, err := parseOscillatorModel(data)
	require.ErrorContains(t, err, "conflicting oscillator models")
}

func TestOscillatorInfoClearedWhenHardwareConfigIsRemoved(t *testing.T) {
	hcm := NewHardwareConfigManager(nil, "", nil)
	hcm.oscillator = OscillatorInfo{Model: "OX-2211EAE1090-HFE-2", NominalHoldover: 4 * time.Hour}

	require.NoError(t, hcm.UpdateHardwareConfig(nil))
	require.Empty(t, hcm.GetOscillatorInfo())
}
