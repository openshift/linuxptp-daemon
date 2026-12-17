package phcfirststep

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

const (
	testInterface0 = "eth0"
	testInterface1 = "eth1"
	testPHC0       = "/dev/ptp0"
	testE825Device = "eno8703"
)

// TestNew covers successful registration under the plugin name and rejection of another name.
func TestNew(t *testing.T) {
	got, data := New(pluginName)
	if got == nil || data == nil || got.Name != pluginName || !got.RunsWithHardwareConfig || got.OnPTPConfigChange == nil {
		t.Fatalf("unexpected plugin registration: plugin=%+v data=%v", got, data)
	}
	if otherPlugin, otherData := New("other"); otherPlugin != nil || otherData != nil {
		t.Fatalf("expected wrong plugin name to be rejected, got plugin=%v data=%v", otherPlugin, otherData)
	}
}

// TestOnPTPConfigChangeOnlyWhenSelected verifies an unselected profile returns without PHC discovery.
func TestOnPTPConfigChangeOnlyWhenSelected(t *testing.T) {
	old := phcIDForIface
	phcIDForIface = func(string) string {
		t.Fatal("unselected plugin must not discover a PHC")
		return ""
	}
	t.Cleanup(func() { phcIDForIface = old })

	conf := "[eth0]\nmasterOnly 0\n"
	profile := &ptpv1.PtpProfile{Ptp4lConf: &conf}
	if err := onPTPConfigChange(nil, profile); err != nil {
		t.Fatalf("unselected plugin returned an error: %v", err)
	}
}

// TestTimeReceiverInterfaces covers selection of masterOnly 0 ports, exclusion of non-port sections,
// and handling of a nil profile.
func TestTimeReceiverInterfaces(t *testing.T) {
	conf := "[global]\nmasterOnly 0\n" +
		"[nmea]\nmasterOnly 0\n" +
		"[unicast_master_table]\nmasterOnly 0\n" +
		"[eth0]\nmasterOnly 0\n" +
		"[eth1]\nmasterOnly 0\n" +
		"[eth2]\nmasterOnly 1\n"
	profile := &ptpv1.PtpProfile{Ptp4lConf: &conf}
	got := timeReceiverInterfaces(profile)
	if want := []string{testInterface0, testInterface1}; !equalStrings(got, want) {
		t.Fatalf("timeReceiverInterfaces() = %v, want %v", got, want)
	}
	if nilProfileInterfaces := timeReceiverInterfaces(nil); len(nilProfileInterfaces) != 0 {
		t.Fatalf("nil profile returned interfaces %v", nilProfileInterfaces)
	}
}

// TestLeadingInterface covers the HardwareConfig-resolved leading interface and
// the e825 device fallback.
func TestLeadingInterface(t *testing.T) {
	hardwareConfig := profileWithPlugins("[eth0]\nmasterOnly 0\n", map[string]*apiextensions.JSON{
		pluginName: {Raw: []byte(`{}`)},
	})
	hardwareConfig.PtpSettings = map[string]string{"leadingInterface": "eno1"}
	if got := leadingInterface(hardwareConfig); got != "eno1" {
		t.Fatalf("leadingInterface() = %q, want %q", got, "eno1")
	}

	e825 := profileWithPlugins("[eth0]\nmasterOnly 0\n", map[string]*apiextensions.JSON{
		pluginName: {Raw: []byte(`{}`)},
		"e825":     {Raw: []byte(`{"devices":["eno8703","eno8704"]}`)},
	})
	if got := leadingInterface(e825); got != testE825Device {
		t.Fatalf("leadingInterface() = %q, want %q", got, testE825Device)
	}
}

func TestLeadingPHC(t *testing.T) {
	old := phcIDForIface
	t.Cleanup(func() { phcIDForIface = old })
	phcIDForIface = func(iface string) string {
		if iface == "eno1" {
			return testPHC0
		}
		return ""
	}

	profile := profileWithPlugins("[eth0]\nmasterOnly 0\n", map[string]*apiextensions.JSON{
		pluginName: {Raw: []byte(`{}`)},
	})
	profile.PtpSettings = map[string]string{"leadingInterface": "eno1"}
	if phc, err := leadingPHC(profile); err != nil || phc != testPHC0 {
		t.Fatalf("leadingPHC() = (%q, %v), want (%q, nil)", phc, err, testPHC0)
	}

	missing := profileWithPlugins("[eth0]\nmasterOnly 0\n", map[string]*apiextensions.JSON{
		pluginName: {Raw: []byte(`{}`)},
	})
	if _, err := leadingPHC(missing); err == nil {
		t.Fatal("leadingPHC() accepted a profile with no leading interface")
	}
}

