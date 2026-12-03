package controller

import (
	"context"
	"errors"
	"testing"

	ptpv2alpha1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// MockHardwareConfigHandler implements HardwareConfigUpdateHandler for testing
type MockHardwareConfigHandler struct {
	LastUpdateConfigs      []ptpv2alpha1.HardwareConfig
	CurrentHardwareConfigs []ptpv2alpha1.HardwareConfig // Configs that are "currently applied" in the system
	UpdateCallCount        int
	UpdateError            error // Set this to simulate update failures
}

func (m *MockHardwareConfigHandler) UpdateHardwareConfig(hwConfigs []ptpv2alpha1.HardwareConfig) error {
	m.LastUpdateConfigs = hwConfigs
	m.UpdateCallCount++
	// Update current configs to simulate what's applied in the system
	m.CurrentHardwareConfigs = make([]ptpv2alpha1.HardwareConfig, len(hwConfigs))
	for i := range hwConfigs {
		m.CurrentHardwareConfigs[i] = *hwConfigs[i].DeepCopy()
	}
	return m.UpdateError
}

func (m *MockHardwareConfigHandler) GetCurrentHardwareConfigs() []ptpv2alpha1.HardwareConfig {
	if m == nil {
		return []ptpv2alpha1.HardwareConfig{}
	}
	// Return a copy of current configs
	result := make([]ptpv2alpha1.HardwareConfig, len(m.CurrentHardwareConfigs))
	for i := range m.CurrentHardwareConfigs {
		result[i] = *m.CurrentHardwareConfigs[i].DeepCopy()
	}
	return result
}

// MockHardwareConfigRestartTrigger implements HardwareConfigRestartTrigger for testing
type MockHardwareConfigRestartTrigger struct {
	RestartTriggerCount int
	CurrentProfiles     []string
	RestartError        error // Set this to simulate restart failures
}

func (m *MockHardwareConfigRestartTrigger) TriggerRestartForHardwareChange() error {
	m.RestartTriggerCount++
	return m.RestartError
}

func (m *MockHardwareConfigRestartTrigger) GetCurrentPTPProfiles() []string {
	if m == nil {
		return []string{}
	}
	return m.CurrentProfiles
}

// Helper function to create a test hardware config
func createTestHardwareConfig(name, profileName, relatedPtpProfile string) ptpv2alpha1.HardwareConfig {
	return ptpv2alpha1.HardwareConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "openshift-ptp",
		},
		Spec: ptpv2alpha1.HardwareConfigSpec{
			Profile: ptpv2alpha1.HardwareProfile{
				Name:        stringPtr(profileName),
				Description: stringPtr("Test profile"),
				ClockChain: &ptpv2alpha1.ClockChain{
					Structure: []ptpv2alpha1.Subsystem{
						{
							Name: "test-subsystem",
							DPLL: ptpv2alpha1.DPLL{
								NetworkInterface: "ens1f0",
							},
							Ethernet: []ptpv2alpha1.Ethernet{
								{
									Ports: []string{"ens1f0"},
								},
							},
						},
					},
				},
			},
			RelatedPtpProfileName: relatedPtpProfile,
		},
	}
}

type statusSyncClient struct {
	client.Client
	config *ptpv2alpha1.HardwareConfig
	writer *statusSyncWriter
}

func (c *statusSyncClient) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	*obj.(*ptpv2alpha1.HardwareConfig) = *c.config.DeepCopy()
	return nil
}

func (c *statusSyncClient) Status() client.SubResourceWriter {
	return c.writer
}

type statusSyncWriter struct {
	client.SubResourceWriter
	config *ptpv2alpha1.HardwareConfig
}

func (w *statusSyncWriter) Update(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
	w.config.Status = obj.(*ptpv2alpha1.HardwareConfig).Status
	return nil
}

