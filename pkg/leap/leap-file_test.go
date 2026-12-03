package leap

import (
	"bytes"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	leaphash "github.com/facebook/time/leaphash"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/testhelpers"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ublox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestMain(m *testing.M) {
	teardownTests := testhelpers.SetupTests()
	defer teardownTests()
	os.Exit(m.Run())
}

func readTestData(t *testing.T) *LeapFile {
	leapFile := "testdata/leap-seconds.list"
	b, err := os.ReadFile(leapFile)
	assert.Equal(t, nil, err)
	leapData, err := parseLeapFile(b)
	assert.Equal(t, nil, err)
	return leapData
}

func Test_updateLeapFile(t *testing.T) {
	leapTime := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)
	updateTime := time.Date(2024, time.May, 8, 0, 0, 0, 0, time.UTC)
	leapSec := 38
	leapData := readTestData(t)
	lm := &LeapManager{
		UbloxLsInd: make(chan TimeLsIndication),
		Close:      make(chan bool),
		leapFile:   *leapData,
	}
	lm.updateLeapFile(leapTime, leapSec, updateTime)
	buf, err := lm.renderLeapData()
	assert.Equal(t, nil, err)
	hash := leaphash.Compute(buf.String())
	assert.Equal(t, hash, lm.leapFile.Hash)
}

func Test_RenderLeapFile(t *testing.T) {
	leapData := readTestData(t)
	lm := &LeapManager{
		UbloxLsInd: make(chan TimeLsIndication),
		Close:      make(chan bool),
		leapFile:   *leapData,
	}
	l, err := lm.renderLeapData()

	assert.Equal(t, nil, err)
	desired, err := os.ReadFile("testdata/leap-seconds.list.rendered")
	assert.Equal(t, nil, err)
	assert.True(t, bytes.Equal(l.Bytes(), desired))
}

// This testcase checks no update
func Test_processLeapIndication_FutureLeapZero(t *testing.T) {
	leapData := readTestData(t)
	lm := &LeapManager{
		UbloxLsInd:         make(chan TimeLsIndication),
		Close:              make(chan bool),
		leapFile:           *leapData,
		allowedLeapSources: map[uint8]bool{ublox.LeapSourceGPS: true},
	}

	ind := ublox.TimeLs{
		SrcOfCurrLs:   2,
		CurrLs:        18,
		SrcOfLsChange: 2,
		LsChange:      0,
		TimeToLsEvent: 74329702,
		DateOfLsGpsWn: 2441,
		DateOfLsGpsDn: 7,
		Valid:         3,
	}
	res, err := lm.processLeapIndication(&ind)
	assert.NoError(t, err)
	assert.Nil(t, res)
}

func Test_processLeapIndication_FutureLeapNotZero(t *testing.T) {
	leapData := readTestData(t)
	lm := &LeapManager{
		UbloxLsInd:         make(chan TimeLsIndication),
		Close:              make(chan bool),
		leapFile:           *leapData,
		allowedLeapSources: map[uint8]bool{ublox.LeapSourceGPS: true},
	}

	ind := ublox.TimeLs{
		SrcOfCurrLs:   2,
		CurrLs:        18,
		SrcOfLsChange: 2,
		LsChange:      1,
		TimeToLsEvent: 74329702,
		DateOfLsGpsWn: 2441,
		DateOfLsGpsDn: 7,
		Valid:         3,
	}
	res, err := lm.processLeapIndication(&ind)
	assert.NoError(t, err)
	assert.NotNil(t, res)
	assert.WithinDuration(t, time.Now().UTC(), res.updateTime, 1*time.Second)
	deltaHours, err := time.ParseDuration(fmt.Sprintf("%dh",
		ind.DateOfLsGpsWn*7*24+uint(ind.DateOfLsGpsDn)*24))
	assert.NoError(t, err)
	assert.WithinDuration(t, res.leapTime, time.Date(1980, time.January, 6, 0, 0, 0, 0, time.UTC).Add(deltaHours), 0*time.Second)
	assert.Equal(t, int(ind.CurrLs+ind.LsChange+19), res.leapSec)
}