// TestMeasurementTimeout covers unset, valid, malformed, and negative timeout options.
func TestMeasurementTimeout(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    time.Duration
		wantErr bool
	}{
		{name: "unset", raw: `{}`, want: 0},
		{name: "configured", raw: `{"timeout":"15s"}`, want: 15 * time.Second},
		{name: "invalid", raw: `{"timeout":"bad"}`, wantErr: true},
		{name: "negative", raw: `{"timeout":"-1s"}`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			profile := &ptpv1.PtpProfile{Plugins: map[string]*apiextensions.JSON{
				pluginName: {Raw: []byte(test.raw)},
			}}
			got, err := measurementTimeout(profile)
			if (err != nil) != test.wantErr {
				t.Fatalf("measurementTimeout() error = %v, wantErr %v", err, test.wantErr)
			}
			if got != test.want {
				t.Fatalf("measurementTimeout() = %s, want %s", got, test.want)
			}
		})
	}
}

// TestParseSampleRequiresNonZeroPathDelay accepts valid offsets and rejects zero-delay or unrelated lines.
func TestParseSampleRequiresNonZeroPathDelay(t *testing.T) {
	tests := []struct {
		line       string
		wantOffset int64
		wantValid  bool
	}{
		{line: "ptp4l[1.0]: master offset 0 s0 freq +1 path delay 80", wantValid: true},
		{line: "ptp4l[1.0]: master offset -19 s0 freq +1 path delay 83", wantOffset: -19, wantValid: true},
		{line: "ptp4l[1.0]: master offset 10 s0 freq +1 path delay 0"},
		{line: "ptp4l[1.0]: master offset 10 s0 freq +1 path delay +0"},
		{line: "ptp4l[1.0]: unrelated status line"},
	}
	for _, test := range tests {
		got, valid := parseSample(test.line)
		if valid != test.wantValid || valid && got != test.wantOffset {
			t.Errorf("parseSample(%q) = (%d, %v), want (%d, %v)", test.line, got, valid, test.wantOffset, test.wantValid)
		}
	}
}

// TestRenderMeasurementConfig verifies global options and selected TR sections are retained while other ports are omitted.
func TestRenderMeasurementConfig(t *testing.T) {
	conf := "[global]\ndomainNumber 24\nmasterOnly 0\ndataset_comparison G.8275.x\n" +
		"[eth0]\nmasterOnly 0\ntransportSpecific 0x1\n" +
		"[eth1]\nmasterOnly 0\n" +
		"[eth2]\nmasterOnly 1\n"
	got, err := renderMeasurementConfig(&ptpv1.PtpProfile{Ptp4lConf: &conf}, []string{testInterface0, testInterface1})
	if err != nil {
		t.Fatalf("renderMeasurementConfig() error: %v", err)
	}
	for _, want := range []string{"domainNumber 24", "dataset_comparison G.8275.x", "[eth0]", "[eth1]", "masterOnly 0", "transportSpecific 0x1"} {
		if !strings.Contains(got, want) {
			t.Errorf("rendered config missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "[eth2]") || strings.Count(got, "masterOnly 0") != 2 {
		t.Errorf("rendered config included an unselected interface or omitted a TR section:\n%s", got)
	}
}

func TestSetPHCTimeNegativeValue(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "phc-ctl-args")
	phcCtl := "#!/bin/sh\n" +
		"if [ \"$2\" != \"--\" ]; then echo 'missing phc_ctl command separator' >&2; exit 2; fi\n" +
		"printf '%s\\n' \"$@\" > \"$PHC_CTL_ARGS\"\n" +
		"[ \"$3\" = set ] && [ \"$4\" = -515051308.470896042 ]\n"
	installFakeCommands(t, "", phcCtl)
	t.Setenv("PHC_CTL_ARGS", argsFile)

	if err := setPHCTime(context.Background(), testPHC0, -515051307529103958); err != nil {
		t.Fatalf("setPHCTime() error: %v", err)
	}
	got, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read phc_ctl arguments: %v", err)
	}
	if want := testPHC0 + "\n--\nset\n-515051308.470896042\n"; string(got) != want {
		t.Fatalf("phc_ctl arguments = %q, want %q", got, want)
	}
}