func TestSyncHardwareConfigStatuses(t *testing.T) {
	config := createTestHardwareConfig("test-config", "test-profile", "profile-a")
	config.Status.MatchedNodes = []ptpv2alpha1.MatchedNode{{NodeName: "node-a", PtpProfile: "profile-a"}}
	config.Status.Sources = []ptpv2alpha1.SourceStatus{{Name: "PTP"}}

	applied := *config.DeepCopy()
	applied.Status.Sources = []ptpv2alpha1.SourceStatus{
		{Name: "PTP"},
		{Name: "GNSS", Gnss: &ptpv2alpha1.GNSSStatus{TTYDevice: "/dev/ttyS2"}},
	}

	kubeClient := &statusSyncClient{config: &config, writer: &statusSyncWriter{config: &config}}
	reconciler := &HardwareConfigReconciler{
		Client: kubeClient,
		HardwareConfigHandler: &MockHardwareConfigHandler{
			CurrentHardwareConfigs: []ptpv2alpha1.HardwareConfig{applied},
		},
	}

	err := reconciler.syncHardwareConfigStatuses(context.Background(), []ptpv2alpha1.HardwareConfig{config})
	assert.NoError(t, err)

	updated := &ptpv2alpha1.HardwareConfig{}
	assert.NoError(t, kubeClient.Get(context.Background(), client.ObjectKeyFromObject(&config), updated))
	assert.Equal(t, applied.Status.Sources, updated.Status.Sources)
	assert.Equal(t, config.Status.MatchedNodes, updated.Status.MatchedNodes, "unrelated status fields should be preserved")
}

func TestSyncHardwareConfigStatusesWhenApplicableStatusAliasesDaemonStatus(t *testing.T) {
	apiConfig := createTestHardwareConfig("test-config", "test-profile", "profile-a")
	apiConfig.Status.Sources = []ptpv2alpha1.SourceStatus{{
		Name: "GNSS",
		Gnss: &ptpv2alpha1.GNSSStatus{TTYDevice: "/dev/ttyS2"},
	}}
	storedConfig := *apiConfig.DeepCopy()

	// Model UpdateHardwareConfig retaining a shallow copy of applicableConfig:
	// the manager's status replacement also changes applicableConfig, but must
	// not make the sync mistake that the API has already been updated.
	applicableConfig := *apiConfig.DeepCopy()
	managerConfig := applicableConfig
	managerConfig.Status.Sources[0].Gnss = &ptpv2alpha1.GNSSStatus{
		TTYDevice:   "/dev/ttyS2",
		MatchResult: "Matched GNSS tty exposed by USB device 1546:01a9",
	}

	kubeClient := &statusSyncClient{config: &storedConfig, writer: &statusSyncWriter{config: &storedConfig}}
	reconciler := &HardwareConfigReconciler{
		Client: kubeClient,
		HardwareConfigHandler: &MockHardwareConfigHandler{
			CurrentHardwareConfigs: []ptpv2alpha1.HardwareConfig{managerConfig},
		},
	}

	assert.NoError(t, reconciler.syncHardwareConfigStatuses(context.Background(), []ptpv2alpha1.HardwareConfig{applicableConfig}))
	assert.Equal(t, "Matched GNSS tty exposed by USB device 1546:01a9", storedConfig.Status.Sources[0].Gnss.MatchResult)
}