func Test_processLeapIndication_MissedLeapZero(t *testing.T) {
	leapData := readTestData(t)
	lm := &LeapManager{
		UbloxLsInd:         make(chan TimeLsIndication),
		Close:              make(chan bool),
		leapFile:           *leapData,
		allowedLeapSources: map[uint8]bool{ublox.LeapSourceGPS: true},
	}

	ind := ublox.TimeLs{
		SrcOfCurrLs:   2,
		CurrLs:        19,
		SrcOfLsChange: 2,
		LsChange:      0,
		TimeToLsEvent: 74329702,
		DateOfLsGpsWn: 2441,
		DateOfLsGpsDn: 7,
		Valid:         3,
	}
	res, err := lm.processLeapIndication(&ind)
	assert.NoError(t, err)
	assert.NotNil(t, res)
	assert.WithinDuration(t, time.Now().UTC(), res.updateTime, 1*time.Second)
	assert.WithinDuration(t, res.leapTime, time.Now().UTC().Add(-60*time.Second), 1*time.Second)
	assert.Equal(t, int(ind.CurrLs+ind.LsChange+19), res.leapSec)
}

func Test_processLeapIndication_MissedLeapNotZero(t *testing.T) {
	leapData := readTestData(t)
	lm := &LeapManager{
		UbloxLsInd:         make(chan TimeLsIndication),
		Close:              make(chan bool),
		leapFile:           *leapData,
		allowedLeapSources: map[uint8]bool{ublox.LeapSourceGPS: true},
	}

	ind := ublox.TimeLs{
		SrcOfCurrLs:   2,
		CurrLs:        19,
		SrcOfLsChange: 2,
		LsChange:      0,
		TimeToLsEvent: -109267494,
		DateOfLsGpsWn: 2138, // (2021, 1, 1)
		DateOfLsGpsDn: 5,    // (2021, 1, 1)
		Valid:         3,
	}
	res, err := lm.processLeapIndication(&ind)
	assert.NoError(t, err)
	assert.NotNil(t, res)
	assert.WithinDuration(t, time.Now().UTC(), res.updateTime, 1*time.Second)
	assert.WithinDuration(t, res.leapTime, time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC), 1*time.Second)
	assert.Equal(t, int(ind.CurrLs+ind.LsChange+19), res.leapSec)
	fmt.Println(res.updateTime)
	fmt.Println(res.leapSec)
	fmt.Println(res.leapTime)
}

func Test_processLeapIndication_BeiDouAllowed(t *testing.T) {
	leapData := readTestData(t)
	lm := &LeapManager{
		UbloxLsInd:         make(chan TimeLsIndication),
		Close:              make(chan bool),
		leapFile:           *leapData,
		allowedLeapSources: map[uint8]bool{ublox.LeapSourceGPS: true, ublox.LeapSourceBeiDou: true},
	}

	ind := ublox.TimeLs{
		SrcOfCurrLs:   ublox.LeapSourceBeiDou,
		CurrLs:        18,
		SrcOfLsChange: ublox.LeapSourceBeiDou,
		LsChange:      1,
		TimeToLsEvent: 74329702,
		DateOfLsGpsWn: 2441,
		DateOfLsGpsDn: 7,
		Valid:         3,
	}
	res, err := lm.processLeapIndication(&ind)
	assert.NoError(t, err)
	assert.NotNil(t, res)
	assert.Equal(t, int(ind.CurrLs+ind.LsChange+19), res.leapSec)
}

func Test_processLeapIndication_SourceRejected(t *testing.T) {
	leapData := readTestData(t)
	lm := &LeapManager{
		UbloxLsInd:         make(chan TimeLsIndication),
		Close:              make(chan bool),
		leapFile:           *leapData,
		allowedLeapSources: map[uint8]bool{ublox.LeapSourceGPS: true},
	}

	ind := ublox.TimeLs{
		SrcOfCurrLs:   ublox.LeapSourceBeiDou,
		CurrLs:        18,
		SrcOfLsChange: ublox.LeapSourceBeiDou,
		LsChange:      1,
		TimeToLsEvent: 74329702,
		DateOfLsGpsWn: 2441,
		DateOfLsGpsDn: 7,
		Valid:         3,
	}
	res, err := lm.processLeapIndication(&ind)
	assert.NoError(t, err)
	assert.Nil(t, res)
}

func Test_SetAllowedLeapSources(t *testing.T) {
	lm := &LeapManager{
		allowedLeapSources: map[uint8]bool{ublox.LeapSourceGPS: true},
	}
	newSources := map[uint8]bool{
		ublox.LeapSourceGPS:    true,
		ublox.LeapSourceBeiDou: true,
		ublox.LeapSourceNavIC:  true,
	}
	lm.SetAllowedLeapSources(newSources)
	assert.True(t, lm.allowedLeapSources[ublox.LeapSourceGPS])
	assert.True(t, lm.allowedLeapSources[ublox.LeapSourceBeiDou])
	assert.True(t, lm.allowedLeapSources[ublox.LeapSourceNavIC])
	assert.False(t, lm.allowedLeapSources[ublox.LeapSourceGLONASS])
}