func TestReadPHCTimeNegativeValue(t *testing.T) {
	phcCtl := "#!/bin/sh\n" +
		"[ \"$2\" = -- ] && [ \"$3\" = get ] || exit 2\n" +
		"echo 'clock time is -515051308.470896042'\n"
	installFakeCommands(t, "", phcCtl)

	got, err := readPHCTime(context.Background(), testPHC0)
	if err != nil {
		t.Fatalf("readPHCTime() error: %v", err)
	}
	if want := int64(-515051307529103958); got != want {
		t.Fatalf("readPHCTime() = %d, want %d", got, want)
	}
}

// TestOnPTPConfigChangeValidationDoesNotRunCommands covers missing TR ports,
// unresolved PHCs, and multiple PHCs, confirming validation fails before
// external commands run.
func TestOnPTPConfigChangeValidationDoesNotRunCommands(t *testing.T) {
	installFakeCommands(t, "#!/bin/sh\ntouch \"$COMMAND_MARKER\"\nexit 1\n", "#!/bin/sh\ntouch \"$COMMAND_MARKER\"\nexit 1\n")
	marker := filepath.Join(t.TempDir(), "command-ran")
	t.Setenv("COMMAND_MARKER", marker)
	old := phcIDForIface
	t.Cleanup(func() { phcIDForIface = old })
	tests := []struct {
		name     string
		profile  *ptpv1.PtpProfile
		resolver func(string) string
		wantErr  bool
	}{
		{
			name:    "no TR interfaces",
			profile: selectedProfile(t, "[eth0]\nmasterOnly 1\n", []string{testInterface0}),
			wantErr: true,
		},
		{
			name:     "unresolved leading PHC",
			profile:  selectedProfile(t, "[eth0]\nmasterOnly 0\n", []string{testInterface0}),
			resolver: func(string) string { return "" },
			wantErr:  true,
		},
		{
			name: "no leading interface",
			profile: profileWithPlugins("[eth0]\nmasterOnly 0\n", map[string]*apiextensions.JSON{
				pluginName: {Raw: []byte(`{}`)},
			}),
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_ = os.Remove(marker)
			phcIDForIface = test.resolver
			if test.resolver == nil {
				phcIDForIface = func(string) string { return testPHC0 }
			}
			err := onPTPConfigChange(nil, test.profile)
			if (err != nil) != test.wantErr {
				t.Fatalf("onPTPConfigChange() error = %v, wantErr %v", err, test.wantErr)
			}
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("external command ran before input validation completed; marker stat error=%v", statErr)
			}
		})
	}
}