func TestCalculateNodeHardwareConfigs(t *testing.T) {
	testCases := []struct {
		name                 string
		nodeName             string
		activeProfiles       []string
		hwConfigs            []ptpv2alpha1.HardwareConfig
		expectedConfigsCount int
		expectedConfigNames  []string
		description          string
	}{
		{
			name:                 "no hardware configs",
			nodeName:             "test-node",
			activeProfiles:       []string{"ptpconfig_grandmaster"},
			hwConfigs:            []ptpv2alpha1.HardwareConfig{},
			expectedConfigsCount: 0,
			expectedConfigNames:  []string{},
			description:          "Should return empty when no configs provided",
		},
		{
			name:           "single hardware config with matching active profile",
			nodeName:       "test-node",
			activeProfiles: []string{"ptpconfig_grandmaster"},
			hwConfigs: []ptpv2alpha1.HardwareConfig{
				createTestHardwareConfig("gm-config", "grandmaster-profile", "grandmaster"),
			},
			expectedConfigsCount: 1,
			expectedConfigNames:  []string{"grandmaster-profile"},
			description:          "Should include config when related profile is active",
		},
		{
			name:           "single hardware config with non-matching active profile",
			nodeName:       "test-node",
			activeProfiles: []string{"ptpconfig_boundary-clock"},
			hwConfigs: []ptpv2alpha1.HardwareConfig{
				createTestHardwareConfig("gm-config", "grandmaster-profile", "grandmaster"),
			},
			expectedConfigsCount: 0,
			expectedConfigNames:  []string{},
			description:          "Should exclude config when related profile is not active",
		},
		{
			name:           "multiple hardware configs, all matching",
			nodeName:       "worker-node",
			activeProfiles: []string{"ptpconfig_boundary-clock", "ptpconfig_ordinary-clock"},
			hwConfigs: []ptpv2alpha1.HardwareConfig{
				createTestHardwareConfig("bc-config", "boundary-clock-profile", "boundary-clock"),
				createTestHardwareConfig("oc-config", "ordinary-clock-profile", "ordinary-clock"),
			},
			expectedConfigsCount: 2,
			expectedConfigNames:  []string{"boundary-clock-profile", "ordinary-clock-profile"},
			description:          "Should include all configs when all related profiles are active",
		},
		{
			name:           "multiple hardware configs, partial matching",
			nodeName:       "worker-node",
			activeProfiles: []string{"ptpconfig_boundary-clock"},
			hwConfigs: []ptpv2alpha1.HardwareConfig{
				createTestHardwareConfig("bc-config", "boundary-clock-profile", "boundary-clock"),
				createTestHardwareConfig("oc-config", "ordinary-clock-profile", "ordinary-clock"),
			},
			expectedConfigsCount: 1,
			expectedConfigNames:  []string{"boundary-clock-profile"},
			description:          "Should only include configs whose related profiles are active",
		},
		{
			name:           "hardware config without related profile",
			nodeName:       "test-node",
			activeProfiles: []string{"ptpconfig_grandmaster"},
			hwConfigs: []ptpv2alpha1.HardwareConfig{
				createTestHardwareConfig("no-profile-config", "some-profile", ""), // Empty relatedPtpProfileName
			},
			expectedConfigsCount: 0,
			expectedConfigNames:  []string{},
			description:          "Should exclude configs without relatedPtpProfileName",
		},
		{
			name:           "no active profiles - excludes all configs",
			nodeName:       "test-node",
			activeProfiles: []string{},
			hwConfigs: []ptpv2alpha1.HardwareConfig{
				createTestHardwareConfig("gm-config", "grandmaster-profile", "grandmaster"),
			},
			expectedConfigsCount: 0,
			expectedConfigNames:  []string{},
			description:          "Should exclude all configs when no active profiles (no profiles means no hardware configs needed)",
		},
		{
			name:           "no active profiles - excludes all configs",
			nodeName:       "test-node",
			activeProfiles: []string{}, // Empty list means no active profiles
			hwConfigs: []ptpv2alpha1.HardwareConfig{
				createTestHardwareConfig("gm-config", "grandmaster-profile", "grandmaster"),
			},
			expectedConfigsCount: 0,
			expectedConfigNames:  []string{},
			description:          "Should exclude all configs when no active profiles exist",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Always provide a mock ConfigUpdate (required field)
			// Use empty profiles list if nil is specified in test
			activeProfiles := tc.activeProfiles
			if activeProfiles == nil {
				activeProfiles = []string{} // Default to empty list
			}
			mockTrigger := &MockHardwareConfigRestartTrigger{
				CurrentProfiles: activeProfiles,
			}

			reconciler := &HardwareConfigReconciler{
				NodeName:     tc.nodeName,
				ConfigUpdate: mockTrigger, // Always set - required field
			}

			result := reconciler.calculateNodeHardwareConfigs(context.TODO(), tc.hwConfigs)

			assert.Len(t, result, tc.expectedConfigsCount,
				"%s: Expected %d hardware configs, got %d", tc.description, tc.expectedConfigsCount, len(result))

			var actualConfigNames []string
			for _, hwConfig := range result {
				if hwConfig.Spec.Profile.Name != nil {
					actualConfigNames = append(actualConfigNames, *hwConfig.Spec.Profile.Name)
				}
			}
			assert.ElementsMatch(t, tc.expectedConfigNames, actualConfigNames,
				"%s: Expected config names %v, got %v", tc.description, tc.expectedConfigNames, actualConfigNames)
		})
	}
}