func Test_populateLeapDataCmGood(t *testing.T) {
	cm := &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-ptp", Name: "leap-configmap"},
		Data: map[string]string{
			"test-node-name": `# Do not edit
# This file is generated automatically by linuxptp-daemon
#$	3927775672
#@	4291747200
3692217600     37    # 1 Jan 2017`,
		},
	}
	os.Setenv("NODE_NAME", "test-node-name")
	client := fake.NewSimpleClientset(cm)
	lm := &LeapManager{
		UbloxLsInd:  make(chan TimeLsIndication),
		Close:       make(chan bool),
		client:      client,
		namespace:   "openshift-ptp",
		retryUpdate: false,
	}
	err := lm.populateLeapData()
	assert.NoError(t, err)
	assert.Equal(t, "4291747200", lm.leapFile.ExpirationTime)
	assert.Equal(t, "3927775672", lm.leapFile.UpdateTime)
	assert.Equal(t, "3692217600", lm.leapFile.LeapEvents[0].LeapTime)
	assert.Equal(t, 1, len(lm.leapFile.LeapEvents))
	assert.Equal(t, 37, lm.leapFile.LeapEvents[0].LeapSec)
}

func Test_populateLeapDataCmBadSec(t *testing.T) {
	cm := &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-ptp", Name: "leap-configmap"},
		Data: map[string]string{
			"test-node-name": `# Do not edit
# This file is generated automatically by linuxptp-daemon
#$	3927775672
#@	4291747200
3692217600     3a    # 1 Jan 2017`,
		},
	}
	os.Setenv("NODE_NAME", "test-node-name")
	client := fake.NewSimpleClientset(cm)
	lm := &LeapManager{
		UbloxLsInd:  make(chan TimeLsIndication),
		Close:       make(chan bool),
		client:      client,
		namespace:   "openshift-ptp",
		retryUpdate: false,
	}
	err := lm.populateLeapData()
	assert.Error(t, err)
}

func Test_populateLeapDataCmBadTime(t *testing.T) {
	cm := &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-ptp", Name: "leap-configmap"},
		Data: map[string]string{
			"test-node-name": `# Do not edit
# This file is generated automatically by linuxptp-daemon
#$	3927775672
#@	4291747200
369221760a     37    # 1 Jan 2017`,
		},
	}
	os.Setenv("NODE_NAME", "test-node-name")
	client := fake.NewSimpleClientset(cm)
	lm := &LeapManager{
		UbloxLsInd:  make(chan TimeLsIndication),
		Close:       make(chan bool),
		client:      client,
		namespace:   "openshift-ptp",
		retryUpdate: false,
	}
	err := lm.populateLeapData()
	assert.Error(t, err)
}

func Test_populateWithFile(t *testing.T) {
	os.Setenv("NODE_NAME", "test-node-name")
	cm := &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-ptp", Name: "leap-configmap"},
	}
	client := fake.NewSimpleClientset(cm)
	lm := &LeapManager{
		UbloxLsInd:   make(chan TimeLsIndication),
		Close:        make(chan bool),
		client:       client,
		namespace:    "openshift-ptp",
		retryUpdate:  false,
		leapFilePath: "testdata",
		leapFileName: "leap-seconds.list",
	}
	err := lm.populateLeapData()
	assert.NoError(t, err)
}

func Test_handleLeapIndication(t *testing.T) {
	cm := &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-ptp", Name: "leap-configmap"},
		Data: map[string]string{
			"test-node-name": `# Do not edit
# This file is generated automatically by linuxptp-daemon
#$	3927775672
#@	4291747200
3692217600     37    # 1 Jan 2017`,
		},
	}
	os.Setenv("NODE_NAME", "test-node-name")
	client := fake.NewSimpleClientset(cm)
	lm := &LeapManager{
		UbloxLsInd:         make(chan TimeLsIndication),
		Close:              make(chan bool),
		client:             client,
		namespace:          "openshift-ptp",
		retryUpdate:        false,
		allowedLeapSources: map[uint8]bool{ublox.LeapSourceGPS: true},
	}
	err := lm.populateLeapData()
	assert.NoError(t, err)
	assert.Equal(t, 1, len(lm.leapFile.LeapEvents))
	data := &ublox.TimeLs{
		SrcOfCurrLs:   2,
		CurrLs:        18,
		SrcOfLsChange: 2,
		LsChange:      1,
		TimeToLsEvent: 10000,
		DateOfLsGpsWn: 2321,
		DateOfLsGpsDn: 1,
		Valid:         3,
	}
	lm.handleLeapIndication(data)
	assert.Equal(t, 2, len(lm.leapFile.LeapEvents))
	assert.Equal(t, 38, lm.leapFile.LeapEvents[1].LeapSec)
	assert.Equal(t, "3928780800", lm.leapFile.LeapEvents[1].LeapTime)
	assert.Equal(t, "4291747200", lm.leapFile.ExpirationTime)
}