// TestOnPTPConfigChangeMeasuresAndSetsPHC covers single-sample selection, correction direction,
// leading-interface PHC selection, readback verification, and waiting for phc_ctl set to finish.
func TestOnPTPConfigChangeMeasuresAndSetsPHC(t *testing.T) {
	ptp4l := "#!/bin/sh\n" +
		"if [ -f \"$PTP_RUN_COUNT\" ]; then read count < \"$PTP_RUN_COUNT\"; else count=0; fi\n" +
		"count=$((count + 1))\nprintf '%s\\n' \"$count\" > \"$PTP_RUN_COUNT\"\n" +
		"if [ \"$count\" -eq 1 ]; then offset=-2000000000; else offset=0; fi\n" +
		"printf 'ptp4l: master offset %s s0 freq +0 path delay 80\\n' \"$offset\"\n"
	phcTimeFile := filepath.Join(t.TempDir(), "phc-time")
	if err := os.WriteFile(phcTimeFile, []byte("100.000000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	phcCtl := "#!/bin/sh\n[ \"$2\" = -- ] || exit 2\ncase \"$3\" in\n" +
		"get) echo get >> \"$PHC_CTL_LOG\"; read value < \"$PHC_TIME_FILE\"; echo \"clock time is $value\" ;;\n" +
		"set) echo \"set $4\" >> \"$PHC_CTL_LOG\"; printf '%s\\n' \"$4\" > \"$PHC_TIME_FILE\"; sleep 0.1; touch \"$PHC_SET_COMPLETE\" ;;\n" +
		"*) exit 2 ;;\nesac\n"
	installFakeCommands(t, ptp4l, phcCtl)
	log := filepath.Join(t.TempDir(), "phc-ctl.log")
	complete := filepath.Join(t.TempDir(), "set-complete")
	t.Setenv("PTP_RUN_COUNT", filepath.Join(t.TempDir(), "ptp4l-count"))
	t.Setenv("PHC_TIME_FILE", phcTimeFile)
	t.Setenv("PHC_CTL_LOG", log)
	t.Setenv("PHC_SET_COMPLETE", complete)

	old := phcIDForIface
	phcIDForIface = func(string) string { return testPHC0 }
	t.Cleanup(func() { phcIDForIface = old })
	conf := "[global]\ndomainNumber 24\n[eno8303]\nmasterOnly 0\n[eno8304]\nmasterOnly 0\n"
	profile := selectedProfile(t, conf, []string{testE825Device})
	phcIDForIface = func(iface string) string {
		switch iface {
		case "eno8303", "eno8304", testE825Device:
			return testPHC0
		default:
			return ""
		}
	}
	if err := onPTPConfigChange(nil, profile); err != nil {
		t.Fatalf("onPTPConfigChange() error: %v", err)
	}
	got, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("read PHC command log: %v", err)
	}
	if want := "get\nset 102.000000000\nget\n"; string(got) != want {
		t.Fatalf("PHC commands = %q, want %q", got, want)
	}
	if _, statErr := os.Stat(complete); statErr != nil {
		t.Fatalf("callback returned before phc_ctl set completed: %v", statErr)
	}
}

func TestCorrectedTimeUsesPTPOffsetSign(t *testing.T) {
	tests := []struct {
		name   string
		offset int64
		want   int64
	}{
		{name: "PHC behind master", offset: -2_000_000_000, want: 102_000_000_000},
		{name: "PHC ahead of master", offset: 2_000_000_000, want: 98_000_000_000},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := correctedTime(100_000_000_000, test.offset)
			if err != nil {
				t.Fatalf("correctedTime() error: %v", err)
			}
			if got != test.want {
				t.Fatalf("correctedTime() = %d, want %d", got, test.want)
			}
		})
	}
}

func TestInt64DistanceHandlesExtremes(t *testing.T) {
	if got, want := int64Distance(-5, 5), uint64(10); got != want {
		t.Fatalf("int64Distance(-5, 5) = %d, want %d", got, want)
	}
	if got, want := int64Distance(math.MinInt64, math.MaxInt64), ^uint64(0); got != want {
		t.Fatalf("int64Distance(MinInt64, MaxInt64) = %d, want %d", got, want)
	}
}