// TestDiffHardwareConfigs tests the config diff logic using maps
func TestDiffHardwareConfigs(t *testing.T) {
	t.Run("empty configs have no changes", func(t *testing.T) {
		oldMap := sliceToHardwareConfigMap([]ptpv2alpha1.HardwareConfig{})
		diff := diffHardwareConfigs(oldMap, []ptpv2alpha1.HardwareConfig{})
		assert.False(t, diff.HasChanges())
	})

	t.Run("different lengths are detected as change", func(t *testing.T) {
		cfg1 := createTestHardwareConfig("config1", "profile1", "ptp1")
		oldMap := sliceToHardwareConfigMap([]ptpv2alpha1.HardwareConfig{cfg1})
		diff := diffHardwareConfigs(oldMap, []ptpv2alpha1.HardwareConfig{})
		assert.True(t, diff.HasChanges())
		assert.Len(t, diff.Removed, 1)
	})

	t.Run("same configs have no changes", func(t *testing.T) {
		cfg1 := createTestHardwareConfig("config1", "profile1", "ptp1")
		cfg2 := createTestHardwareConfig("config1", "profile1", "ptp1")
		oldMap := sliceToHardwareConfigMap([]ptpv2alpha1.HardwareConfig{cfg1})
		diff := diffHardwareConfigs(oldMap, []ptpv2alpha1.HardwareConfig{cfg2})
		assert.False(t, diff.HasChanges())
	})

	t.Run("different configs are detected as modified", func(t *testing.T) {
		cfg1 := createTestHardwareConfig("config1", "profile1", "ptp1")
		cfg2 := createTestHardwareConfig("config1", "profile2", "ptp1") // Different profile name
		oldMap := sliceToHardwareConfigMap([]ptpv2alpha1.HardwareConfig{cfg1})
		diff := diffHardwareConfigs(oldMap, []ptpv2alpha1.HardwareConfig{cfg2})
		assert.True(t, diff.HasChanges())
		assert.Len(t, diff.Modified, 1)
	})

	t.Run("added config is detected", func(t *testing.T) {
		cfg1 := createTestHardwareConfig("config1", "profile1", "ptp1")
		cfg2 := createTestHardwareConfig("config2", "profile2", "ptp2")
		oldMap := sliceToHardwareConfigMap([]ptpv2alpha1.HardwareConfig{cfg1})
		diff := diffHardwareConfigs(oldMap, []ptpv2alpha1.HardwareConfig{cfg1, cfg2})
		assert.True(t, diff.HasChanges())
		assert.Len(t, diff.Added, 1)
		assert.Equal(t, "config2", diff.Added[0].Name)
	})

	t.Run("removed config is detected", func(t *testing.T) {
		cfg1 := createTestHardwareConfig("config1", "profile1", "ptp1")
		cfg2 := createTestHardwareConfig("config2", "profile2", "ptp2")
		oldMap := sliceToHardwareConfigMap([]ptpv2alpha1.HardwareConfig{cfg1, cfg2})
		diff := diffHardwareConfigs(oldMap, []ptpv2alpha1.HardwareConfig{cfg1})
		assert.True(t, diff.HasChanges())
		assert.Len(t, diff.Removed, 1)
		assert.Equal(t, "config2", diff.Removed[0].Name)
	})
}

type hardwareConfigListClient struct {
	client.Client
	configs []ptpv2alpha1.HardwareConfig
}