func Test_IsLeapInWindow_Pos(t *testing.T) {
	now := time.Now().UTC()
	startTime := time.Date(1900, time.January, 1, 0, 0, 0, 0, time.UTC)
	diff := now.Sub(startTime)
	leapTime := fmt.Sprintf("%d", int(diff.Seconds()))
	lm := &LeapManager{

		leapFile: LeapFile{
			LeapEvents: []LeapEvent{
				{
					LeapTime: leapTime,
				},
			},
		},
	}
	res := lm.IsLeapInWindow(now, -1*time.Second, time.Second)
	assert.True(t, res)
}
func Test_IsLeapInWindow_Neg(t *testing.T) {
	now := time.Now().UTC()
	startTime := time.Date(1900, time.January, 1, 0, 0, 0, 0, time.UTC)
	diff := now.Sub(startTime)
	leapTime := fmt.Sprintf("%d", int(diff.Seconds())-1)
	lm := &LeapManager{

		leapFile: LeapFile{
			LeapEvents: []LeapEvent{
				{
					LeapTime: leapTime,
				},
			},
		},
	}
	res := lm.IsLeapInWindow(now, -1*time.Second, time.Second)
	assert.False(t, res)
}

func Test_SetPtp4lConfigPath(t *testing.T) {
	path := "test"
	lm := &LeapManager{}
	lm.SetPtp4lConfigPath(path)
	assert.Equal(t, path, lm.ptp4lConfigPath)
}

func Test_New_Good(t *testing.T) {
	cm := &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-ptp", Name: "leap-configmap"},
		Data: map[string]string{
			"test-node-name": `# Do not edit
# This file is generated automatically by linuxptp-daemon
#$	3927775672
#@	4291747200
3692217600     37    # 1 Jan 2017`,
		},
	}
	os.Setenv("NODE_NAME", "test-node-name")
	client := fake.NewSimpleClientset(cm)
	lm, err := New(client, "openshift-ptp")

	assert.NoError(t, err)
	assert.Equal(t, 1, len(lm.leapFile.LeapEvents))
	offset := GetUtcOffset()
	assert.Equal(t, 37, offset)
	lm.Stop()
}

func Test_Run(t *testing.T) {
	cm := &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-ptp", Name: "leap-configmap"},
		Data: map[string]string{
			"test-node-name": `# Do not edit
# This file is generated automatically by linuxptp-daemon
#$	3927775672
#@	4291747200
3692217600     37    # 1 Jan 2017`,
		},
	}
	os.Setenv("NODE_NAME", "test-node-name")
	client := fake.NewSimpleClientset(cm)
	lm, err := New(client, "openshift-ptp")

	assert.NoError(t, err)
	go lm.Run()
	assert.Same(t, lm, GetManager())
	var timeLs = &ublox.TimeLs{
		SrcOfCurrLs:   2,
		CurrLs:        19,
		SrcOfLsChange: 2,
		LsChange:      0,
		TimeToLsEvent: 0,
		DateOfLsGpsWn: 0,
		DateOfLsGpsDn: 0,
		Valid:         3,
	}
	select {
	case lm.UbloxLsInd <- TimeLsIndication{TimeLs: *timeLs}:
	case <-time.After(100 * time.Millisecond):
		assert.FailNow(t, "failed to send event to leap manager")
	}
	assert.Eventually(t, func() bool { return GetUtcOffset() == 38 }, time.Second, time.Millisecond)
	lm.Stop()
	assert.Nil(t, GetManager())
}