// TestMeasureOffsetWaitsForOneValidSampleAndCleansUpOnTimeout covers unbounded waiting, early process exit,
// configured timeout, temporary-config removal, and measurement-process termination.
func TestMeasureOffsetWaitsForOneValidSampleAndCleansUpOnTimeout(t *testing.T) {
	t.Run("unset timeout waits for one valid sample", func(t *testing.T) {
		var script strings.Builder
		script.WriteString("#!/bin/sh\nsleep 0.2\ni=1\nwhile [ \"$i\" -le 16 ]; do\n")
		script.WriteString("  printf 'master offset 4 s0 freq +0 path delay 10\\n'\n  i=$((i + 1))\ndone\n")
		installFakeCommands(t, script.String(), "")
		profile := selectedProfile(t, "[eth0]\nmasterOnly 0\n", []string{testInterface0})
		start := time.Now()
		got, err := measureOffset(context.Background(), profile, []string{testInterface0}, 0)
		if err != nil {
			t.Fatalf("measureOffset() error: %v", err)
		}
		if got != 4 {
			t.Fatalf("latest offset = %d, want 4", got)
		}
		if time.Since(start) < 150*time.Millisecond {
			t.Fatal("measurement returned before ptp4l produced valid samples")
		}
	})

	t.Run("process exits early", func(t *testing.T) {
		installFakeCommands(t, "#!/bin/sh\nprintf 'master offset 4 s0 freq +0 path delay 0\\n'\n", "")
		profile := selectedProfile(t, "[eth0]\nmasterOnly 0\n", []string{testInterface0})
		_, err := measureOffset(context.Background(), profile, []string{testInterface0}, 0)
		if err == nil || !strings.Contains(err.Error(), "0 of 1") {
			t.Fatalf("measureOffset() error = %v, want early-exit sample error", err)
		}
	})

	t.Run("configured timeout removes config and kills process", func(t *testing.T) {
		capture := filepath.Join(t.TempDir(), "config-path")
		pidFile := filepath.Join(t.TempDir(), "ptp4l-pid")
		ptp4l := "#!/bin/sh\nprintf '%s' \"$2\" > \"$PHC_CONFIG_CAPTURE\"\n" +
			"printf '%s' \"$$\" > \"$PHC_PID_FILE\"\nexec sleep 5\n"
		installFakeCommands(t, ptp4l, "")
		t.Setenv("PHC_CONFIG_CAPTURE", capture)
		t.Setenv("PHC_PID_FILE", pidFile)
		profile := selectedProfile(t, "[eth0]\nmasterOnly 0\n", []string{testInterface0})
		start := time.Now()
		_, err := measureOffset(context.Background(), profile, []string{testInterface0}, 500*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("measureOffset() error = %v, want timeout", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("configured measurement timeout took %s", time.Since(start))
		}
		configPathBytes, err := os.ReadFile(capture)
		if err != nil {
			t.Fatalf("read captured config path: %v", err)
		}
		if _, statErr := os.Stat(string(configPathBytes)); !os.IsNotExist(statErr) {
			t.Fatalf("temporary config still exists after timeout; stat error=%v", statErr)
		}
		pidBytes, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("read ptp4l pid: %v", err)
		}
		var pid int
		if _, scanErr := fmt.Sscan(string(pidBytes), &pid); scanErr != nil {
			t.Fatalf("parse ptp4l pid: %v", scanErr)
		}
		if killErr := syscall.Kill(pid, 0); killErr == nil {
			t.Fatalf("ptp4l process %d is still running after timeout", pid)
		}
	})
}

func TestMeasureOffsetUsesSingleValidSample(t *testing.T) {
	ptp4l := "#!/bin/sh\n" +
		"i=0\nwhile [ \"$i\" -lt 16 ]; do\n" +
		"  offset=-1790873630319811923\n" +
		"  if [ \"$i\" -eq 15 ]; then offset=-1790873630317800000; fi\n" +
		"  printf 'master offset %s s0 freq +1 path delay 10\\n' \"$offset\"\n" +
		"  i=$((i + 1))\ndone\n"
	installFakeCommands(t, ptp4l, "")
	profile := selectedProfile(t, "[eth0]\nmasterOnly 0\n", []string{testInterface0})

	got, err := measureOffset(context.Background(), profile, []string{testInterface0}, 0)
	if err != nil {
		t.Fatalf("measureOffset() error: %v", err)
	}
	if want := int64(-1790873630319811923); got != want {
		t.Fatalf("single-sample offset = %d, want %d", got, want)
	}
}