func (c *hardwareConfigListClient) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	list.(*ptpv2alpha1.HardwareConfigList).Items = c.configs
	return nil
}

func TestLastHardwareConfigRemovalRetriesAndRestarts(t *testing.T) {
	old := createTestHardwareConfig("config1", "profile1", "active-profile")
	handler := &MockHardwareConfigHandler{UpdateError: errors.New("update failed")}
	trigger := &MockHardwareConfigRestartTrigger{CurrentProfiles: []string{"ptpconfig_active-profile"}}
	r := &HardwareConfigReconciler{Client: &hardwareConfigListClient{}, HardwareConfigHandler: handler, ConfigUpdate: trigger,
		lastAppliedConfigs: map[string]ptpv2alpha1.HardwareConfig{old.Name: old}}
	result, err := r.reconcileAllConfigs(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, backoffTime, result.RequeueAfter)
	assert.Zero(t, trigger.RestartTriggerCount)
	handler.UpdateError = nil
	result, err = r.reconcileAllConfigs(context.Background())
	assert.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	assert.Empty(t, handler.LastUpdateConfigs)
	assert.Equal(t, 2, handler.UpdateCallCount)
	assert.Equal(t, 1, trigger.RestartTriggerCount)
}

// TestReconcileWhenNothingChanged tests that diffHardwareConfigs detects no changes for identical configs
func TestReconcileWhenNothingChanged(t *testing.T) {
	initialConfigs := []ptpv2alpha1.HardwareConfig{
		createTestHardwareConfig("config1", "profile1", "active-profile"),
	}

	// Test that diffHardwareConfigs correctly identifies unchanged configs
	oldMap := sliceToHardwareConfigMap(initialConfigs)
	diff := diffHardwareConfigs(oldMap, initialConfigs)
	assert.False(t, diff.HasChanges(), "Same configs should have no changes")
}

// TestMockHandlerReturnsError tests that the mock handler returns configured errors
func TestMockHandlerReturnsError(t *testing.T) {
	mockHandler := &MockHardwareConfigHandler{
		UpdateError: errors.New("update failed"),
	}

	newConfigs := []ptpv2alpha1.HardwareConfig{
		createTestHardwareConfig("config1", "profile1-modified", "active-profile"),
	}

	// Verify mock returns error as configured
	err := mockHandler.UpdateHardwareConfig(newConfigs)
	assert.Error(t, err, "Mock should return configured error")
	assert.Equal(t, 1, mockHandler.UpdateCallCount, "Update should have been called once")
}

// TestReconcileEmptyToSomething tests that change from empty to something is detected
func TestReconcileEmptyToSomething(t *testing.T) {
	emptyConfigs := []ptpv2alpha1.HardwareConfig{}
	someConfigs := []ptpv2alpha1.HardwareConfig{
		createTestHardwareConfig("config1", "profile1", "ptp1"),
	}

	// Empty to something should be detected as change
	emptyMap := sliceToHardwareConfigMap(emptyConfigs)
	someMap := sliceToHardwareConfigMap(someConfigs)
	diff1 := diffHardwareConfigs(emptyMap, someConfigs)
	diff2 := diffHardwareConfigs(someMap, emptyConfigs)
	assert.True(t, diff1.HasChanges(), "Empty to something should be detected as change")
	assert.True(t, diff2.HasChanges(), "Something to empty should be detected as change")
}

func TestHardwareConfigReconcilerFields(t *testing.T) {
	mockHandler := &MockHardwareConfigHandler{}
	mockTrigger := &MockHardwareConfigRestartTrigger{}

	reconciler := &HardwareConfigReconciler{
		NodeName:              "test-node",
		HardwareConfigHandler: mockHandler,
		ConfigUpdate:          mockTrigger,
	}

	assert.Equal(t, "test-node", reconciler.NodeName)
	assert.NotNil(t, reconciler.HardwareConfigHandler)
	assert.NotNil(t, reconciler.ConfigUpdate)
}