func TestManagerLifecycle(t *testing.T) {
	for _, startWorker := range []bool{false, true} {
		t.Run(fmt.Sprintf("startWorker=%t", startWorker), func(t *testing.T) {
			require.NoError(t, MockLeapFile())
			manager := GetManager()
			require.NotNil(t, manager)
			manager.Stop()
			manager, err := New(manager.client, manager.namespace)
			require.NoError(t, err)
			defer manager.Stop()
			if startWorker {
				go manager.Run()
			}
			var workers sync.WaitGroup
			for range 8 {
				workers.Go(func() {
					registered, newErr := New(manager.client, manager.namespace)
					assert.NoError(t, newErr)
					assert.Same(t, manager, registered)
					assert.Same(t, manager, GetManager())
					assert.Equal(t, 37, GetUtcOffset())
				})
			}
			workers.Wait()
			for range 8 {
				workers.Go(manager.Stop)
			}
			workers.Wait()
			assert.Nil(t, GetManager())
			manager.Run()
			assert.Nil(t, GetManager())
		})
	}
}

func TestManagerConcurrentOffsetUpdates(t *testing.T) {
	require.NoError(t, MockLeapFile())
	manager := GetManager()
	require.NotNil(t, manager)
	defer manager.Stop()
	var workers sync.WaitGroup
	workers.Go(func() {
		for index := range 100 {
			manager.handleLeapIndication(&ublox.TimeLs{
				SrcOfCurrLs: ublox.LeapSourceGPS,
				CurrLs:      int8(18 + index%2),
				Valid:       curreLsValidMask | timeToLsEventValidMask,
			})
		}
	})
	workers.Go(func() {
		for range 100 {
			sources := map[uint8]bool{ublox.LeapSourceGPS: true}
			manager.SetAllowedLeapSources(sources)
			sources[ublox.LeapSourceGPS] = false
			manager.SetPtp4lConfigPath("ptp4l.0.config")
		}
	})
	for range 4 {
		workers.Go(func() {
			for range 100 {
				assert.Contains(t, []int{37, 38}, GetUtcOffset())
				manager.IsLeapInWindow(time.Now().UTC(), -time.Hour, -time.Second)
			}
		})
	}
	workers.Wait()
	assert.Equal(t, 38, GetUtcOffset())
}

func TestManagerConcurrentPublicationAndRemoval(t *testing.T) {
	require.NoError(t, MockLeapFile())
	previous := GetManager()
	require.NotNil(t, previous)
	previous.Stop()
	var workers sync.WaitGroup
	managers := make(chan *LeapManager, 8)
	for range cap(managers) {
		workers.Go(func() {
			manager, err := New(previous.client, previous.namespace)
			assert.NoError(t, err)
			managers <- manager
		})
	}
	workers.Wait()
	close(managers)
	manager := GetManager()
	require.NotNil(t, manager)
	defer manager.Stop()
	for registered := range managers {
		assert.Same(t, manager, registered)
	}
	previous.Run()
	assert.Same(t, manager, GetManager())
	go manager.Run()
	for range 4 {
		workers.Go(func() {
			for range 100 {
				if registered := GetManager(); registered != nil {
					assert.Same(t, manager, registered)
				}
			}
		})
	}
	workers.Go(manager.Stop)
	workers.Wait()
	assert.Nil(t, GetManager())
}

func TestManagerOffsetReadDuringConfigMapUpdate(t *testing.T) {
	require.NoError(t, MockLeapFile())
	manager := GetManager()
	require.NotNil(t, manager)
	defer manager.Stop()
	client, ok := manager.client.(*fake.Clientset)
	require.True(t, ok)
	updating := make(chan struct{})
	release := make(chan struct{})
	client.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		close(updating)
		<-release
		return false, nil, nil
	})
	updated := make(chan struct{})
	var readDone chan struct{}
	go func() {
		defer close(updated)
		manager.handleLeapIndication(&ublox.TimeLs{
			SrcOfCurrLs: ublox.LeapSourceGPS,
			CurrLs:      19,
			Valid:       curreLsValidMask | timeToLsEventValidMask,
		})
	}()
	defer func() {
		close(release)
		<-updated
		if readDone != nil {
			<-readDone
		}
	}()
	select {
	case <-updating:
	case <-time.After(time.Second):
		t.Fatal("leap update did not reach the configmap client")
	}
	offset := make(chan int, 1)
	readDone = make(chan struct{})
	go func() {
		defer close(readDone)
		offset <- GetUtcOffset()
	}()
	select {
	case value := <-offset:
		assert.Equal(t, 38, value)
	case <-time.After(time.Second):
		t.Error("UTC read blocked on configmap I/O")
	}
}