func TestUpdatePHCVerifiesResidualAndAvoidsRepeatedStep(t *testing.T) {
	tests := []struct {
		name         string
		secondOffset string
		thirdOffset  string
		wantLog      string
		wantError    string
		wantRuns     int
	}{
		{
			name:         "adjust improved residual above one second",
			secondOffset: "1500000001",
			thirdOffset:  "0",
			wantLog:      "get\nset 98.000000000\nget\nget\nset 96.499999999\nget\n",
			wantRuns:     3,
		},
		{
			name:         "adjust improved negative residual",
			secondOffset: "-1500000001",
			thirdOffset:  "0",
			wantLog:      "get\nset 98.000000000\nget\nget\nset 99.500000001\nget\n",
			wantRuns:     3,
		},
		{
			name:         "stop at one second",
			secondOffset: "1000000000",
			wantLog:      "get\nset 98.000000000\nget\n",
			wantRuns:     2,
		},
		{
			name:         "do not repeat an ineffective step",
			secondOffset: "2000000000",
			wantLog:      "get\nset 98.000000000\nget\n",
			wantError:    "did not improve",
			wantRuns:     2,
		},
		{
			name:         "fail when residual remains after two steps",
			secondOffset: "1500000001",
			thirdOffset:  "1200000001",
			wantLog:      "get\nset 98.000000000\nget\nget\nset 96.499999999\nget\n",
			wantError:    "remains",
			wantRuns:     3,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			countFile := filepath.Join(dir, "ptp4l-count")
			phcTimeFile := filepath.Join(dir, "phc-time")
			phcLogFile := filepath.Join(dir, "phc-ctl.log")
			if err := os.WriteFile(phcTimeFile, []byte("100.000000000\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			ptp4l := "#!/bin/sh\n" +
				"if [ -f \"$PTP_RUN_COUNT\" ]; then read count < \"$PTP_RUN_COUNT\"; else count=0; fi\n" +
				"count=$((count + 1))\nprintf '%s\\n' \"$count\" > \"$PTP_RUN_COUNT\"\n" +
				"case \"$count\" in\n" +
				"1) offset=2000000000 ;;\n" +
				"2) offset=\"$PTP_SECOND_OFFSET\" ;;\n" +
				"*) offset=\"$PTP_THIRD_OFFSET\" ;;\n" +
				"esac\n" +
				"printf 'master offset %s s0 freq +1 path delay 10\\n' \"$offset\"\n"
			phcCtl := "#!/bin/sh\ncase \"$3\" in\n" +
				"get) echo get >> \"$PHC_CTL_LOG\"; read value < \"$PHC_TIME_FILE\"; echo \"clock time is $value\" ;;\n" +
				"set) echo \"set $4\" >> \"$PHC_CTL_LOG\"; printf '%s\\n' \"$4\" > \"$PHC_TIME_FILE\" ;;\n" +
				"*) exit 2 ;;\nesac\n"
			installFakeCommands(t, ptp4l, phcCtl)
			t.Setenv("PTP_RUN_COUNT", countFile)
			t.Setenv("PTP_SECOND_OFFSET", test.secondOffset)
			t.Setenv("PTP_THIRD_OFFSET", test.thirdOffset)
			t.Setenv("PHC_TIME_FILE", phcTimeFile)
			t.Setenv("PHC_CTL_LOG", phcLogFile)

			profile := selectedProfile(t, "[eth0]\nmasterOnly 0\n", []string{testInterface0})
			err := updatePHC("test-profile", profile, []string{testInterface0}, testPHC0, 0)
			if test.wantError == "" && err != nil {
				t.Fatalf("updatePHC() error: %v", err)
			}
			if test.wantError != "" && (err == nil || !strings.Contains(err.Error(), test.wantError)) {
				t.Fatalf("updatePHC() error = %v, want substring %q", err, test.wantError)
			}
			got, err := os.ReadFile(phcLogFile)
			if err != nil {
				t.Fatalf("read PHC command log: %v", err)
			}
			if string(got) != test.wantLog {
				t.Fatalf("PHC commands = %q, want %q", got, test.wantLog)
			}
			count, err := os.ReadFile(countFile)
			if err != nil {
				t.Fatalf("read ptp4l invocation count: %v", err)
			}
			if want := fmt.Sprintf("%d\n", test.wantRuns); string(count) != want {
				t.Fatalf("ptp4l invocation count = %q, want %q", count, want)
			}
		})
	}
}

// TestOnPTPConfigChangePHCCommandFailuresAndCompletion covers PHC get/set/readback failures and verified success.
func TestOnPTPConfigChangePHCCommandFailuresAndCompletion(t *testing.T) {
	tests := []struct {
		name       string
		phcFailure string
		wantErr    bool
		wantLog    string
	}{
		{name: "get failure", phcFailure: "get", wantErr: true, wantLog: "get\n"},
		{name: "set failure", phcFailure: "set", wantErr: true, wantLog: "get\nset 102.000000000\n"},
		{name: "readback failure", phcFailure: "readback", wantErr: true, wantLog: "get\nset 102.000000000\nget\n"},
		{name: "readback mismatch", phcFailure: "mismatch", wantErr: true, wantLog: "get\nset 102.000000000\nget\n"},
		{name: "set success is read back", wantLog: "get\nset 102.000000000\nget\n"},
	}
	ptp4l := "#!/bin/sh\n" +
		"if [ -f \"$PTP_RUN_COUNT\" ]; then read count < \"$PTP_RUN_COUNT\"; else count=0; fi\n" +
		"count=$((count + 1))\nprintf '%s\\n' \"$count\" > \"$PTP_RUN_COUNT\"\n" +
		"if [ \"$count\" -eq 1 ]; then offset=-2000000000; else offset=0; fi\n" +
		"printf 'master offset %s s0 freq +0 path delay 10\\n' \"$offset\"\n"
	phcCtl := "#!/bin/sh\n[ \"$2\" = -- ] || exit 2\ncase \"$3\" in\n" +
		"get) echo get >> \"$PHC_CTL_LOG\"; " +
		"if [ -f \"$PHC_GET_COUNT\" ]; then read count < \"$PHC_GET_COUNT\"; else count=0; fi; " +
		"count=$((count + 1)); printf '%s\\n' \"$count\" > \"$PHC_GET_COUNT\"; " +
		"if [ \"$PHC_FAIL\" = get ] && [ \"$count\" -eq 1 ]; then exit 1; fi; " +
		"if [ \"$PHC_FAIL\" = readback ] && [ \"$count\" -eq 2 ]; then exit 1; fi; " +
		"read value < \"$PHC_TIME_FILE\"; echo \"clock time is $value\" ;;\n" +
		"set) echo \"set $4\" >> \"$PHC_CTL_LOG\"; if [ \"$PHC_FAIL\" = set ]; then exit 1; fi; " +
		"if [ \"$PHC_FAIL\" != mismatch ]; then printf '%s\\n' \"$4\" > \"$PHC_TIME_FILE\"; fi ;;\nesac\n"
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			installFakeCommands(t, ptp4l, phcCtl)
			log := filepath.Join(t.TempDir(), "phc-ctl.log")
			dir := t.TempDir()
			phcTimeFile := filepath.Join(dir, "phc-time")
			if err := os.WriteFile(phcTimeFile, []byte("100.000000000\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PTP_RUN_COUNT", filepath.Join(dir, "ptp4l-count"))
			t.Setenv("PHC_GET_COUNT", filepath.Join(dir, "get-count"))
			t.Setenv("PHC_TIME_FILE", phcTimeFile)
			t.Setenv("PHC_CTL_LOG", log)
			t.Setenv("PHC_FAIL", test.phcFailure)
			old := phcIDForIface
			phcIDForIface = func(string) string { return testPHC0 }
			t.Cleanup(func() { phcIDForIface = old })
			profile := selectedProfile(t, "[eth0]\nmasterOnly 0\n", []string{testInterface0})
			err := onPTPConfigChange(nil, profile)
			if (err != nil) != test.wantErr {
				t.Fatalf("onPTPConfigChange() error = %v, wantErr %v", err, test.wantErr)
			}
			got, readErr := os.ReadFile(log)
			if readErr != nil {
				t.Fatalf("read PHC command log: %v", readErr)
			}
			if string(got) != test.wantLog {
				t.Fatalf("PHC commands = %q, want %q", got, test.wantLog)
			}
		})
	}
}

func selectedProfile(t *testing.T, ptp4lConf string, e825Devices []string) *ptpv1.PtpProfile {
	t.Helper()
	devices, err := json.Marshal(struct {
		Devices []string `json:"devices"`
	}{Devices: e825Devices})
	if err != nil {
		t.Fatal(err)
	}
	return profileWithPlugins(ptp4lConf, map[string]*apiextensions.JSON{
		pluginName: {Raw: []byte(`{}`)},
		"e825":     {Raw: devices},
	})
}

func profileWithPlugins(ptp4lConf string, plugins map[string]*apiextensions.JSON) *ptpv1.PtpProfile {
	name := "test-profile"
	return &ptpv1.PtpProfile{Name: &name, Ptp4lConf: &ptp4lConf, Plugins: plugins}
}

func installFakeCommands(t *testing.T, ptp4lScript, phcCtlScript string) {
	t.Helper()
	dir := t.TempDir()
	for name, script := range map[string]string{"ptp4l": ptp4lScript, "phc_ctl": phcCtlScript} {
		if script == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
