// Copyright 2026 NetApp, Inc. All Rights Reserved.

package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"golang.org/x/time/rate"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/netapp/trident/config"
	"github.com/netapp/trident/core/cache"
	"github.com/netapp/trident/logging"
	mockpersistentstore "github.com/netapp/trident/mocks/mock_persistent_store"
	mockstorage "github.com/netapp/trident/mocks/mock_storage"
	persistentstore "github.com/netapp/trident/persistent_store"
	"github.com/netapp/trident/storage"
	"github.com/netapp/trident/storage/fake"
	sa "github.com/netapp/trident/storage_attribute"
	storageclass "github.com/netapp/trident/storage_class"
	drivers "github.com/netapp/trident/storage_drivers"
	fakedriver "github.com/netapp/trident/storage_drivers/fake"
	tu "github.com/netapp/trident/storage_drivers/fake/test_utils"
	"github.com/netapp/trident/utils/errors"
	"github.com/netapp/trident/utils/models"
)

func TestMain(m *testing.M) {
	// Disable any standard log output
	logging.InitLogOutput(io.Discard)

	// Use shorter VP sync backoff intervals in orchestrator unit tests.
	vpSyncRateLimiterBackoffInitial = 10 * time.Millisecond
	vpStoreBackoffInitialInterval = 10 * time.Millisecond
	vpStoreBackoffMaxInterval = 50 * time.Millisecond

	os.Exit(m.Run())
}

const vpSyncTestEventuallyTimeout = 5 * time.Second

func withUnlimitedVPSyncRateLimiter(t *testing.T) {
	t.Helper()
	origLimiter := vpSyncRateLimiter
	vpSyncRateLimiter = rate.NewLimiter(rate.Limit(1000), 1000)
	t.Cleanup(func() { vpSyncRateLimiter = origLimiter })
}

var (
	inMemoryClient *persistentstore.InMemoryClient
	ctx            = context.Background
	coreCtx        = context.WithValue(ctx(), logging.ContextKeyLogLayer, logging.LogLayerCore)
)

func init() {
	testing.Init()
	inMemoryClient = persistentstore.NewInMemoryClient()
}

type deleteTest struct {
	name            string
	expectedSuccess bool
}

type recoveryTest struct {
	name           string
	volumeConfig   *storage.VolumeConfig
	snapshotConfig *storage.SnapshotConfig
	expectDestroy  bool
}

func cleanup(t *testing.T, o *TridentOrchestrator) {
	// Wait for any detached background goroutines (e.g. async volume-publication
	// sync) before tearing down, so they cannot touch a completed *testing.T.
	o.bgTasks.stop()

	err := o.storeClient.DeleteBackends(ctx())
	if err != nil && !persistentstore.MatchKeyNotFoundErr(err) {
		t.Fatal("Unable to clean up backends: ", err)
	}
	storageClasses, err := o.storeClient.GetStorageClasses(ctx())
	if err != nil && !persistentstore.MatchKeyNotFoundErr(err) {
		t.Fatal("Unable to retrieve storage classes: ", err)
	} else if err == nil {
		for _, psc := range storageClasses {
			sc := storageclass.NewFromPersistent(psc)
			err := o.storeClient.DeleteStorageClass(ctx(), sc)
			if err != nil {
				t.Fatalf("Unable to clean up storage class %s: %v", sc.GetName(), err)
			}
		}
	}
	err = o.storeClient.DeleteVolumes(ctx())
	if err != nil && !persistentstore.MatchKeyNotFoundErr(err) {
		t.Fatal("Unable to clean up volumes: ", err)
	}
	err = o.storeClient.DeleteSnapshots(ctx())
	if err != nil && !persistentstore.MatchKeyNotFoundErr(err) {
		t.Fatal("Unable to clean up snapshots: ", err)
	}

	// Clear the InMemoryClient state so that it looks like we're
	// bootstrapping afresh next time.
	if err = inMemoryClient.Stop(); err != nil {
		t.Fatalf("Unable to stop in memory client for orchestrator: %v", o)
	}
}

func diffConfig(expected, got interface{}, fieldToSkip string) []string {
	diffs := make([]string, 0)
	expectedStruct := reflect.Indirect(reflect.ValueOf(expected))
	gotStruct := reflect.Indirect(reflect.ValueOf(got))

	for i := 0; i < expectedStruct.NumField(); i++ {

		// Optionally skip a field
		typeName := expectedStruct.Type().Field(i).Name
		if typeName == fieldToSkip {
			continue
		}

		// Compare each field in the structs
		expectedField := expectedStruct.FieldByName(typeName).Interface()
		gotField := gotStruct.FieldByName(typeName).Interface()

		if !reflect.DeepEqual(expectedField, gotField) {
			diffs = append(diffs, fmt.Sprintf("%s: expected %v, got %v", typeName, expectedField, gotField))
		}
	}

	return diffs
}

// To be called after reflect.DeepEqual has failed.
func diffExternalBackends(t *testing.T, expected, got *storage.BackendExternal) {
	diffs := make([]string, 0)

	if expected.Name != got.Name {
		diffs = append(diffs, fmt.Sprintf("Name: expected %s, got %s", expected.Name, got.Name))
	}
	if expected.State != got.State {
		diffs = append(diffs, fmt.Sprintf("Online: expected %s, got %s", expected.State, got.State))
	}

	// Diff configs
	expectedConfig := expected.Config
	gotConfig := got.Config

	expectedConfigTypeName := reflect.TypeOf(expectedConfig).Name()
	gotConfigTypeName := reflect.TypeOf(gotConfig).Name()
	if expectedConfigTypeName != gotConfigTypeName {
		t.Errorf("Config type mismatch: %v != %v", expectedConfigTypeName, gotConfigTypeName)
	}

	expectedConfigValue := reflect.ValueOf(expectedConfig)
	gotConfigValue := reflect.ValueOf(gotConfig)

	expectedCSDCIntf := expectedConfigValue.FieldByName("CommonStorageDriverConfig").Interface()
	gotCSDCIntf := gotConfigValue.FieldByName("CommonStorageDriverConfig").Interface()

	var configDiffs []string

	// Compare the common storage driver config
	configDiffs = diffConfig(expectedCSDCIntf, gotCSDCIntf, "")
	diffs = append(diffs, configDiffs...)

	// Compare the base config, without the common storage driver config
	configDiffs = diffConfig(expectedConfig, gotConfig, "CommonStorageDriverConfig")
	diffs = append(diffs, configDiffs...)

	t.Logf("expectedConfig %v", expectedConfig)
	t.Logf("gotConfig %v", gotConfig)
	t.Logf("diffs %v", diffs)
	// Diff storage
	for name, expectedVC := range expected.Storage {
		if gotVC, ok := got.Storage[name]; !ok {
			diffs = append(diffs, fmt.Sprintf("Storage: did not get expected VC %s", name))
		} else if !reflect.DeepEqual(expectedVC, gotVC) {
			expectedJSON, err := json.Marshal(expectedVC)
			if err != nil {
				t.Fatal("Unable to marshal expected JSON for VC ", name)
			}
			gotJSON, err := json.Marshal(gotVC)
			if err != nil {
				t.Fatal("Unable to marshal got JSON for VC ", name)
			}
			diffs = append(
				diffs, fmt.Sprintf(
					"Storage: pool %s differs:\n\t\t"+
						"Expected: %s\n\t\tGot: %s", name, string(expectedJSON), string(gotJSON),
				),
			)
		}
	}
	for name := range got.Storage {
		if _, ok := expected.Storage[name]; !ok {
			diffs = append(diffs, fmt.Sprintf("Storage: got unexpected VC %s", name))
		}
	}

	// Diff volumes
	expectedVolMap := make(map[string]bool, len(expected.Volumes))
	gotVolMap := make(map[string]bool, len(got.Volumes))
	for _, v := range expected.Volumes {
		expectedVolMap[v] = true
	}
	for _, v := range got.Volumes {
		gotVolMap[v] = true
	}
	for name := range expectedVolMap {
		if _, ok := gotVolMap[name]; !ok {
			diffs = append(diffs, fmt.Sprintf("Volumes: did not get expected volume %s", name))
		}
	}
	for name := range gotVolMap {
		if _, ok := expectedVolMap[name]; !ok {
			diffs = append(diffs, fmt.Sprintf("Volumes: got unexpected volume %s", name))
		}
	}
	if len(diffs) > 0 {
		t.Errorf("External backends differ:\n\t%s", strings.Join(diffs, "\n\t"))
	}
}

func runDeleteTest(
	t *testing.T, d *deleteTest, orchestrator *TridentOrchestrator,
) {
	var (
		backendUUID string
		backend     storage.Backend
		found       bool
	)
	if d.expectedSuccess {
		orchestrator.mutex.Lock()

		backendUUID = orchestrator.volumes[d.name].BackendUUID
		backend, found = orchestrator.backends[backendUUID]
		if !found {
			t.Errorf("Backend %v isn't managed by the orchestrator!", backendUUID)
		}
		if _, found = backend.Volumes().Load(d.name); !found {
			t.Errorf("Volume %s doesn't exist on backend %s!", d.name, backendUUID)
		}
		orchestrator.mutex.Unlock()
	}
	err := orchestrator.DeleteVolume(ctx(), d.name)
	if err == nil && !d.expectedSuccess {
		t.Errorf("%s: volume delete succeeded when it should not have.", d.name)
	} else if err != nil && d.expectedSuccess {
		t.Errorf("%s: delete failed: %v", d.name, err)
	} else if d.expectedSuccess {
		volume, err := orchestrator.GetVolume(ctx(), d.name)
		if volume != nil || err == nil {
			t.Errorf("%s: got volume where none expected.", d.name)
		}
		orchestrator.mutex.Lock()
		if _, found = backend.Volumes().Load(d.name); found {
			t.Errorf("Volume %s shouldn't exist on backend %s!", d.name, backendUUID)
		}
		externalVol, err := orchestrator.storeClient.GetVolume(ctx(), d.name)
		if err != nil {
			if !persistentstore.MatchKeyNotFoundErr(err) {
				t.Errorf(
					"%s: unable to communicate with backing store: "+
						"%v", d.name, err,
				)
			}
			// We're successful if we get to here; we expect an
			// ErrorCodeKeyNotFound.
		} else if externalVol != nil {
			t.Errorf("%s: volume not properly deleted from backing store", d.name)
		}
		orchestrator.mutex.Unlock()
	}
}

func makeSyncMap(volumes map[string]*storage.Volume) *sync.Map {
	var m sync.Map
	for k, v := range volumes {
		m.Store(k, v)
	}
	return &m
}

type storageClassTest struct {
	config   *storageclass.Config
	expected []*tu.PoolMatch
}

func getOrchestrator(t *testing.T, monitorTransactions bool) *TridentOrchestrator {
	// This will have been created as not nil in init
	// We can't create a new one here because tests that exercise
	// bootstrapping need to have their data persist.
	storeClient := inMemoryClient

	o := newTestTridentOrchestrator(t, storeClient)

	if err := o.Bootstrap(monitorTransactions); err != nil {
		t.Fatal("Failure occurred during bootstrapping: ", err)
	}

	// Set this to true. Tests to fail can set this to false to cause not ready errors.
	o.volumePublicationsSynced = true
	return o
}

func validateStorageClass(
	t *testing.T,
	o *TridentOrchestrator,
	name string,
	expected []*tu.PoolMatch,
) {
	o.mutex.Lock()
	defer o.mutex.Unlock()
	sc, ok := o.storageClasses[name]
	if !ok {
		t.Errorf("%s: Storage class not found in backend.", name)
	}
	remaining := make([]*tu.PoolMatch, len(expected))
	copy(remaining, expected)
	for _, protocol := range []config.Protocol{config.File, config.Block} {
		for _, pool := range sc.GetStoragePoolsForProtocol(ctx(), protocol, config.ReadWriteOnce) {
			nameFound := false
			for _, scName := range pool.StorageClasses() {
				if scName == name {
					nameFound = true
					break
				}
			}
			if !nameFound {
				t.Errorf("%s: Storage class name not found in storage pool %s", name, pool.Name())
			}
			matchIndex := -1
			for i, r := range remaining {
				if r.Matches(pool) {
					matchIndex = i
					break
				}
			}
			if matchIndex >= 0 {
				// If we match, remove the match from the potential matches.
				remaining[matchIndex] = remaining[len(remaining)-1]
				remaining[len(remaining)-1] = nil
				remaining = remaining[:len(remaining)-1]
			} else {
				t.Errorf("%s: Found unexpected match for storage class: %s:%s", name, pool.Backend().Name(),
					pool.Name())
			}
		}
	}
	if len(remaining) > 0 {
		remainingNames := make([]string, len(remaining))
		for i, r := range remaining {
			remainingNames[i] = r.String()
		}
		t.Errorf("%s: Storage class failed to match storage pools %s", name, strings.Join(remainingNames, ", "))
	}
	persistentSC, err := o.storeClient.GetStorageClass(ctx(), name)
	if err != nil {
		t.Fatalf("Unable to get storage class %s from backend: %v", name, err)
	}
	if !reflect.DeepEqual(
		persistentSC,
		sc.ConstructPersistent(),
	) {
		gotSCJSON, err := json.Marshal(persistentSC)
		if err != nil {
			t.Fatalf("Unable to marshal persisted storage class %s: %v", name, err)
		}
		expectedSCJSON, err := json.Marshal(sc.ConstructPersistent())
		if err != nil {
			t.Fatalf("Unable to marshal expected persistent storage class %s: %v", name, err)
		}
		t.Errorf("%s: Storage class persisted incorrectly.\n\tExpected %s\n\tGot %s", name, expectedSCJSON, gotSCJSON)
	}
}

// This test is fairly heavyweight, but, due to the need to accumulate state
// to run the later tests, it's easier to do this all in one go at the moment.
// Consider breaking this up if it gets unwieldy, though.
func TestAddStorageClassVolumes(t *testing.T) {
	mockPools := tu.GetFakePools()
	orchestrator := getOrchestrator(t, false)

	errored := false
	for _, c := range []struct {
		name      string
		protocol  config.Protocol
		poolNames []string
	}{
		{
			name:      "fast-a",
			protocol:  config.File,
			poolNames: []string{tu.FastSmall, tu.FastThinOnly},
		},
		{
			name:      "fast-b",
			protocol:  config.File,
			poolNames: []string{tu.FastThinOnly, tu.FastUniqueAttr},
		},
		{
			name:      "slow-file",
			protocol:  config.File,
			poolNames: []string{tu.SlowNoSnapshots, tu.SlowSnapshots},
		},
		{
			name:      "slow-block",
			protocol:  config.Block,
			poolNames: []string{tu.SlowNoSnapshots, tu.SlowSnapshots, tu.MediumOverlap},
		},
	} {
		pools := make(map[string]*fake.StoragePool, len(c.poolNames))
		for _, poolName := range c.poolNames {
			pools[poolName] = mockPools[poolName]
		}
		volumes := make([]fake.Volume, 0)
		fakeConfig, err := fakedriver.NewFakeStorageDriverConfigJSON(c.name, c.protocol, pools, volumes)
		if err != nil {
			t.Fatalf("Unable to generate config JSON for %s: %v", c.name, err)
		}
		_, err = orchestrator.AddBackend(ctx(), fakeConfig, "")
		if err != nil {
			t.Errorf("Unable to add backend %s: %v", c.name, err)
			errored = true
		}
		orchestrator.mutex.Lock()
		backend, err := orchestrator.getBackendByBackendName(c.name)
		if err != nil {
			t.Fatalf("Backend %s not stored in orchestrator, err %s", c.name, err)
		}
		persistentBackend, err := orchestrator.storeClient.GetBackend(ctx(), c.name)
		if err != nil {
			t.Fatalf("Unable to get backend %s from persistent store: %v", c.name, err)
		} else if !reflect.DeepEqual(backend.ConstructPersistent(ctx()), persistentBackend) {
			t.Error("Wrong data stored for backend ", c.name)
		}
		orchestrator.mutex.Unlock()
	}
	if errored {
		t.Fatal("Failed to add all backends; aborting remaining tests.")
	}

	// Add storage classes
	scTests := []storageClassTest{
		{
			config: &storageclass.Config{
				Name: "slow",
				Attributes: map[string]sa.Request{
					sa.IOPS:             sa.NewIntRequest(40),
					sa.Snapshots:        sa.NewBoolRequest(true),
					sa.ProvisioningType: sa.NewStringRequest("thin"),
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "slow-file", Pool: tu.SlowSnapshots},
				{Backend: "slow-block", Pool: tu.SlowSnapshots},
			},
		},
		{
			config: &storageclass.Config{
				Name: "fast",
				Attributes: map[string]sa.Request{
					sa.IOPS:             sa.NewIntRequest(2000),
					sa.Snapshots:        sa.NewBoolRequest(true),
					sa.ProvisioningType: sa.NewStringRequest("thin"),
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastUniqueAttr},
			},
		},
		{
			config: &storageclass.Config{
				Name: "fast-unique",
				Attributes: map[string]sa.Request{
					sa.IOPS:             sa.NewIntRequest(2000),
					sa.Snapshots:        sa.NewBoolRequest(true),
					sa.ProvisioningType: sa.NewStringRequest("thin"),
					sa.UniqueOptions:    sa.NewStringRequest("baz"),
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-b", Pool: tu.FastUniqueAttr},
			},
		},
		{
			config: &storageclass.Config{
				Name: "pools",
				Pools: map[string][]string{
					"fast-a":     {tu.FastSmall},
					"slow-block": {tu.SlowNoSnapshots, tu.MediumOverlap},
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "slow-block", Pool: tu.SlowNoSnapshots},
				{Backend: "slow-block", Pool: tu.MediumOverlap},
			},
		},
		{
			config: &storageclass.Config{
				Name: "additionalPools",
				AdditionalPools: map[string][]string{
					"fast-a":     {tu.FastThinOnly},
					"slow-block": {tu.SlowNoSnapshots, tu.MediumOverlap},
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "slow-block", Pool: tu.SlowNoSnapshots},
				{Backend: "slow-block", Pool: tu.MediumOverlap},
			},
		},
		{
			config: &storageclass.Config{
				Name: "poolsWithAttributes",
				Attributes: map[string]sa.Request{
					sa.IOPS:      sa.NewIntRequest(2000),
					sa.Snapshots: sa.NewBoolRequest(true),
				},
				Pools: map[string][]string{
					"fast-a":     {tu.FastThinOnly},
					"slow-block": {tu.SlowNoSnapshots, tu.MediumOverlap},
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastThinOnly},
			},
		},
		{
			config: &storageclass.Config{
				Name: "additionalPoolsWithAttributes",
				Attributes: map[string]sa.Request{
					sa.IOPS:      sa.NewIntRequest(2000),
					sa.Snapshots: sa.NewBoolRequest(true),
				},
				AdditionalPools: map[string][]string{
					"fast-a":     {tu.FastThinOnly},
					"slow-block": {tu.SlowNoSnapshots},
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastUniqueAttr},
				{Backend: "slow-block", Pool: tu.SlowNoSnapshots},
			},
		},
		{
			config: &storageclass.Config{
				Name: "additionalPoolsWithAttributesAndPools",
				Attributes: map[string]sa.Request{
					sa.IOPS:      sa.NewIntRequest(2000),
					sa.Snapshots: sa.NewBoolRequest(true),
				},
				Pools: map[string][]string{
					"fast-a":     {tu.FastThinOnly},
					"slow-block": {tu.SlowNoSnapshots, tu.MediumOverlap},
				},
				AdditionalPools: map[string][]string{
					"fast-b":     {tu.FastThinOnly},
					"slow-block": {tu.SlowNoSnapshots},
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastThinOnly},
				{Backend: "slow-block", Pool: tu.SlowNoSnapshots},
			},
		},
		{
			config: &storageclass.Config{
				Name: "additionalPoolsNoMatch",
				AdditionalPools: map[string][]string{
					"unknown": {tu.FastThinOnly},
				},
			},
			expected: []*tu.PoolMatch{},
		},
		{
			config: &storageclass.Config{
				Name: "mixed",
				AdditionalPools: map[string][]string{
					"slow-file": {tu.SlowNoSnapshots},
					"fast-b":    {tu.FastThinOnly, tu.FastUniqueAttr},
				},
				Attributes: map[string]sa.Request{
					sa.IOPS:             sa.NewIntRequest(2000),
					sa.Snapshots:        sa.NewBoolRequest(true),
					sa.ProvisioningType: sa.NewStringRequest("thin"),
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastUniqueAttr},
				{Backend: "slow-file", Pool: tu.SlowNoSnapshots},
			},
		},
		{
			config: &storageclass.Config{
				Name: "emptyStorageClass",
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastUniqueAttr},
				{Backend: "slow-file", Pool: tu.SlowNoSnapshots},
				{Backend: "slow-file", Pool: tu.SlowSnapshots},
				{Backend: "slow-block", Pool: tu.SlowNoSnapshots},
				{Backend: "slow-block", Pool: tu.SlowSnapshots},
				{Backend: "slow-block", Pool: tu.MediumOverlap},
			},
		},
	}
	for _, s := range scTests {
		_, err := orchestrator.AddStorageClass(ctx(), s.config)
		if err != nil {
			t.Errorf("Unable to add storage class %s: %v", s.config.Name, err)
			continue
		}
		validateStorageClass(t, orchestrator, s.config.Name, s.expected)
	}
	preSCDeleteTests := make([]*deleteTest, 0)
	postSCDeleteTests := make([]*deleteTest, 0)
	for _, s := range []struct {
		name            string
		config          *storage.VolumeConfig
		expectedSuccess bool
		expectedMatches []*tu.PoolMatch
		expectedCount   int
		deleteAfterSC   bool
	}{
		{
			name:            "basic",
			config:          tu.GenerateVolumeConfig("basic", 1, "fast", config.File),
			expectedSuccess: true,
			expectedMatches: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastUniqueAttr},
			},
			expectedCount: 1,
			deleteAfterSC: false,
		},
		{
			name:            "large",
			config:          tu.GenerateVolumeConfig("large", 100, "fast", config.File),
			expectedSuccess: false,
			expectedMatches: []*tu.PoolMatch{},
			expectedCount:   0,
			deleteAfterSC:   false,
		},
		{
			name:            "block",
			config:          tu.GenerateVolumeConfig("block", 1, "pools", config.Block),
			expectedSuccess: true,
			expectedMatches: []*tu.PoolMatch{
				{Backend: "slow-block", Pool: tu.SlowNoSnapshots},
				{Backend: "slow-block", Pool: tu.MediumOverlap},
			},
			expectedCount: 1,
			deleteAfterSC: false,
		},
		{
			name:            "block2",
			config:          tu.GenerateVolumeConfig("block2", 1, "additionalPools", config.Block),
			expectedSuccess: true,
			expectedMatches: []*tu.PoolMatch{
				{Backend: "slow-block", Pool: tu.SlowNoSnapshots},
				{Backend: "slow-block", Pool: tu.MediumOverlap},
			},
			expectedCount: 1,
			deleteAfterSC: false,
		},
		{
			name:            "invalid-storage-class",
			config:          tu.GenerateVolumeConfig("invalid", 1, "nonexistent", config.File),
			expectedSuccess: false,
			expectedMatches: []*tu.PoolMatch{},
			expectedCount:   0,
			deleteAfterSC:   false,
		},
		{
			name:            "repeated",
			config:          tu.GenerateVolumeConfig("basic", 20, "fast", config.File),
			expectedSuccess: false,
			expectedMatches: []*tu.PoolMatch{},
			expectedCount:   1,
			deleteAfterSC:   false,
		},
		{
			name:            "postSCDelete",
			config:          tu.GenerateVolumeConfig("postSCDelete", 20, "fast", config.File),
			expectedSuccess: true,
			expectedMatches: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastUniqueAttr},
			},
			expectedCount: 1,
			deleteAfterSC: false,
		},
	} {
		vol, err := orchestrator.AddVolume(ctx(), s.config)
		if err != nil && s.expectedSuccess {
			t.Errorf("%s: got unexpected error %v", s.name, err)
			continue
		} else if err == nil && !s.expectedSuccess {
			t.Errorf("%s: volume create succeeded unexpectedly.", s.name)
			continue
		}
		orchestrator.mutex.Lock()
		volume, found := orchestrator.volumes[s.config.Name]
		if s.expectedCount == 1 && !found {
			t.Errorf("%s: did not get volume where expected.", s.name)
		} else if s.expectedCount == 0 && found {
			t.Errorf("%s: got a volume where none expected.", s.name)
		}
		if !s.expectedSuccess {
			deleteTest := &deleteTest{
				name:            s.config.Name,
				expectedSuccess: false,
			}
			if s.deleteAfterSC {
				postSCDeleteTests = append(postSCDeleteTests, deleteTest)
			} else {
				preSCDeleteTests = append(preSCDeleteTests, deleteTest)
			}
			orchestrator.mutex.Unlock()
			continue
		}
		matched := false
		for _, potentialMatch := range s.expectedMatches {
			volumeBackend, err := orchestrator.getBackendByBackendUUID(volume.BackendUUID)
			if volumeBackend == nil || err != nil {
				continue
			}
			if potentialMatch.Backend == volumeBackend.Name() &&
				potentialMatch.Pool == volume.Pool {
				matched = true
				deleteTest := &deleteTest{
					name:            s.config.Name,
					expectedSuccess: true,
				}
				if s.deleteAfterSC {
					postSCDeleteTests = append(postSCDeleteTests, deleteTest)
				} else {
					preSCDeleteTests = append(preSCDeleteTests, deleteTest)
				}
				break
			}
		}
		if !matched {
			t.Errorf(
				"%s: Volume placed on unexpected backend and storage pool: %s, %s",
				s.name,
				volume.BackendUUID,
				volume.Pool,
			)
		}

		externalVolume, err := orchestrator.storeClient.GetVolume(ctx(), s.config.Name)
		if err != nil {
			t.Errorf("%s: unable to communicate with backing store: %v", s.name, err)
		}
		if !reflect.DeepEqual(externalVolume, vol) {
			t.Errorf("%s: external volume %s stored in backend does not match created volume.", s.name,
				externalVolume.Config.Name)
			externalVolJSON, err := json.Marshal(externalVolume)
			if err != nil {
				t.Fatal("Unable to remarshal JSON: ", err)
			}
			origVolJSON, err := json.Marshal(vol)
			if err != nil {
				t.Fatal("Unable to remarshal JSON: ", err)
			}
			t.Logf("\tExpected: %s\n\tGot: %s\n", string(externalVolJSON), string(origVolJSON))
		}
		orchestrator.mutex.Unlock()
	}
	for _, d := range preSCDeleteTests {
		runDeleteTest(t, d, orchestrator)
	}

	// Delete storage classes.  Note: there are currently no error cases.
	for _, s := range scTests {
		err := orchestrator.DeleteStorageClass(ctx(), s.config.Name)
		if err != nil {
			t.Errorf("%s delete: Unable to remove storage class: %v", s.config.Name, err)
		}
		orchestrator.mutex.Lock()
		if _, ok := orchestrator.storageClasses[s.config.Name]; ok {
			t.Errorf("%s delete: Storage class still found in map.", s.config.Name)
		}
		// Ensure that the storage class was cleared from its backends.
		for _, poolMatch := range s.expected {
			b, err := orchestrator.getBackendByBackendName(poolMatch.Backend)
			if b == nil || err != nil {
				t.Errorf("%s delete: backend %s not found in orchestrator.", s.config.Name, poolMatch.Backend)
				continue
			}
			p, ok := b.StoragePools().Load(poolMatch.Pool)
			if !ok {
				t.Errorf("%s delete: storage pool %s not found for backend %s", s.config.Name, poolMatch.Pool,
					poolMatch.Backend)
				continue
			}
			for _, sc := range p.(storage.Pool).StorageClasses() {
				if sc == s.config.Name {
					t.Errorf("%s delete: storage class name not removed from backend %s, storage pool %s",
						s.config.Name, poolMatch.Backend, poolMatch.Pool)
				}
			}
		}
		externalSC, err := orchestrator.storeClient.GetStorageClass(ctx(), s.config.Name)
		if err != nil {
			if !persistentstore.MatchKeyNotFoundErr(err) {
				t.Errorf("%s: unable to communicate with backing store: %v", s.config.Name, err)
			}
			// We're successful if we get to here; we expect an
			// ErrorCodeKeyNotFound.
		} else if externalSC != nil {
			t.Errorf("%s: storageClass not properly deleted from backing store", s.config.Name)
		}
		orchestrator.mutex.Unlock()
	}
	for _, d := range postSCDeleteTests {
		runDeleteTest(t, d, orchestrator)
	}
	cleanup(t, orchestrator)
}

func TestUpdateVolume_SnapshotDir_Success(t *testing.T) {
	ctx := context.Background()
	backendUUID := "45e44b30-8f53-498d-8555-2cf006760ba6"

	volName := "test"
	internalId := "/svm/fakesvm/flexvol/fakevol/qtree/" + volName
	vol := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:        volName,
			InternalID:  internalId,
			SnapshotDir: "false",
		},
		BackendUUID: backendUUID,
	}

	updateInfo := &models.VolumeUpdateInfo{
		SnapshotDirectory: "true",
		PoolLevel:         true,
	}

	updatedVol := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:        volName,
			InternalID:  internalId,
			SnapshotDir: "true",
		},
		BackendUUID: backendUUID,
	}

	orchestrator := getOrchestrator(t, false)
	orchestrator.volumes[volName] = vol

	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	orchestrator.backends[backendUUID] = mockBackend
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().GetProtocol(gomock.Any()).Return(config.File).AnyTimes()
	mockBackend.EXPECT().GetDriverName().Return("ontap-nas-economy").AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().Name().Return("mockBackend").AnyTimes()
	mockBackend.EXPECT().UpdateVolume(gomock.Any(), vol.Config, updateInfo).Return(map[string]*storage.Volume{volName: updatedVol}, nil)

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	orchestrator.storeClient = mockStoreClient
	mockStoreClient.EXPECT().UpdateVolume(gomock.Any(), updatedVol).Return(nil)

	// Update volume
	result := orchestrator.UpdateVolume(ctx, volName, updateInfo)

	assert.NoError(t, result)
	assert.NotNil(t, orchestrator.volumes[volName])
	assert.Equal(t, updatedVol.Config.SnapshotDir, orchestrator.volumes[volName].Config.SnapshotDir)
}

func TestUpdateVolume_SnapshotDir_Failure(t *testing.T) {
	ctx := context.Background()
	backendUUID := "45e44b30-8f53-498d-8555-2cf006760ba6"
	fakeErr := errors.New("fake error")
	volName := "test"
	internalId := "/svm/fakesvm/flexvol/fakevol/qtree/" + volName
	vol := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:        volName,
			InternalID:  internalId,
			SnapshotDir: "false",
		},
		BackendUUID: backendUUID,
	}

	updateInfo := &models.VolumeUpdateInfo{
		SnapshotDirectory: "true",
		PoolLevel:         true,
	}

	updatedVol := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:        volName,
			InternalID:  internalId,
			SnapshotDir: "true",
		},
		BackendUUID: backendUUID,
	}

	orchestrator := getOrchestrator(t, false)
	orchestrator.volumes[vol.Config.Name] = vol

	// CASE 1: No volume update information provided
	result := orchestrator.UpdateVolume(ctx, volName, nil)

	assert.Error(t, result)
	assert.Equal(t, true, errors.IsInvalidInputError(result))

	// CASE 2: Volume not found
	result = orchestrator.UpdateVolume(ctx, "not-found-vol", updateInfo)

	assert.Error(t, result)
	assert.Equal(t, true, errors.IsNotFoundError(result))

	// CASE 3: Backend not found
	result = orchestrator.UpdateVolume(ctx, volName, updateInfo)

	assert.Error(t, result)
	assert.Equal(t, true, errors.IsNotFoundError(result))

	// CASE 4: Backend failed to update volume
	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	orchestrator.backends[backendUUID] = mockBackend
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().GetProtocol(gomock.Any()).Return(config.File).AnyTimes()
	mockBackend.EXPECT().GetDriverName().Return("ontap-nas-economy").AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().Name().Return("mockBackend").AnyTimes()
	mockBackend.EXPECT().UpdateVolume(gomock.Any(), vol.Config, updateInfo).Return(nil, fakeErr)

	result = orchestrator.UpdateVolume(ctx, volName, updateInfo)

	assert.Error(t, result)
	assert.Equal(t, fakeErr.Error(), result.Error())

	// CASE 5: Persistence failed to update volume
	mockBackend.EXPECT().UpdateVolume(gomock.Any(), vol.Config, updateInfo).Return(map[string]*storage.Volume{volName: updatedVol}, nil)
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	orchestrator.storeClient = mockStoreClient
	mockStoreClient.EXPECT().UpdateVolume(gomock.Any(), updatedVol).Return(fakeErr)

	result = orchestrator.UpdateVolume(ctx, volName, updateInfo)

	assert.Error(t, result)
	assert.Equal(t, fakeErr.Error(), result.Error())
}

func TestUpdateVolumeLUKSPassphraseNames(t *testing.T) {
	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: luksPassphraseNames field updated
	orchestrator := getOrchestrator(t, false)
	vol := &storage.Volume{
		Config:      &storage.VolumeConfig{Name: "test-vol", LUKSPassphraseNames: []string{}},
		BackendUUID: "12345",
	}
	orchestrator.volumes[vol.Config.Name] = vol
	err := orchestrator.storeClient.AddVolume(context.TODO(), vol)
	assert.NoError(t, err)
	assert.Empty(t, orchestrator.volumes[vol.Config.Name].Config.LUKSPassphraseNames)

	err = orchestrator.UpdateVolumeLUKSPassphraseNames(context.TODO(), "test-vol", &[]string{"A"})
	desiredPassphraseNames := []string{"A"}
	assert.NoError(t, err)
	assert.Equal(t, desiredPassphraseNames, orchestrator.volumes[vol.Config.Name].Config.LUKSPassphraseNames)

	storedVol, err := orchestrator.storeClient.GetVolume(context.TODO(), "test-vol")
	assert.NoError(t, err)
	assert.Equal(t, desiredPassphraseNames, storedVol.Config.LUKSPassphraseNames)

	err = orchestrator.storeClient.DeleteVolume(context.TODO(), vol)
	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: luksPassphraseNames field nil
	orchestrator = getOrchestrator(t, false)
	vol = &storage.Volume{
		Config:      &storage.VolumeConfig{Name: "test-vol", LUKSPassphraseNames: []string{}},
		BackendUUID: "12345",
	}
	orchestrator.volumes[vol.Config.Name] = vol
	err = orchestrator.storeClient.AddVolume(context.TODO(), vol)
	assert.NoError(t, err)
	assert.Empty(t, orchestrator.volumes[vol.Config.Name].Config.LUKSPassphraseNames)

	err = orchestrator.UpdateVolumeLUKSPassphraseNames(context.TODO(), "test-vol", nil)
	desiredPassphraseNames = []string{}
	assert.NoError(t, err)
	assert.Equal(t, desiredPassphraseNames, orchestrator.volumes[vol.Config.Name].Config.LUKSPassphraseNames)

	storedVol, err = orchestrator.storeClient.GetVolume(context.TODO(), "test-vol")
	assert.NoError(t, err)
	assert.Equal(t, desiredPassphraseNames, storedVol.Config.LUKSPassphraseNames)

	err = orchestrator.storeClient.DeleteVolume(context.TODO(), vol)
	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: failed to update persistence, volume not found
	orchestrator = getOrchestrator(t, false)
	vol = &storage.Volume{
		Config:      &storage.VolumeConfig{Name: "test-vol", LUKSPassphraseNames: []string{}},
		BackendUUID: "12345",
	}
	orchestrator.volumes[vol.Config.Name] = vol

	err = orchestrator.UpdateVolumeLUKSPassphraseNames(context.TODO(), "test-vol", &[]string{"A"})
	desiredPassphraseNames = []string{}
	assert.Error(t, err)
	assert.Equal(t, desiredPassphraseNames, orchestrator.volumes[vol.Config.Name].Config.LUKSPassphraseNames)

	_, err = orchestrator.storeClient.GetVolume(context.TODO(), "test-vol")
	// Not found
	assert.Error(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: bootstrap error
	orchestrator = getOrchestrator(t, false)
	bootstrapError := fmt.Errorf("my bootstrap error")
	orchestrator.bootstrapError = bootstrapError

	err = orchestrator.UpdateVolumeLUKSPassphraseNames(context.TODO(), "test-vol", &[]string{"A"})
	assert.Error(t, err)
	assert.ErrorIs(t, err, bootstrapError)
}

func TestRefreshVolumeNodeConfig(t *testing.T) {
	newOrchestrator := func(mockStoreClient persistentstore.Client) *TridentOrchestrator {
		return &TridentOrchestrator{
			mutex:       &sync.Mutex{},
			volumes:     map[string]*storage.Volume{},
			storeClient: mockStoreClient,
		}
	}

	t.Run("BootstrapError", func(t *testing.T) {
		o := newOrchestrator(nil)
		o.bootstrapError = fmt.Errorf("my bootstrap error")

		err := o.RefreshVolumeNodeConfig(context.TODO(), "vol1", []string{"a"})

		assert.ErrorIs(t, err, o.bootstrapError)
	})

	t.Run("VolumeNotFound", func(t *testing.T) {
		o := newOrchestrator(nil)

		err := o.RefreshVolumeNodeConfig(context.TODO(), "nonexistent", []string{"a"})

		assert.Error(t, err)
		assert.True(t, errors.IsNotFoundError(err))
	})

	t.Run("CanceledContext", func(t *testing.T) {
		o := newOrchestrator(nil)
		o.volumes["vol1"] = &storage.Volume{Config: &storage.VolumeConfig{Name: "vol1"}}
		canceledCtx, cancel := context.WithCancel(context.TODO())
		cancel()

		err := o.RefreshVolumeNodeConfig(canceledCtx, "vol1", []string{"a"})

		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("Changed", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
		// Cache-only by design: this method must never touch the persistent store.
		mockStoreClient.EXPECT().UpdateVolume(gomock.Any(), gomock.Any()).Times(0)
		mockStoreClient.EXPECT().UpdateVolumeNodeConfig(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		o := newOrchestrator(mockStoreClient)
		original := &storage.Volume{
			Config: &storage.VolumeConfig{
				Name:                "vol1",
				LUKSPassphraseNames: []string{"a"},
			},
			BackendUUID: "backend-uuid1",
		}
		o.volumes["vol1"] = original

		err := o.RefreshVolumeNodeConfig(context.TODO(), "vol1", []string{"a", "b"})

		assert.NoError(t, err)
		updated := o.volumes["vol1"]
		assert.Equal(t, []string{"a", "b"}, updated.Config.LUKSPassphraseNames)
		assert.NotSame(t, original, updated, "a real change must not mutate the previous cache entry in place")
	})

	t.Run("AlreadyEqualIsNoOp", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
		mockStoreClient.EXPECT().UpdateVolume(gomock.Any(), gomock.Any()).Times(0)

		o := newOrchestrator(mockStoreClient)
		original := &storage.Volume{
			Config: &storage.VolumeConfig{
				Name:                "vol1",
				LUKSPassphraseNames: []string{"a"},
			},
			BackendUUID: "backend-uuid1",
		}
		o.volumes["vol1"] = original

		err := o.RefreshVolumeNodeConfig(context.TODO(), "vol1", []string{"a"})

		assert.NoError(t, err)
		assert.Same(t, original, o.volumes["vol1"], "a no-op must leave the existing pointer alone for concurrent readers")
	})

	t.Run("ReorderedNamesIsNoOp", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
		mockStoreClient.EXPECT().UpdateVolume(gomock.Any(), gomock.Any()).Times(0)

		o := newOrchestrator(mockStoreClient)
		original := &storage.Volume{
			Config: &storage.VolumeConfig{
				Name:                "vol1",
				LUKSPassphraseNames: []string{"a", "b"},
			},
			BackendUUID: "backend-uuid1",
		}
		o.volumes["vol1"] = original

		err := o.RefreshVolumeNodeConfig(context.TODO(), "vol1", []string{"b", "a"})

		assert.NoError(t, err)
		assert.Same(t, original, o.volumes["vol1"], "the names are an unordered set, so a reorder is already current")
		assert.Equal(t, []string{"a", "b"}, o.volumes["vol1"].Config.LUKSPassphraseNames)
	})
}

func TestUpdateVolumeAutogrowStatus(t *testing.T) {
	now := time.Now()
	statusSuccess := &models.VolumeAutogrowStatus{
		LastAutogrowPolicyUsed:   "policy1",
		LastAutogrowAttemptedAt:  &now,
		LastProposedSize:         "100Gi",
		TotalAutogrowAttempted:   1,
		TotalSuccessfulAutogrow:  1,
		LastSuccessfulAutogrowAt: &now,
		LastSuccessfulSize:       "100Gi",
		LastError:                "",
	}

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: main volume, cache and store updated
	orchestrator := getOrchestrator(t, false)
	vol := &storage.Volume{
		Config:      &storage.VolumeConfig{Name: "test-vol"},
		BackendUUID: "12345",
	}
	orchestrator.volumes[vol.Config.Name] = vol
	err := orchestrator.storeClient.AddVolume(context.TODO(), vol)
	assert.NoError(t, err)
	assert.Nil(t, orchestrator.volumes[vol.Config.Name].AutogrowStatus)

	err = orchestrator.UpdateVolumeAutogrowStatus(context.TODO(), "test-vol", statusSuccess)
	assert.NoError(t, err)
	assert.Equal(t, statusSuccess, orchestrator.volumes[vol.Config.Name].AutogrowStatus)

	storedVol, err := orchestrator.storeClient.GetVolume(context.TODO(), "test-vol")
	assert.NoError(t, err)
	assert.NotNil(t, storedVol.AutogrowStatus)
	assert.Equal(t, "policy1", storedVol.AutogrowStatus.LastAutogrowPolicyUsed)
	assert.Equal(t, 1, storedVol.AutogrowStatus.TotalAutogrowAttempted)

	err = orchestrator.storeClient.DeleteVolume(context.TODO(), vol)
	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: subordinate volume, cache and store updated
	orchestrator = getOrchestrator(t, false)
	subVol := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:              "sub-vol",
			ShareSourceVolume: "src-vol",
		},
		BackendUUID: "12345",
	}
	orchestrator.subordinateVolumes[subVol.Config.Name] = subVol
	err = orchestrator.storeClient.AddVolume(context.TODO(), subVol)
	assert.NoError(t, err)
	assert.Nil(t, orchestrator.subordinateVolumes[subVol.Config.Name].AutogrowStatus)

	err = orchestrator.UpdateVolumeAutogrowStatus(context.TODO(), "sub-vol", statusSuccess)
	assert.NoError(t, err)
	assert.Equal(t, statusSuccess, orchestrator.subordinateVolumes[subVol.Config.Name].AutogrowStatus)

	storedVol, err = orchestrator.storeClient.GetVolume(context.TODO(), "sub-vol")
	assert.NoError(t, err)
	assert.NotNil(t, storedVol.AutogrowStatus)
	assert.Equal(t, "policy1", storedVol.AutogrowStatus.LastAutogrowPolicyUsed)

	err = orchestrator.storeClient.DeleteVolume(context.TODO(), subVol)
	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: nil status (clear AutogrowStatus)
	orchestrator = getOrchestrator(t, false)
	vol = &storage.Volume{
		Config:      &storage.VolumeConfig{Name: "test-vol"},
		BackendUUID: "12345",
	}
	orchestrator.volumes[vol.Config.Name] = vol
	err = orchestrator.storeClient.AddVolume(context.TODO(), vol)
	assert.NoError(t, err)

	err = orchestrator.UpdateVolumeAutogrowStatus(context.TODO(), "test-vol", nil)
	assert.NoError(t, err)
	assert.Nil(t, orchestrator.volumes[vol.Config.Name].AutogrowStatus)

	storedVol, err = orchestrator.storeClient.GetVolume(context.TODO(), "test-vol")
	assert.NoError(t, err)
	assert.Nil(t, storedVol.AutogrowStatus)

	err = orchestrator.storeClient.DeleteVolume(context.TODO(), vol)
	assert.NoError(t, err)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: volume not found (not in cache)
	orchestrator = getOrchestrator(t, false)
	err = orchestrator.UpdateVolumeAutogrowStatus(context.TODO(), "nonexistent", statusSuccess)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "was not found")

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: volume in cache but not in store (persistence update fails)
	orchestrator = getOrchestrator(t, false)
	vol = &storage.Volume{
		Config:      &storage.VolumeConfig{Name: "test-vol"},
		BackendUUID: "12345",
	}
	orchestrator.volumes[vol.Config.Name] = vol
	// Do not add to store so UpdateVolume (read-modify-write) will fail

	err = orchestrator.UpdateVolumeAutogrowStatus(context.TODO(), "test-vol", statusSuccess)
	assert.Error(t, err)
	// Cache is still updated (method updates cache before store)
	assert.Equal(t, statusSuccess, orchestrator.volumes[vol.Config.Name].AutogrowStatus)

	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Negative case: bootstrap error
	orchestrator = getOrchestrator(t, false)
	bootstrapErr := fmt.Errorf("bootstrap error")
	orchestrator.bootstrapError = bootstrapErr
	vol = &storage.Volume{
		Config:      &storage.VolumeConfig{Name: "test-vol"},
		BackendUUID: "12345",
	}
	orchestrator.volumes[vol.Config.Name] = vol

	err = orchestrator.UpdateVolumeAutogrowStatus(context.TODO(), "test-vol", statusSuccess)
	assert.Error(t, err)
	assert.ErrorIs(t, err, bootstrapErr)
}

func TestGetResizeDeltaForBackend(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	// Bootstrap error: returns (0, err)
	orchestrator := getOrchestrator(t, false)
	bootstrapErr := fmt.Errorf("bootstrap error")
	orchestrator.bootstrapError = bootstrapErr
	delta, err := orchestrator.GetResizeDeltaForBackend(ctx(), "any-uuid")
	assert.Equal(t, int64(0), delta)
	assert.Error(t, err)
	assert.ErrorIs(t, err, bootstrapErr)

	// Backend not found: returns (0, nil)
	orchestrator = getOrchestrator(t, false)
	delta, err = orchestrator.GetResizeDeltaForBackend(ctx(), "nonexistent-uuid")
	assert.Equal(t, int64(0), delta)
	assert.NoError(t, err)

	// Backend found: returns backend's GetResizeDeltaBytes()
	backendUUID := "backend-123"
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockBackend.EXPECT().GetResizeDeltaBytes().Return(int64(1024)).Times(1)
	orchestrator = getOrchestrator(t, false)
	orchestrator.backends[backendUUID] = mockBackend
	delta, err = orchestrator.GetResizeDeltaForBackend(ctx(), backendUUID)
	assert.Equal(t, int64(1024), delta)
	assert.NoError(t, err)
}

func TestCloneVolume_SnapshotDataSource_LUKS(t *testing.T) {
	// ////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Positive case: luksPassphraseNames field updated
	// // Setup
	mockPools := tu.GetFakePools()
	orchestrator := getOrchestrator(t, false)

	// Cloning a volume from a snapshot with LUKS is only supported with CSI.
	defer func(context config.DriverContext) {
		config.CurrentDriverContext = context
	}(config.CurrentDriverContext)
	config.CurrentDriverContext = config.ContextCSI

	// Make a backend
	poolNames := []string{tu.SlowSnapshots}
	pools := make(map[string]*fake.StoragePool, len(poolNames))
	for _, poolName := range poolNames {
		pools[poolName] = mockPools[poolName]
	}
	volumes := make([]fake.Volume, 0)
	cfg, err := fakedriver.NewFakeStorageDriverConfigJSON("slow-block", "block", pools, volumes)
	assert.NoError(t, err)
	_, err = orchestrator.AddBackend(ctx(), cfg, "")
	assert.NoError(t, err)
	defer orchestrator.DeleteBackend(ctx(), "slow-block")

	// Make a StorageClass
	storageClass := &storageclass.Config{Name: "specific"}
	_, err = orchestrator.AddStorageClass(ctx(), storageClass)
	defer orchestrator.DeleteStorageClass(ctx(), storageClass.Name)
	assert.NoError(t, err)

	// Create the original volume
	volConfig := tu.GenerateVolumeConfig("block", 1, "specific", config.Block)
	volConfig.LUKSEncryption = "true"
	volConfig.LUKSPassphraseNames = []string{"A", "B"}
	_, err = orchestrator.AddVolume(ctx(), volConfig)
	assert.NoError(t, err)
	defer orchestrator.DeleteVolume(ctx(), volConfig.Name)

	// Create a snapshot
	snapshotConfig := generateSnapshotConfig("test-snapshot", volConfig.Name, volConfig.InternalName)
	snapshot, err := orchestrator.CreateSnapshot(ctx(), snapshotConfig)
	assert.NoError(t, err)
	assert.Equal(t, snapshot.Config.LUKSPassphraseNames, []string{"A", "B"})
	defer orchestrator.DeleteSnapshot(ctx(), volConfig.Name, snapshotConfig.Name)

	// "rotate" the luksPassphraseNames of the volume
	err = orchestrator.UpdateVolumeLUKSPassphraseNames(ctx(), volConfig.Name, &[]string{"A"})
	assert.NoError(t, err)
	vol, err := orchestrator.GetVolume(ctx(), volConfig.Name)
	assert.NoError(t, err)
	volConfig = vol.Config
	assert.Equal(t, vol.Config.LUKSPassphraseNames, []string{"A"})

	// Now clone the snapshot and ensure everything looks fine
	cloneName := volConfig.Name + "_clone"
	cloneConfig := &storage.VolumeConfig{
		Name:                cloneName,
		StorageClass:        volConfig.StorageClass,
		CloneSourceVolume:   volConfig.Name,
		CloneSourceSnapshot: snapshotConfig.Name,
		VolumeMode:          volConfig.VolumeMode,
	}
	cloneResult, err := orchestrator.CloneVolume(ctx(), cloneConfig)
	assert.NoError(t, err)
	assert.Equal(t, []string{"A", "B"}, cloneResult.Config.LUKSPassphraseNames)
	defer orchestrator.DeleteVolume(ctx(), cloneResult.Config.Name)
}

func TestCloneVolume_VolumeDataSource_LUKS(t *testing.T) {
	// // Setup
	mockPools := tu.GetFakePools()
	orchestrator := getOrchestrator(t, false)

	// Create backend
	poolNames := []string{tu.SlowSnapshots}
	pools := make(map[string]*fake.StoragePool, len(poolNames))
	for _, poolName := range poolNames {
		pools[poolName] = mockPools[poolName]
	}
	volumes := make([]fake.Volume, 0)
	cfg, err := fakedriver.NewFakeStorageDriverConfigJSON("slow-block", "block", pools, volumes)
	assert.NoError(t, err)
	_, err = orchestrator.AddBackend(ctx(), cfg, "")
	assert.NoError(t, err)
	defer orchestrator.DeleteBackend(ctx(), "slow-block")

	// Create a StorageClass
	storageClass := &storageclass.Config{Name: "specific"}
	_, err = orchestrator.AddStorageClass(ctx(), storageClass)
	defer orchestrator.DeleteStorageClass(ctx(), storageClass.Name)
	assert.NoError(t, err)

	// Create the Volume
	volConfig := tu.GenerateVolumeConfig("block", 1, "specific", config.Block)
	volConfig.LUKSEncryption = "true"
	volConfig.LUKSPassphraseNames = []string{"A", "B"}
	// Create the source volume
	_, err = orchestrator.AddVolume(ctx(), volConfig)
	assert.NoError(t, err)
	defer orchestrator.DeleteVolume(ctx(), volConfig.Name)

	// Create a snapshot
	snapshotConfig := generateSnapshotConfig("test-snapshot", volConfig.Name, volConfig.InternalName)
	snapshot, err := orchestrator.CreateSnapshot(ctx(), snapshotConfig)
	assert.NoError(t, err)
	assert.Equal(t, []string{"A", "B"}, snapshot.Config.LUKSPassphraseNames)
	defer orchestrator.DeleteSnapshot(ctx(), volConfig.Name, snapshotConfig.Name)

	// Now clone the volume and ensure everything looks fine
	cloneName := volConfig.Name + "_clone"
	cloneConfig := &storage.VolumeConfig{
		Name:              cloneName,
		StorageClass:      volConfig.StorageClass,
		CloneSourceVolume: volConfig.Name,
		VolumeMode:        volConfig.VolumeMode,
	}
	cloneResult, err := orchestrator.CloneVolume(ctx(), cloneConfig)
	assert.NoError(t, err)
	assert.Equal(t, []string{"A", "B"}, cloneResult.Config.LUKSPassphraseNames)
	defer orchestrator.DeleteVolume(ctx(), cloneResult.Config.Name)
}

// TestCloneVolume_CrossStorageClassAndAccessMode checks the StorageClass and AccessMode overlay in
// cloneVolumeInitial. ConstructClone starts from the source volume, so a clone keeps the source
// StorageClass and AccessMode unless the request sets them. The overlay must not change which
// clones are admitted: protocol and volume mode stay on the source rules, an empty StorageClass
// still fails the cross-class check, and a volume-mode mismatch is still rejected.
func TestCloneVolume_CrossStorageClassAndAccessMode(t *testing.T) {
	mockPools := tu.GetFakePools()
	orchestrator := getOrchestrator(t, false)

	poolNames := []string{tu.SlowSnapshots}
	pools := make(map[string]*fake.StoragePool, len(poolNames))
	for _, poolName := range poolNames {
		pools[poolName] = mockPools[poolName]
	}
	cfg, err := fakedriver.NewFakeStorageDriverConfigJSON("slow-block", "block", pools, nil)
	require.NoError(t, err)
	_, err = orchestrator.AddBackend(ctx(), cfg, "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = orchestrator.DeleteBackend(ctx(), "slow-block") })

	// All three classes match the same backend, so cloning from sc-rwo to sc-rom is permitted.
	// sc-rwx stays registered for the volume-mode rejection, which still requests ReadWriteMany.
	for _, name := range []string{"sc-rwo", "sc-rom", "sc-rwx"} {
		scName := name
		_, err = orchestrator.AddStorageClass(ctx(), &storageclass.Config{Name: scName})
		require.NoError(t, err)
		t.Cleanup(func() { _ = orchestrator.DeleteStorageClass(ctx(), scName) })
	}

	volConfig := tu.GenerateVolumeConfig("block", 1, "sc-rwo", config.Block)
	volConfig.AccessMode = config.ReadWriteOnce
	_, err = orchestrator.AddVolume(ctx(), volConfig)
	require.NoError(t, err)
	t.Cleanup(func() { _ = orchestrator.DeleteVolume(ctx(), volConfig.Name) })

	assertCloneMetadata := func(t *testing.T, cloneResult *storage.VolumeExternal, storageClass string, accessMode config.AccessMode) {
		t.Helper()
		require.NotNil(t, cloneResult)
		require.NotNil(t, cloneResult.Config)
		assert.Equal(t, storageClass, cloneResult.Config.StorageClass)
		assert.Equal(t, accessMode, cloneResult.Config.AccessMode)
		// The request may carry a different protocol. The clone stays on the source protocol and volume mode.
		assert.Equal(t, config.Block, cloneResult.Config.Protocol)
		assert.Equal(t, config.Filesystem, cloneResult.Config.VolumeMode)
		assert.Equal(t, volConfig.Name, cloneResult.Config.CloneSourceVolume)

		stored, err := orchestrator.GetVolume(ctx(), cloneResult.Config.Name)
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Equal(t, storageClass, stored.Config.StorageClass)
		assert.Equal(t, accessMode, stored.Config.AccessMode)
		assert.Equal(t, config.Block, stored.Config.Protocol)
		assert.Equal(t, config.Filesystem, stored.Config.VolumeMode)
	}

	t.Run("requested class and access mode replace the source values", func(t *testing.T) {
		cloneConfig := &storage.VolumeConfig{
			Name:              volConfig.Name + "_clone",
			StorageClass:      "sc-rom",
			AccessMode:        config.ReadOnlyMany,
			Protocol:          config.File,
			CloneSourceVolume: volConfig.Name,
			VolumeMode:        volConfig.VolumeMode,
		}
		cloneResult, err := orchestrator.CloneVolume(ctx(), cloneConfig)
		require.NoError(t, err)
		t.Cleanup(func() { _ = orchestrator.DeleteVolume(ctx(), cloneResult.Config.Name) })
		assertCloneMetadata(t, cloneResult, "sc-rom", config.ReadOnlyMany)

		source, err := orchestrator.GetVolume(ctx(), volConfig.Name)
		require.NoError(t, err)
		assert.Equal(t, "sc-rwo", source.Config.StorageClass)
		assert.Equal(t, config.ReadWriteOnce, source.Config.AccessMode)
	})

	t.Run("same storage class still replaces access mode", func(t *testing.T) {
		cloneConfig := &storage.VolumeConfig{
			Name:              volConfig.Name + "_clone_same_class",
			StorageClass:      volConfig.StorageClass,
			AccessMode:        config.ReadOnlyMany,
			Protocol:          config.File,
			CloneSourceVolume: volConfig.Name,
			VolumeMode:        volConfig.VolumeMode,
		}
		cloneResult, err := orchestrator.CloneVolume(ctx(), cloneConfig)
		require.NoError(t, err)
		t.Cleanup(func() { _ = orchestrator.DeleteVolume(ctx(), cloneResult.Config.Name) })
		assertCloneMetadata(t, cloneResult, "sc-rwo", config.ReadOnlyMany)
	})

	t.Run("unset access mode keeps the source access mode", func(t *testing.T) {
		// Same StorageClass, so the cross-class check does not apply. AccessMode is left unset
		// and must remain the source volume's ReadWriteOnce.
		cloneConfig := &storage.VolumeConfig{
			Name:              volConfig.Name + "_clone_unset_mode",
			StorageClass:      volConfig.StorageClass,
			CloneSourceVolume: volConfig.Name,
			VolumeMode:        volConfig.VolumeMode,
		}
		cloneResult, err := orchestrator.CloneVolume(ctx(), cloneConfig)
		require.NoError(t, err)
		t.Cleanup(func() { _ = orchestrator.DeleteVolume(ctx(), cloneResult.Config.Name) })
		assertCloneMetadata(t, cloneResult, "sc-rwo", config.ReadWriteOnce)
	})

	t.Run("snapshot clone records the requested class and access mode", func(t *testing.T) {
		prevDriverCtx := config.CurrentDriverContext
		config.CurrentDriverContext = config.ContextCSI
		t.Cleanup(func() { config.CurrentDriverContext = prevDriverCtx })

		snapshotConfig := generateSnapshotConfig("clone-src-snap", volConfig.Name, volConfig.InternalName)
		_, err := orchestrator.CreateSnapshot(ctx(), snapshotConfig)
		require.NoError(t, err)
		t.Cleanup(func() { _ = orchestrator.DeleteSnapshot(ctx(), volConfig.Name, snapshotConfig.Name) })

		cloneConfig := &storage.VolumeConfig{
			Name:                volConfig.Name + "_snap_clone",
			StorageClass:        "sc-rom",
			AccessMode:          config.ReadOnlyMany,
			Protocol:            config.File,
			CloneSourceVolume:   volConfig.Name,
			CloneSourceSnapshot: snapshotConfig.Name,
			VolumeMode:          volConfig.VolumeMode,
		}
		cloneResult, err := orchestrator.CloneVolume(ctx(), cloneConfig)
		require.NoError(t, err)
		t.Cleanup(func() { _ = orchestrator.DeleteVolume(ctx(), cloneResult.Config.Name) })
		assertCloneMetadata(t, cloneResult, "sc-rom", config.ReadOnlyMany)
		assert.Equal(t, snapshotConfig.Name, cloneResult.Config.CloneSourceSnapshot)
	})

	t.Run("empty storage class is still rejected", func(t *testing.T) {
		cloneConfig := &storage.VolumeConfig{
			Name:              volConfig.Name + "_empty_class",
			AccessMode:        config.ReadWriteMany,
			CloneSourceVolume: volConfig.Name,
			VolumeMode:        volConfig.VolumeMode,
		}
		cloneResult, err := orchestrator.CloneVolume(ctx(), cloneConfig)
		require.Error(t, err)
		assert.True(t, errors.IsMismatchedStorageClassError(err))
		assert.Nil(t, cloneResult)
		_, getErr := orchestrator.GetVolume(ctx(), cloneConfig.Name)
		assert.Error(t, getErr)
	})

	t.Run("volume mode mismatch is still rejected", func(t *testing.T) {
		cloneConfig := &storage.VolumeConfig{
			Name:              volConfig.Name + "_bad_mode",
			StorageClass:      "sc-rwx",
			AccessMode:        config.ReadWriteMany,
			CloneSourceVolume: volConfig.Name,
			VolumeMode:        config.RawBlock,
		}
		cloneResult, err := orchestrator.CloneVolume(ctx(), cloneConfig)
		require.Error(t, err)
		assert.ErrorContains(t, err, "volume-mode")
		assert.Nil(t, cloneResult)
		_, getErr := orchestrator.GetVolume(ctx(), cloneConfig.Name)
		assert.Error(t, getErr)
	})

	t.Run("docker mode keeps the source class and access mode when the request omits them", func(t *testing.T) {
		// Docker plugin mode skips the cross-class check, so an omitted StorageClass is accepted
		// and the empty-string guards leave the source class and access mode in place. The Docker
		// frontend never sends this shape; it always sets StorageClass.
		t.Setenv(config.DockerPluginModeEnvVariable, "1")
		cloneConfig := &storage.VolumeConfig{
			Name:              volConfig.Name + "_docker_unset",
			Protocol:          config.File,
			CloneSourceVolume: volConfig.Name,
			VolumeMode:        volConfig.VolumeMode,
		}
		cloneResult, err := orchestrator.CloneVolume(ctx(), cloneConfig)
		require.NoError(t, err)
		t.Cleanup(func() { _ = orchestrator.DeleteVolume(ctx(), cloneResult.Config.Name) })
		assertCloneMetadata(t, cloneResult, "sc-rwo", config.ReadWriteOnce)
	})

	t.Run("docker mode records the requested storage class and keeps the source access mode", func(t *testing.T) {
		// Docker Create always sets StorageClass to an auto_sc_* name and leaves AccessMode empty.
		t.Setenv(config.DockerPluginModeEnvVariable, "1")
		cloneConfig := &storage.VolumeConfig{
			Name:              volConfig.Name + "_docker_class",
			StorageClass:      "auto_sc_clone",
			Protocol:          config.File,
			CloneSourceVolume: volConfig.Name,
			VolumeMode:        volConfig.VolumeMode,
		}
		cloneResult, err := orchestrator.CloneVolume(ctx(), cloneConfig)
		require.NoError(t, err)
		t.Cleanup(func() { _ = orchestrator.DeleteVolume(ctx(), cloneResult.Config.Name) })
		assertCloneMetadata(t, cloneResult, "auto_sc_clone", config.ReadWriteOnce)
	})
}

func TestCloneVolume_AccessModeProtocol(t *testing.T) {
	tests := []struct {
		name                string
		backendProto        config.Protocol
		sourceMode          config.VolumeMode
		sourceAccess        config.AccessMode
		cloneAccess         config.AccessMode
		clearSourceProtocol bool
		wantErrSubstr       string
	}{
		{
			name:          "filesystem read write many on block backend",
			backendProto:  config.Block,
			sourceMode:    config.Filesystem,
			sourceAccess:  config.ReadWriteOnce,
			cloneAccess:   config.ReadWriteMany,
			wantErrSubstr: "incompatible with source protocol block",
		},
		{
			name:                "filesystem read write many on block backend without source protocol",
			backendProto:        config.Block,
			sourceMode:          config.Filesystem,
			sourceAccess:        config.ReadWriteOnce,
			cloneAccess:         config.ReadWriteMany,
			clearSourceProtocol: true,
			wantErrSubstr:       "incompatible with source protocol block on backend backend-block",
		},
		{
			name:                "filesystem read write many on file backend without source protocol",
			backendProto:        config.File,
			sourceMode:          config.Filesystem,
			sourceAccess:        config.ReadWriteOnce,
			cloneAccess:         config.ReadWriteMany,
			clearSourceProtocol: true,
		},
		{
			name:         "filesystem read write once on block backend",
			backendProto: config.Block,
			sourceMode:   config.Filesystem,
			sourceAccess: config.ReadWriteOnce,
			cloneAccess:  config.ReadWriteOnce,
		},
		{
			name:         "filesystem read only many on block backend",
			backendProto: config.Block,
			sourceMode:   config.Filesystem,
			sourceAccess: config.ReadWriteOnce,
			cloneAccess:  config.ReadOnlyMany,
		},
		{
			name:         "raw block read write many on block backend",
			backendProto: config.Block,
			sourceMode:   config.RawBlock,
			sourceAccess: config.ReadWriteOnce,
			cloneAccess:  config.ReadWriteMany,
		},
		{
			name:         "filesystem read write many on file backend",
			backendProto: config.File,
			sourceMode:   config.Filesystem,
			sourceAccess: config.ReadWriteOnce,
			cloneAccess:  config.ReadWriteMany,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orchestrator := getOrchestrator(t, false)
			backendName := "backend-" + string(tt.backendProto)
			cfg, err := fakedriver.NewFakeStorageDriverConfigJSON(
				backendName, tt.backendProto, tu.GenerateFakePools(1), nil)
			require.NoError(t, err)
			_, err = orchestrator.AddBackend(ctx(), cfg, "")
			require.NoError(t, err)
			defer orchestrator.DeleteBackend(ctx(), backendName)

			storageClass := &storageclass.Config{Name: "sc"}
			_, err = orchestrator.AddStorageClass(ctx(), storageClass)
			require.NoError(t, err)
			defer orchestrator.DeleteStorageClass(ctx(), storageClass.Name)

			source := tu.GenerateVolumeConfig("source", 1, "sc", tt.backendProto)
			source.VolumeMode = tt.sourceMode
			source.AccessMode = tt.sourceAccess
			_, err = orchestrator.AddVolume(ctx(), source)
			require.NoError(t, err)
			defer orchestrator.DeleteVolume(ctx(), source.Name)
			if tt.clearSourceProtocol {
				orchestrator.volumes[source.Name].Config.Protocol = ""
			}

			clone, err := orchestrator.CloneVolume(ctx(), &storage.VolumeConfig{
				Name:              "clone",
				StorageClass:      "sc",
				AccessMode:        tt.cloneAccess,
				CloneSourceVolume: source.Name,
				VolumeMode:        tt.sourceMode,
			})
			if tt.wantErrSubstr != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, tt.wantErrSubstr)
				assert.Nil(t, clone)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, clone)
			defer orchestrator.DeleteVolume(ctx(), clone.Config.Name)
			if !tt.clearSourceProtocol {
				assert.Equal(t, tt.backendProto, clone.Config.Protocol)
			}
		})
	}
}

func TestCloneVolume_WithImportNotManaged(t *testing.T) {
	orchestrator := getOrchestrator(t, false)
	defer cleanup(t, orchestrator)

	cfg, err := fakedriver.NewFakeStorageDriverConfigJSON("storageDriver", "block", tu.GenerateFakePools(1), nil)
	if !assert.NoError(t, err) {
		return
	}

	_, err = orchestrator.AddBackend(ctx(), cfg, "")
	if !assert.NoError(t, err) {
		return
	}

	storageClass := &storageclass.Config{Name: "sc"}
	_, err = orchestrator.AddStorageClass(ctx(), storageClass)
	if !assert.NoError(t, err) {
		return
	}

	volConfig := tu.GenerateVolumeConfig("sourceVolume", 1, "sc", config.Block)
	volConfig.ImportNotManaged = true
	_, err = orchestrator.AddVolume(ctx(), volConfig)
	if !assert.NoError(t, err) {
		return
	}

	testCases := []struct {
		name string
		err  error
	}{
		{"Success", nil},
		{"Fail", fmt.Errorf("cannot clone an unmanaged volume without a snapshot")},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			cloneConfig := &storage.VolumeConfig{
				Name:              "clonedVolume",
				StorageClass:      volConfig.StorageClass,
				CloneSourceVolume: volConfig.Name,
				VolumeMode:        volConfig.VolumeMode,
			}

			if tt.name == "Fail" {
				config.CurrentDriverContext = config.ContextDocker
				defer func() { config.CurrentDriverContext = "" }()
			}

			if tt.name == "Success" {
				config.CurrentDriverContext = config.ContextCSI
				defer func() { config.CurrentDriverContext = "" }()

				// If the source is a snapshot, inject a snapshot into the core.
				cloneConfig.CloneSourceSnapshot = "sourceSnap"
				snapshot := &storage.Snapshot{
					Config: generateSnapshotConfig(
						cloneConfig.CloneSourceSnapshot, volConfig.Name, volConfig.InternalName,
					),
				}
				snapshot.Config.InternalName = "sourceSnap"
				orchestrator.snapshots[snapshot.ID()] = snapshot
			}

			cloneResult, err := orchestrator.CloneVolume(ctx(), cloneConfig)
			assert.Equal(t, tt.err, err)

			if tt.name == "Success" && assert.NotNil(t, cloneResult) && assert.NotNil(t, cloneResult.Config) {
				assert.False(t, cloneResult.Config.ImportNotManaged)
			}

			if tt.name != "Success" {
				assert.Nil(t, cloneResult)
			}

			_ = orchestrator.DeleteVolume(ctx(), cloneConfig.Name)
		})
	}
}

// This test is modeled after TestAddStorageClassVolumes, but we don't need all the
// tests around storage class deletion, etc.
func TestCloneVolumes(t *testing.T) {
	mockPools := tu.GetFakePools()
	orchestrator := getOrchestrator(t, false)

	errored := false
	for _, c := range []struct {
		name      string
		protocol  config.Protocol
		poolNames []string
	}{
		{
			name:      "fast-a",
			protocol:  config.File,
			poolNames: []string{tu.FastSmall, tu.FastThinOnly},
		},
		{
			name:      "fast-b",
			protocol:  config.File,
			poolNames: []string{tu.FastThinOnly, tu.FastUniqueAttr},
		},
		{
			name:      "slow-file",
			protocol:  config.File,
			poolNames: []string{tu.SlowNoSnapshots, tu.SlowSnapshots},
		},
		{
			name:      "slow-block",
			protocol:  config.Block,
			poolNames: []string{tu.SlowNoSnapshots, tu.SlowSnapshots, tu.MediumOverlap},
		},
	} {
		pools := make(map[string]*fake.StoragePool, len(c.poolNames))
		for _, poolName := range c.poolNames {
			pools[poolName] = mockPools[poolName]
		}

		volumes := make([]fake.Volume, 0)
		cfg, err := fakedriver.NewFakeStorageDriverConfigJSON(
			c.name, c.protocol,
			pools, volumes,
		)
		if err != nil {
			t.Fatalf("Unable to generate cfg JSON for %s: %v", c.name, err)
		}
		_, err = orchestrator.AddBackend(ctx(), cfg, "")
		if err != nil {
			t.Errorf("Unable to add backend %s: %v", c.name, err)
			errored = true
		}
		orchestrator.mutex.Lock()
		backend, err := orchestrator.getBackendByBackendName(c.name)
		if backend == nil || err != nil {
			t.Fatalf("Backend %s not stored in orchestrator", c.name)
		}
		persistentBackend, err := orchestrator.storeClient.GetBackend(ctx(), c.name)
		if err != nil {
			t.Fatalf("Unable to get backend %s from persistent store: %v", c.name, err)
		} else if !reflect.DeepEqual(backend.ConstructPersistent(ctx()), persistentBackend) {
			t.Error("Wrong data stored for backend ", c.name)
		}
		orchestrator.mutex.Unlock()
	}
	if errored {
		t.Fatal("Failed to add all backends; aborting remaining tests.")
	}

	// Add storage classes
	storageClasses := []storageClassTest{
		{
			config: &storageclass.Config{
				Name: "slow",
				Attributes: map[string]sa.Request{
					sa.IOPS:             sa.NewIntRequest(40),
					sa.Snapshots:        sa.NewBoolRequest(true),
					sa.ProvisioningType: sa.NewStringRequest("thin"),
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "slow-file", Pool: tu.SlowSnapshots},
				{Backend: "slow-block", Pool: tu.SlowSnapshots},
			},
		},
		{
			config: &storageclass.Config{
				Name: "fast",
				Attributes: map[string]sa.Request{
					sa.IOPS:             sa.NewIntRequest(2000),
					sa.Snapshots:        sa.NewBoolRequest(true),
					sa.ProvisioningType: sa.NewStringRequest("thin"),
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastUniqueAttr},
			},
		},
		{
			config: &storageclass.Config{
				Name: "fast-unique",
				Attributes: map[string]sa.Request{
					sa.IOPS:             sa.NewIntRequest(2000),
					sa.Snapshots:        sa.NewBoolRequest(true),
					sa.ProvisioningType: sa.NewStringRequest("thin"),
					sa.UniqueOptions:    sa.NewStringRequest("baz"),
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-b", Pool: tu.FastUniqueAttr},
			},
		},
		{
			config: &storageclass.Config{
				Name: "specific",
				AdditionalPools: map[string][]string{
					"fast-a":     {tu.FastThinOnly},
					"slow-block": {tu.SlowNoSnapshots, tu.MediumOverlap},
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "slow-block", Pool: tu.SlowNoSnapshots},
				{Backend: "slow-block", Pool: tu.MediumOverlap},
			},
		},
		{
			config: &storageclass.Config{
				Name: "specificNoMatch",
				AdditionalPools: map[string][]string{
					"unknown": {tu.FastThinOnly},
				},
			},
			expected: []*tu.PoolMatch{},
		},
		{
			config: &storageclass.Config{
				Name: "mixed",
				AdditionalPools: map[string][]string{
					"slow-file": {tu.SlowNoSnapshots},
					"fast-b":    {tu.FastThinOnly, tu.FastUniqueAttr},
				},
				Attributes: map[string]sa.Request{
					sa.IOPS:             sa.NewIntRequest(2000),
					sa.Snapshots:        sa.NewBoolRequest(true),
					sa.ProvisioningType: sa.NewStringRequest("thin"),
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastUniqueAttr},
				{Backend: "slow-file", Pool: tu.SlowNoSnapshots},
			},
		},
		{
			config: &storageclass.Config{
				Name: "emptyStorageClass",
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastUniqueAttr},
				{Backend: "slow-file", Pool: tu.SlowNoSnapshots},
				{Backend: "slow-file", Pool: tu.SlowSnapshots},
				{Backend: "slow-block", Pool: tu.SlowNoSnapshots},
				{Backend: "slow-block", Pool: tu.SlowSnapshots},
				{Backend: "slow-block", Pool: tu.MediumOverlap},
			},
		},
	}
	for _, s := range storageClasses {
		_, err := orchestrator.AddStorageClass(ctx(), s.config)
		if err != nil {
			t.Errorf("Unable to add storage class %s: %v", s.config.Name, err)
			continue
		}
		validateStorageClass(t, orchestrator, s.config.Name, s.expected)
	}

	for _, s := range []struct {
		name            string
		config          *storage.VolumeConfig
		expectedSuccess bool
		expectedMatches []*tu.PoolMatch
	}{
		{
			name:            "file",
			config:          tu.GenerateVolumeConfig("file", 1, "fast", config.File),
			expectedSuccess: true,
			expectedMatches: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastUniqueAttr},
			},
		},
		{
			name:            "block",
			config:          tu.GenerateVolumeConfig("block", 1, "specific", config.Block),
			expectedSuccess: true,
			expectedMatches: []*tu.PoolMatch{
				{Backend: "slow-block", Pool: tu.SlowNoSnapshots},
				{Backend: "slow-block", Pool: tu.MediumOverlap},
			},
		},
	} {
		// Create the source volume
		_, err := orchestrator.AddVolume(ctx(), s.config)
		if err != nil {
			t.Errorf("%s: got unexpected error %v", s.name, err)
			continue
		}

		// Now clone the volume and ensure everything looks fine
		cloneName := s.config.Name + "_clone"
		cloneConfig := &storage.VolumeConfig{
			Name:              cloneName,
			StorageClass:      s.config.StorageClass,
			CloneSourceVolume: s.config.Name,
			VolumeMode:        s.config.VolumeMode,
		}
		cloneResult, err := orchestrator.CloneVolume(ctx(), cloneConfig)
		if err != nil {
			t.Errorf("%s: got unexpected error %v", s.name, err)
			continue
		}

		orchestrator.mutex.Lock()

		volume, found := orchestrator.volumes[s.config.Name]
		if !found {
			t.Errorf("%s: did not get volume where expected.", s.name)
		}
		clone, found := orchestrator.volumes[cloneName]
		if !found {
			t.Errorf("%s: did not get volume clone where expected.", cloneName)
		}

		// Clone must reside in the same place as the source
		if clone.BackendUUID != volume.BackendUUID {
			t.Errorf("%s: Clone placed on unexpected backend: %s", cloneName, clone.BackendUUID)
		}

		// Clone should be registered in the store just like any other volume
		externalClone, err := orchestrator.storeClient.GetVolume(ctx(), cloneName)
		if err != nil {
			t.Errorf("%s: unable to communicate with backing store: %v", cloneName, err)
		}
		if !reflect.DeepEqual(externalClone, cloneResult) {
			t.Errorf("%s: external volume %s stored in backend does not match created volume.", cloneName,
				externalClone.Config.Name)
			externalCloneJSON, err := json.Marshal(externalClone)
			if err != nil {
				t.Fatal("Unable to remarshal JSON: ", err)
			}
			origCloneJSON, err := json.Marshal(cloneResult)
			if err != nil {
				t.Fatal("Unable to remarshal JSON: ", err)
			}
			t.Logf("\tExpected: %s\n\tGot: %s\n", string(externalCloneJSON), string(origCloneJSON))
		}

		orchestrator.mutex.Unlock()
	}

	cleanup(t, orchestrator)
}

func TestCloneVolumeWithMismatchedStorageClass(t *testing.T) {
	ctx := context.Background()
	mockPools := tu.GetFakePools()
	orchestrator := getOrchestrator(t, false)

	// Add backends
	backendConfig, err := fakedriver.NewFakeStorageDriverConfigJSON(
		"fast-backend",
		config.File,
		map[string]*fake.StoragePool{
			tu.FastSmall: mockPools[tu.FastSmall],
		},
		[]fake.Volume{},
	)
	if err != nil {
		t.Fatalf("Unable to generate backend config JSON: %v", err)
	}
	_, err = orchestrator.AddBackend(ctx, backendConfig, "")
	if err != nil {
		t.Fatalf("Unable to add backend: %v", err)
	}

	// Add storage classes
	storageClasses := []storageClassTest{
		{
			config: &storageclass.Config{
				Name: "fast",
				Attributes: map[string]sa.Request{
					sa.IOPS:             sa.NewIntRequest(2000),
					sa.Snapshots:        sa.NewBoolRequest(true),
					sa.ProvisioningType: sa.NewStringRequest("thin"),
				},
			},
			expected: []*tu.PoolMatch{{Backend: "fast-backend", Pool: tu.FastSmall}},
		},
		{
			config: &storageclass.Config{
				Name: "slow",
				Attributes: map[string]sa.Request{
					sa.IOPS:             sa.NewIntRequest(40),
					sa.Snapshots:        sa.NewBoolRequest(true),
					sa.ProvisioningType: sa.NewStringRequest("thin"),
				},
			},
			expected: []*tu.PoolMatch{},
		},
	}
	for _, sc := range storageClasses {
		if _, err := orchestrator.AddStorageClass(ctx, sc.config); err != nil {
			t.Fatalf("Unable to add storage class %s %v", sc.config.Name, err)
		}
	}

	// Create source volume
	sourceConfig := tu.GenerateVolumeConfig("source-vol", 1, "fast", config.File)
	_, err = orchestrator.AddVolume(ctx, sourceConfig)
	if err != nil {
		t.Fatalf("Unable to add source volume: %v", err)
	}

	// Attempt to clone with mismatched storage class
	cloneConfig := &storage.VolumeConfig{
		Name:              "clone-vol",
		StorageClass:      "slow", // Mismatched storage class
		CloneSourceVolume: "source-vol",
		VolumeMode:        "file",
	}
	_, err = orchestrator.CloneVolume(ctx, cloneConfig)

	// Verify error
	if err == nil {
		t.Error("Expected error when cloning with mismatched storage class, but got none")
	} else if !errors.IsMismatchedStorageClassError(err) {
		t.Errorf("Expected CloneStorageClassNotMatchError, got: %v", err)
	}

	// Verify clone was not created
	orchestrator.mutex.Lock()
	_, found := orchestrator.volumes["clone-vol"]
	if found {
		t.Error("Clone volume was created despite mismatched storage class")
	}
	orchestrator.mutex.Unlock()

	// Verify source volume still exists
	_, err = orchestrator.storeClient.GetVolume(ctx, "source-vol")
	if err != nil {
		t.Errorf("Source volume not found after failed clone attempt: %v", err)
	}

	cleanup(t, orchestrator)
}

func TestCloneVolumeWithDifferentStorageClassSameBackend(t *testing.T) {
	ctx := context.Background()
	mockPools := tu.GetFakePools()
	orchestrator := getOrchestrator(t, false)

	// Add a backend with a pool that satisfies both storage classes
	backendConfig, err := fakedriver.NewFakeStorageDriverConfigJSON(
		"fast-backend",
		config.File,
		map[string]*fake.StoragePool{
			tu.FastSmall: mockPools[tu.FastSmall],
		},
		[]fake.Volume{},
	)
	if err != nil {
		t.Fatalf("Unable to generate backend config JSON: %v", err)
	}
	_, err = orchestrator.AddBackend(ctx, backendConfig, "")
	if err != nil {
		t.Fatalf("Unable to add backend: %v", err)
	}

	// Add two storage classes that both match the same backend via AdditionalPools
	storageClasses := []storageClassTest{
		{
			config: &storageclass.Config{
				Name:            "sc-source",
				AdditionalPools: map[string][]string{"fast-backend": {tu.FastSmall}},
			},
			expected: []*tu.PoolMatch{{Backend: "fast-backend", Pool: tu.FastSmall}},
		},
		{
			config: &storageclass.Config{
				Name:            "sc-dest",
				AdditionalPools: map[string][]string{"fast-backend": {tu.FastSmall}},
			},
			expected: []*tu.PoolMatch{{Backend: "fast-backend", Pool: tu.FastSmall}},
		},
	}
	for _, sc := range storageClasses {
		if _, err := orchestrator.AddStorageClass(ctx, sc.config); err != nil {
			t.Fatalf("Unable to add storage class %s: %v", sc.config.Name, err)
		}
	}

	// Create source volume with sc-source
	sourceConfig := tu.GenerateVolumeConfig("source-vol", 1, "sc-source", config.File)
	_, err = orchestrator.AddVolume(ctx, sourceConfig)
	if err != nil {
		t.Fatalf("Unable to add source volume: %v", err)
	}

	// Clone with a different storage class (sc-dest) that shares the same backend
	cloneConfig := &storage.VolumeConfig{
		Name:              "clone-vol",
		StorageClass:      "sc-dest",
		CloneSourceVolume: "source-vol",
		VolumeMode:        config.Filesystem,
	}
	cloneResult, err := orchestrator.CloneVolume(ctx, cloneConfig)

	// Verify success - different SC but same backend should be allowed
	if err != nil {
		t.Errorf("Expected clone to succeed with different storage class on same backend, got error: %v", err)
	}
	if cloneResult == nil {
		t.Fatal("Expected clone result, got nil")
	}

	// Verify clone was created and resides on the same backend
	orchestrator.mutex.Lock()
	sourceVol, found := orchestrator.volumes["source-vol"]
	if !found {
		t.Fatal("Source volume not found in cache")
	}
	cloneVol, found := orchestrator.volumes["clone-vol"]
	if !found {
		t.Fatal("Clone volume not found in cache")
	}
	if cloneVol.BackendUUID != sourceVol.BackendUUID {
		t.Errorf("Clone placed on unexpected backend: %s (expected %s)", cloneVol.BackendUUID, sourceVol.BackendUUID)
	}
	orchestrator.mutex.Unlock()

	cleanup(t, orchestrator)
}

func TestCloneVolumeWithDifferentStorageClassDifferentBackend(t *testing.T) {
	ctx := context.Background()
	mockPools := tu.GetFakePools()
	orchestrator := getOrchestrator(t, false)

	// Add first backend (fast) with a fast pool
	backendConfig1, err := fakedriver.NewFakeStorageDriverConfigJSON(
		"fast-backend",
		config.File,
		map[string]*fake.StoragePool{
			tu.FastSmall: mockPools[tu.FastSmall],
		},
		[]fake.Volume{},
	)
	if err != nil {
		t.Fatalf("Unable to generate backend config JSON: %v", err)
	}
	_, err = orchestrator.AddBackend(ctx, backendConfig1, "")
	if err != nil {
		t.Fatalf("Unable to add first backend: %v", err)
	}

	// Add second backend (slow) with a slow pool
	backendConfig2, err := fakedriver.NewFakeStorageDriverConfigJSON(
		"slow-backend",
		config.File,
		map[string]*fake.StoragePool{
			tu.SlowSnapshots: mockPools[tu.SlowSnapshots],
		},
		[]fake.Volume{},
	)
	if err != nil {
		t.Fatalf("Unable to generate backend config JSON: %v", err)
	}
	_, err = orchestrator.AddBackend(ctx, backendConfig2, "")
	if err != nil {
		t.Fatalf("Unable to add second backend: %v", err)
	}

	// Add two storage classes, each matching a different backend exclusively
	storageClasses := []storageClassTest{
		{
			config: &storageclass.Config{
				Name:            "sc-fast",
				AdditionalPools: map[string][]string{"fast-backend": {tu.FastSmall}},
			},
			expected: []*tu.PoolMatch{{Backend: "fast-backend", Pool: tu.FastSmall}},
		},
		{
			config: &storageclass.Config{
				Name:            "sc-slow",
				AdditionalPools: map[string][]string{"slow-backend": {tu.SlowSnapshots}},
			},
			expected: []*tu.PoolMatch{{Backend: "slow-backend", Pool: tu.SlowSnapshots}},
		},
	}
	for _, sc := range storageClasses {
		if _, err := orchestrator.AddStorageClass(ctx, sc.config); err != nil {
			t.Fatalf("Unable to add storage class %s: %v", sc.config.Name, err)
		}
	}

	// Create source volume on sc-fast (goes to fast-backend)
	sourceConfig := tu.GenerateVolumeConfig("source-vol", 1, "sc-fast", config.File)
	_, err = orchestrator.AddVolume(ctx, sourceConfig)
	if err != nil {
		t.Fatalf("Unable to add source volume: %v", err)
	}

	// Attempt to clone with sc-slow (only has slow-backend, not fast-backend)
	cloneConfig := &storage.VolumeConfig{
		Name:              "clone-vol",
		StorageClass:      "sc-slow",
		CloneSourceVolume: "source-vol",
		VolumeMode:        config.Filesystem,
	}
	_, err = orchestrator.CloneVolume(ctx, cloneConfig)

	// Verify error - different SCs with different backends should fail
	if err == nil {
		t.Error("Expected error when cloning with different storage class on different backend, but got none")
	} else if !errors.IsMismatchedStorageClassError(err) {
		t.Errorf("Expected MismatchedStorageClassError, got: %v", err)
	}

	// Verify clone was not created
	orchestrator.mutex.Lock()
	_, found := orchestrator.volumes["clone-vol"]
	if found {
		t.Error("Clone volume was created despite different backends")
	}
	orchestrator.mutex.Unlock()

	cleanup(t, orchestrator)
}

func addBackend(
	t *testing.T, orchestrator *TridentOrchestrator, backendName string, backendProtocol config.Protocol,
) {
	volumes := []fake.Volume{
		{Name: "origVolume01", RequestedPool: "primary", PhysicalPool: "primary", SizeBytes: 1000000000},
		{Name: "origVolume02", RequestedPool: "primary", PhysicalPool: "primary", SizeBytes: 1000000000},
	}
	configJSON, err := fakedriver.NewFakeStorageDriverConfigJSON(
		backendName,
		backendProtocol,
		map[string]*fake.StoragePool{
			"primary": {
				Attrs: map[string]sa.Offer{
					sa.Media:            sa.NewStringOffer("hdd"),
					sa.ProvisioningType: sa.NewStringOffer("thick", "thin"),
					// testingAttribute is here to ensure that only one
					// storage class will match this backend.
					sa.TestingAttribute: sa.NewBoolOffer(true),
				},
				Bytes: 100 * 1024 * 1024 * 1024,
			},
		},
		volumes,
	)
	if err != nil {
		t.Fatal("Unable to create mock driver config JSON: ", err)
	}
	_, err = orchestrator.AddBackend(ctx(), configJSON, "")
	if err != nil {
		t.Fatalf("Unable to add initial backend: %v", err)
	}
}

// addBackendStorageClass creates a backend and storage class for tests
// that don't care deeply about this functionality.
func addBackendStorageClass(
	t *testing.T,
	orchestrator *TridentOrchestrator,
	backendName string,
	scName string,
	backendProtocol config.Protocol,
) {
	addBackend(t, orchestrator, backendName, backendProtocol)
	_, err := orchestrator.AddStorageClass(
		ctx(), &storageclass.Config{
			Name: scName,
			Attributes: map[string]sa.Request{
				sa.Media:            sa.NewStringRequest("hdd"),
				sa.ProvisioningType: sa.NewStringRequest("thick"),
				sa.TestingAttribute: sa.NewBoolRequest(true),
			},
		},
	)
	if err != nil {
		t.Fatal("Unable to add storage class: ", err)
	}
}

// TestAddVolumeRetryCleanup_PreservesTransactionForInProgressCreate covers the errors a driver uses to say
// the create has not finished: the create itself is still running, or an unusable volume left by an earlier
// attempt is still being deleted so the create can start over. Both have to keep a retry transaction, or the
// next attempt loses the state it needs and the volume is orphaned on the backend.
func TestAddVolumeRetryCleanup_PreservesTransactionForInProgressCreate(t *testing.T) {
	tests := []struct {
		name          string
		driverErr     error
		wantTxnOp     storage.VolumeOperation
		assertMessage string
	}{
		{
			name:          "CreateStillInProgress",
			driverErr:     errors.VolumeCreatingError("volume vol1 is busy: volume create job exists"),
			wantTxnOp:     storage.VolumeCreating,
			assertMessage: "A create still in progress must be preserved as a VolumeCreating transaction",
		},
		{
			name:          "UnusableVolumeStillDeleting",
			driverErr:     errors.VolumeDeletingError("volume vol1 delete is still in progress"),
			wantTxnOp:     storage.VolumeCreating,
			assertMessage: "A leftover volume still being deleted must be preserved for retry as well",
		},
		{
			name:          "PermanentFailure",
			driverErr:     errors.New("aggregate is full"),
			wantTxnOp:     storage.AddVolume,
			assertMessage: "A permanent failure must be left for addVolumeCleanup to roll back",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orchestrator := newTestTridentOrchestrator(t, persistentstore.NewInMemoryClient())

			mockCtrl := gomock.NewController(t)
			backend := mockstorage.NewMockBackend(mockCtrl)
			backend.EXPECT().BackendUUID().Return("backend-uuid").AnyTimes()
			pool := storage.NewStoragePool(backend, "pool1")

			volumeConfig := tu.GenerateVolumeConfig("vol1", 1, "slow", config.File)
			txn := &storage.VolumeTransaction{Config: volumeConfig, Op: storage.AddVolume}
			require.NoError(t, orchestrator.storeClient.AddVolumeTransaction(ctx(), txn))

			err := orchestrator.addVolumeRetryCleanup(ctx(), test.driverErr, backend, pool, txn, volumeConfig, nil)

			assert.Equal(t, test.driverErr, err, "addVolumeRetryCleanup must hand back the driver's error")

			storedTxn, getErr := orchestrator.storeClient.GetVolumeTransaction(ctx(), txn)
			require.NoError(t, getErr)
			require.NotNil(t, storedTxn, "the transaction must still be there")
			assert.Equal(t, test.wantTxnOp, storedTxn.Op, test.assertMessage)
		})
	}
}

// TestAddVolumeRetryCleanup_RecordsDriverChangesToCreatingTransaction covers a create that is still in progress
// after the driver changed the volume config, for instance by replacing the backend volume it had created. The
// stored transaction has to follow, or a later cleanup addresses the volume the transaction used to describe; the
// placement and the start time that drives the reaper must stay as they were.
func TestAddVolumeRetryCleanup_RecordsDriverChangesToCreatingTransaction(t *testing.T) {
	for _, storedOp := range []storage.VolumeOperation{storage.VolumeCreating, storage.AddVolume} {
		t.Run(string(storedOp), func(t *testing.T) {
			orchestrator := newTestTridentOrchestrator(t, persistentstore.NewInMemoryClient())

			mockCtrl := gomock.NewController(t)
			backend := mockstorage.NewMockBackend(mockCtrl)
			backend.EXPECT().BackendUUID().Return("backend-uuid").AnyTimes()
			pool := storage.NewStoragePool(backend, "pool1")

			startTime := time.Now().Add(-2 * time.Hour)
			attributes := json.RawMessage(`{"provisioningType":{"type":"string","value":"thin"}}`)
			storedConfig := tu.GenerateVolumeConfig("vol1", 1, "slow", config.File)
			storedConfig.BackendVolumeID = "uuid-a"
			stored := &storage.VolumeTransaction{
				Op: storedOp,
				VolumeCreatingConfig: &storage.VolumeCreatingConfig{
					StartTime:              startTime,
					BackendUUID:            "backend-uuid",
					Pool:                   "pool1",
					StorageClassAttributes: attributes,
					VolumeConfig:           *storedConfig,
				},
			}
			if storedOp == storage.AddVolume {
				stored.Config = storedConfig
			}
			require.NoError(t, orchestrator.storeClient.AddVolumeTransaction(ctx(), stored))

			// The driver replaced the volume the transaction describes with another one.
			driverConfig := storedConfig.ConstructClone()
			driverConfig.BackendVolumeID = "uuid-b"

			creatingErr := errors.VolumeCreatingError("volume vol1 is busy")
			err := orchestrator.addVolumeRetryCleanup(ctx(), creatingErr, backend, pool, stored, driverConfig, nil)

			assert.Equal(t, creatingErr, err)

			updated, getErr := orchestrator.storeClient.GetVolumeTransaction(ctx(), stored)
			require.NoError(t, getErr)
			require.NotNil(t, updated)
			require.NotNil(t, updated.VolumeCreatingConfig)
			assert.Equal(t, storage.VolumeCreating, updated.Op)
			assert.Equal(t, "uuid-b", updated.VolumeCreatingConfig.BackendVolumeID)
			assert.Equal(t, startTime, updated.VolumeCreatingConfig.StartTime, "the start time must not restart")
			assert.Equal(t, "backend-uuid", updated.VolumeCreatingConfig.BackendUUID)
			assert.Equal(t, "pool1", updated.VolumeCreatingConfig.Pool)
			assert.JSONEq(t, string(attributes), string(updated.VolumeCreatingConfig.StorageClassAttributes),
				"the storage class attributes of the original create must be kept")
		})
	}
}

// TestAddVolumeRetry_HardFailureRemovesVolumeBeforeReleasingPlacement covers a resumed create that fails for a
// reason other than the create being in progress. An earlier attempt may have left the volume on the backend, so
// the transaction that records where it is may only go once the backend confirms the volume is gone.
func TestAddVolumeRetry_HardFailureRemovesVolumeBeforeReleasingPlacement(t *testing.T) {
	createErr := errors.New("volume is not created because the backend is suspended")

	tests := []struct {
		name        string
		removeErr   error
		wantTxnKept bool
	}{
		{name: "VolumeRemoved", removeErr: nil, wantTxnKept: false},
		{name: "VolumeCannotBeRemoved", removeErr: errors.New("backend unreachable"), wantTxnKept: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orchestrator := newTestTridentOrchestrator(t, persistentstore.NewInMemoryClient())

			mockCtrl := gomock.NewController(t)
			backend := mockstorage.NewMockBackend(mockCtrl)
			backend.EXPECT().BackendUUID().Return("backend-uuid").AnyTimes()
			backend.EXPECT().Name().Return("testBackend").AnyTimes()
			pool := storage.NewStoragePool(backend, "pool1")
			backend.EXPECT().StoragePools().Return(makeSyncMapFromMap(map[string]storage.Pool{"pool1": pool})).AnyTimes()
			orchestrator.backends["backend-uuid"] = backend

			txn := &storage.VolumeTransaction{
				Op: storage.VolumeCreating,
				VolumeCreatingConfig: &storage.VolumeCreatingConfig{
					StartTime:    time.Now().Add(-time.Hour),
					BackendUUID:  "backend-uuid",
					Pool:         "pool1",
					VolumeConfig: *tu.GenerateVolumeConfig("vol1", 1, "slow", config.File),
				},
			}
			require.NoError(t, orchestrator.storeClient.AddVolumeTransaction(ctx(), txn))

			backend.EXPECT().AddVolume(
				gomock.Any(), &txn.VolumeCreatingConfig.VolumeConfig, gomock.Any(), gomock.Any(), true,
			).Return(nil, createErr)
			backend.EXPECT().RemoveVolume(gomock.Any(), &txn.VolumeCreatingConfig.VolumeConfig).Return(test.removeErr)

			result, err := orchestrator.addVolumeRetry(ctx(), txn)

			assert.Nil(t, result)
			require.Error(t, err)
			if test.wantTxnKept {
				assert.True(t, errors.IsVolumeCreatingError(err), "the create must stay in progress: %v", err)
				assert.ErrorContains(t, err, createErr.Error())
			} else {
				assert.ErrorIs(t, err, createErr)
				assert.False(t, errors.IsVolumeCreatingError(err))
			}

			storedTxn, getErr := orchestrator.storeClient.GetVolumeTransaction(ctx(), txn)
			require.NoError(t, getErr)
			assert.Equal(t, test.wantTxnKept, storedTxn != nil)
		})
	}
}

// TestCloneVolumeRetry_HardFailureRemovesVolumeBeforeReleasingPlacement covers a resumed clone that fails for a
// reason other than the clone being in progress. An earlier attempt may have left the clone on the backend, so
// the transaction that records where it is may only go once the backend confirms the volume is gone.
func TestCloneVolumeRetry_HardFailureRemovesVolumeBeforeReleasingPlacement(t *testing.T) {
	createErr := errors.New("volume is not created because the backend is suspended")

	tests := []struct {
		name        string
		removeErr   error
		wantTxnKept bool
	}{
		{name: "VolumeRemoved", removeErr: nil, wantTxnKept: false},
		{name: "VolumeCannotBeRemoved", removeErr: errors.New("backend unreachable"), wantTxnKept: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orchestrator := newTestTridentOrchestrator(t, persistentstore.NewInMemoryClient())

			mockCtrl := gomock.NewController(t)
			backend := mockstorage.NewMockBackend(mockCtrl)
			backend.EXPECT().BackendUUID().Return("backend-uuid").AnyTimes()
			backend.EXPECT().Name().Return("testBackend").AnyTimes()
			pool := storage.NewStoragePool(backend, "pool1")
			backend.EXPECT().StoragePools().Return(makeSyncMapFromMap(map[string]storage.Pool{"pool1": pool})).AnyTimes()
			orchestrator.backends["backend-uuid"] = backend

			sourceConfig := tu.GenerateVolumeConfig("source", 1, "slow", config.File)
			orchestrator.volumes[sourceConfig.Name] = &storage.Volume{
				Config:      sourceConfig,
				BackendUUID: "backend-uuid",
			}
			cloneConfig := tu.GenerateVolumeConfig("clone", 1, "slow", config.File)
			cloneConfig.CloneSourceVolume = sourceConfig.Name
			cloneConfig.CloneSourceVolumeInternal = sourceConfig.InternalName

			txn := &storage.VolumeTransaction{
				Op: storage.VolumeCreating,
				VolumeCreatingConfig: &storage.VolumeCreatingConfig{
					StartTime:    time.Now().Add(-time.Hour),
					BackendUUID:  "backend-uuid",
					Pool:         "pool1",
					VolumeConfig: *cloneConfig,
				},
			}
			require.NoError(t, orchestrator.storeClient.AddVolumeTransaction(ctx(), txn))

			backend.EXPECT().CloneVolume(
				gomock.Any(), sourceConfig, &txn.VolumeCreatingConfig.VolumeConfig, gomock.Any(), true,
			).Return(nil, createErr)
			backend.EXPECT().RemoveVolume(gomock.Any(), &txn.VolumeCreatingConfig.VolumeConfig).Return(test.removeErr)

			result, err := orchestrator.cloneVolumeRetry(ctx(), txn)

			assert.Nil(t, result)
			require.Error(t, err)
			if test.wantTxnKept {
				assert.True(t, errors.IsVolumeCreatingError(err), "the clone must stay in progress: %v", err)
				assert.ErrorContains(t, err, createErr.Error())
			} else {
				assert.ErrorIs(t, err, createErr)
				assert.False(t, errors.IsVolumeCreatingError(err))
			}

			storedTxn, getErr := orchestrator.storeClient.GetVolumeTransaction(ctx(), txn)
			require.NoError(t, getErr)
			assert.Equal(t, test.wantTxnKept, storedTxn != nil)
		})
	}
}

// TestAddVolumeCleanup_KeepsTransactionForInProgressCreate is the other half of the retry path: the cleanup
// that rolls a failed create back must not delete the transaction that addVolumeRetryCleanup just preserved.
func TestAddVolumeCleanup_KeepsTransactionForInProgressCreate(t *testing.T) {
	tests := []struct {
		name          string
		driverErr     error
		wantTxnKept   bool
		assertMessage string
	}{
		{
			name:          "CreateStillInProgress",
			driverErr:     errors.VolumeCreatingError("volume vol1 is busy: volume create job exists"),
			wantTxnKept:   true,
			assertMessage: "A create still in progress keeps its transaction for the next attempt",
		},
		{
			name:          "UnusableVolumeStillDeleting",
			driverErr:     errors.VolumeDeletingError("volume vol1 delete is still in progress"),
			wantTxnKept:   true,
			assertMessage: "A leftover volume still being deleted keeps its transaction too",
		},
		{
			name:          "PermanentFailure",
			driverErr:     errors.New("aggregate is full"),
			assertMessage: "A permanent failure rolls the transaction back",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orchestrator := newTestTridentOrchestrator(t, persistentstore.NewInMemoryClient())

			volumeConfig := tu.GenerateVolumeConfig("vol1", 1, "slow", config.File)
			txn := &storage.VolumeTransaction{Config: volumeConfig, Op: storage.AddVolume}
			require.NoError(t, orchestrator.storeClient.AddVolumeTransaction(ctx(), txn))

			err := orchestrator.addVolumeCleanup(ctx(), test.driverErr, nil, nil, txn, volumeConfig)

			assert.Equal(t, test.driverErr, err, "addVolumeCleanup must hand back the driver's error")

			storedTxn, getErr := orchestrator.storeClient.GetVolumeTransaction(ctx(), txn)
			require.NoError(t, getErr)
			assert.Equal(t, test.wantTxnKept, storedTxn != nil, test.assertMessage)
		})
	}
}

// TestBootstrapBackendRetryAfterInitialFailure exercises bootstrapBackends' addBackend-then-retry
// path (see orchestrator_core.go), which previously had no test coverage. An invalid pool "size"
// default makes fake driver Initialize() fail deterministically in validate() on every attempt
// (unlike e.g. a bad Volumes entry, this field round-trips through backend persistence), so this
// locks in the structural behavior: a backend that fails to initialize during bootstrap is
// retried and still ends up tracked in Failed state rather than silently dropped.
func TestBootstrapBackendRetryAfterInitialFailure(t *testing.T) {
	const (
		backendName = "retryFailBackend"
		backendUUID = "retry-fail-backend-uuid"
	)

	badDefaults := drivers.FakeStorageDriverPool{
		FakeStorageDriverConfigDefaults: drivers.FakeStorageDriverConfigDefaults{
			CommonStorageDriverConfigDefaults: drivers.CommonStorageDriverConfigDefaults{
				Size: "not-a-valid-size",
			},
		},
	}
	configJSON, err := fakedriver.NewFakeStorageDriverConfigJSONWithVirtualPools(
		backendName, config.File,
		map[string]*fake.StoragePool{
			"primary": {
				Attrs: map[string]sa.Offer{
					sa.Media: sa.NewStringOffer("hdd"),
				},
				Bytes: 100 * 1024 * 1024 * 1024,
			},
		},
		badDefaults,
		nil,
	)
	require.NoError(t, err)

	orchestrator := getOrchestrator(t, false)
	defer cleanup(t, orchestrator)

	// Seed the store directly (AddBackend's public API would reject this config outright)
	// with a Failed backend built via the same code path bootstrap uses, so the persisted
	// config reproduces the identical failure on every future bootstrap attempt.
	failedBackend, err := orchestrator.validateAndCreateBackendFromConfig(ctx(), configJSON, "", backendUUID)
	require.Error(t, err)
	require.NotNil(t, failedBackend)
	require.True(t, failedBackend.State().IsFailed())
	failedBackend.SetName(backendName)

	require.NoError(t, orchestrator.storeClient.AddBackend(ctx(), failedBackend))

	// Bootstrapping a fresh orchestrator against this persisted backend exercises the
	// addBackend-then-retry path end-to-end: both attempts fail identically, and the backend
	// must still come out registered and Failed rather than vanishing from tracking.
	newOrchestrator := getOrchestrator(t, false)

	registered, found := newOrchestrator.backends[backendUUID]
	require.True(t, found, "backend should remain tracked after a failed retry")
	assert.Equal(t, storage.Failed, registered.State())
	assert.Equal(t, backendName, registered.Name())
}

// unnamedFakeBackendConfig returns a fake backend config without a backendName, so the driver
// generates a name of its own. A failing config builds a backend that fails to initialize.
func unnamedFakeBackendConfig(t *testing.T, failing bool) string {
	t.Helper()

	pools := map[string]*fake.StoragePool{
		"primary": {
			Attrs: map[string]sa.Offer{sa.Media: sa.NewStringOffer("hdd")},
			Bytes: 100 * 1024 * 1024 * 1024,
		},
	}

	var configJSON string
	var err error
	if failing {
		badDefaults := drivers.FakeStorageDriverPool{
			FakeStorageDriverConfigDefaults: drivers.FakeStorageDriverConfigDefaults{
				CommonStorageDriverConfigDefaults: drivers.CommonStorageDriverConfigDefaults{
					Size: "not-a-valid-size",
				},
			},
		}
		configJSON, err = fakedriver.NewFakeStorageDriverConfigJSONWithVirtualPools(
			"unused", config.File, pools, badDefaults, nil)
	} else {
		configJSON, err = fakedriver.NewFakeStorageDriverConfigJSON("unused", config.File, pools, []fake.Volume{})
	}
	require.NoError(t, err)

	var configMap map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(configJSON), &configMap))
	delete(configMap, "backendName")

	unnamed, err := json.Marshal(configMap)
	require.NoError(t, err)
	return string(unnamed)
}

func TestBootstrapBackendsRestoresPersistedName(t *testing.T) {
	const (
		persistedName = "ontapsan_A"
		backendUUID   = "restore-name-backend-uuid"
	)

	tests := []struct {
		name                 string
		enableDataLIFRefresh bool
		failing              bool
		expectPersistedName  bool
	}{
		// The fake driver cannot refresh data access, so its generated name stands even with refresh enabled.
		{name: "DataLIFRefreshEnabledDriverCannotRefresh", enableDataLIFRefresh: true, expectPersistedName: false},
		{name: "DataLIFRefreshDisabled", enableDataLIFRefresh: false, expectPersistedName: false},
		// A failed backend is registered under its persisted name whether or not refresh is enabled.
		{name: "FailedBackend", enableDataLIFRefresh: true, failing: true, expectPersistedName: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := config.EnableDataLIFRefresh
			config.EnableDataLIFRefresh = tt.enableDataLIFRefresh
			defer func() { config.EnableDataLIFRefresh = original }()

			store := persistentstore.NewInMemoryClient()

			seeded, err := newTestTridentOrchestrator(t, store).validateAndCreateBackendFromConfig(
				ctx(), unnamedFakeBackendConfig(t, tt.failing), "", backendUUID)
			require.Equal(t, tt.failing, err != nil)
			require.NotNil(t, seeded)
			require.NotEqual(t, persistedName, seeded.Name(), "driver must generate a different name")
			seeded.SetName(persistedName)
			require.NoError(t, store.AddBackend(ctx(), seeded))

			o := newTestTridentOrchestrator(t, store)
			require.NoError(t, o.bootstrapBackends(ctx()))

			bootstrapped, found := o.backends[backendUUID]
			require.True(t, found)
			assert.Equal(t, tt.failing, bootstrapped.State().IsFailed())

			_, lookupErr := o.getBackendByBackendName(persistedName)
			updateErr := o.storeClient.UpdateBackend(ctx(), bootstrapped)

			if tt.expectPersistedName {
				assert.Equal(t, persistedName, bootstrapped.Name())
				assert.NoError(t, lookupErr)
				assert.NoError(t, updateErr)
			} else {
				assert.NotEqual(t, persistedName, bootstrapped.Name())
				assert.Error(t, lookupErr)
				assert.True(t, persistentstore.MatchKeyNotFoundErr(updateErr))
			}
		})
	}
}

func captureOutput(f func()) string {
	var buf bytes.Buffer
	logging.InitLogOutput(&buf)
	defer logging.InitLogOutput(io.Discard)
	f()
	return buf.String()
}

func TestBackendUpdateAndDelete(t *testing.T) {
	const (
		backendName       = "updateBackend"
		scName            = "updateBackendTest"
		newSCName         = "updateBackendTest2"
		volumeName        = "updateVolume"
		offlineVolumeName = "offlineVolume"
		backendProtocol   = config.File
	)
	// Test setup
	orchestrator := getOrchestrator(t, false)
	addBackendStorageClass(t, orchestrator, backendName, scName, backendProtocol)

	orchestrator.mutex.Lock()
	sc, ok := orchestrator.storageClasses[scName]
	if !ok {
		t.Fatal("Storage class not found in orchestrator map")
	}
	orchestrator.mutex.Unlock()

	_, err := orchestrator.AddVolume(ctx(), tu.GenerateVolumeConfig(volumeName, 50, scName, config.File))
	if err != nil {
		t.Fatal("Unable to create volume: ", err)
	}

	orchestrator.mutex.Lock()
	volume, ok := orchestrator.volumes[volumeName]
	if !ok {
		t.Fatalf("Volume %s not tracked by the orchestrator!", volumeName)
	}
	logging.Log().WithFields(
		logging.LogFields{
			"volume.BackendUUID": volume.BackendUUID,
			"volume.Config.Name": volume.Config.Name,
			"volume.Config":      volume.Config,
		},
	).Debug("Found volume.")
	startingBackend, err := orchestrator.getBackendByBackendName(backendName)
	if startingBackend == nil || err != nil {
		t.Fatalf("Backend %s not stored in orchestrator", backendName)
	}
	if _, ok = startingBackend.Volumes().Load(volumeName); !ok {
		t.Fatalf("Volume %s not tracked by the backend %s!", volumeName, backendName)
	}
	orchestrator.mutex.Unlock()

	// Test updates that should succeed
	previousBackends := make([]storage.Backend, 1)
	previousBackends[0] = startingBackend
	for _, c := range []struct {
		name  string
		pools map[string]*fake.StoragePool
	}{
		{
			name: "New pool",
			pools: map[string]*fake.StoragePool{
				"primary": {
					Attrs: map[string]sa.Offer{
						sa.Media:            sa.NewStringOffer("hdd"),
						sa.ProvisioningType: sa.NewStringOffer("thick", "thin"),
						sa.TestingAttribute: sa.NewBoolOffer(true),
					},
					Bytes: 100 * 1024 * 1024 * 1024,
				},
				"secondary": {
					Attrs: map[string]sa.Offer{
						sa.Media:            sa.NewStringOffer("ssd"),
						sa.ProvisioningType: sa.NewStringOffer("thick", "thin"),
						sa.TestingAttribute: sa.NewBoolOffer(true),
					},
					Bytes: 100 * 1024 * 1024 * 1024,
				},
			},
		},
		{
			name: "Removed pool",
			pools: map[string]*fake.StoragePool{
				"primary": {
					Attrs: map[string]sa.Offer{
						sa.Media:            sa.NewStringOffer("hdd"),
						sa.ProvisioningType: sa.NewStringOffer("thick", "thin"),
						sa.TestingAttribute: sa.NewBoolOffer(true),
					},
					Bytes: 100 * 1024 * 1024 * 1024,
				},
			},
		},
		{
			name: "Expanded offer",
			pools: map[string]*fake.StoragePool{
				"primary": {
					Attrs: map[string]sa.Offer{
						sa.Media:            sa.NewStringOffer("ssd", "hdd"),
						sa.ProvisioningType: sa.NewStringOffer("thick", "thin"),
						sa.TestingAttribute: sa.NewBoolOffer(true),
					},
					Bytes: 100 * 1024 * 1024 * 1024,
				},
			},
		},
	} {
		// Make sure we're starting with an active backend
		previousBackend, err := orchestrator.getBackendByBackendName(backendName)
		if previousBackend == nil || err != nil {
			t.Fatalf("Backend %s not stored in orchestrator", backendName)
		}
		if !previousBackend.Driver().Initialized() {
			t.Errorf("Backend %s is not initialized", backendName)
		}

		var volumes []fake.Volume
		newConfigJSON, err := fakedriver.NewFakeStorageDriverConfigJSON(
			backendName,
			config.File, c.pools, volumes,
		)
		if err != nil {
			t.Errorf("%s: unable to generate new backend config: %v", c.name, err)
			continue
		}

		_, err = orchestrator.UpdateBackend(ctx(), backendName, newConfigJSON, "")
		if err != nil {
			t.Errorf("%s: unable to update backend with a nonconflicting change: %v", c.name, err)
			continue
		}

		orchestrator.mutex.Lock()
		newBackend, err := orchestrator.getBackendByBackendName(backendName)
		if newBackend == nil || err != nil {
			t.Fatalf("Backend %s not stored in orchestrator", backendName)
		}
		if previousBackend.Driver().Initialized() {
			t.Errorf("Previous backend %s still initialized", backendName)
		}
		if !newBackend.Driver().Initialized() {
			t.Errorf("Updated backend %s is not initialized.", backendName)
		}
		pools := sc.GetStoragePoolsForProtocol(ctx(), config.File, config.ReadWriteMany)
		foundNewBackend := false
		for _, pool := range pools {
			for i, b := range previousBackends {
				if pool.Backend() == b {
					t.Errorf(
						"%s: backend %d not cleared from storage class",
						c.name, i+1,
					)
				}
				if pool.Backend() == newBackend {
					foundNewBackend = true
				}
			}
		}
		if !foundNewBackend {
			t.Errorf("%s: Storage class does not point to new backend.", c.name)
		}
		p, ok := newBackend.StoragePools().Load("primary")
		if !ok {
			t.Errorf("%s: storage pool for volume not found", c.name)
			continue
		}
		matchingPool := p.(storage.Pool)
		if len(matchingPool.StorageClasses()) != 1 {
			t.Errorf("%s: unexpected number of storage classes for main storage pool: %d", c.name,
				len(matchingPool.StorageClasses()))
		}
		volumeBackend, err := orchestrator.getBackendByBackendUUID(volume.BackendUUID)
		if volumeBackend == nil || err != nil {
			for backendUUID, backend := range orchestrator.backends {
				logging.Log().WithFields(
					logging.LogFields{
						"volume.BackendUUID":  volume.BackendUUID,
						"backend":             backend,
						"backend.BackendUUID": backend.BackendUUID(),
						"uuid":                backendUUID,
					},
				).Debug("Found backend.")
			}
			t.Fatalf("Backend %s not stored in orchestrator, err: %v", volume.BackendUUID, err)
		}
		if volumeBackend != newBackend {
			t.Errorf("%s: volume backend does not point to the new backend", c.name)
		}
		if volume.Pool != matchingPool.Name() {
			t.Errorf("%s: volume does not point to the right storage pool.", c.name)
		}
		persistentBackend, err := orchestrator.storeClient.GetBackend(ctx(), backendName)
		if err != nil {
			t.Error("Unable to retrieve backend from store client: ", err)
		} else if !cmp.Equal(newBackend.ConstructPersistent(ctx()), persistentBackend) {
			if diff := cmp.Diff(newBackend.ConstructPersistent(ctx()), persistentBackend); diff != "" {
				t.Errorf("Failure for %v; mismatch (-want +got):\n%s", c.name, diff)
			}
			t.Errorf("Backend not correctly updated in persistent store.")
		}
		previousBackends = append(previousBackends, newBackend)
		orchestrator.mutex.Unlock()
	}

	backend := previousBackends[len(previousBackends)-1]
	pool := volume.Pool

	// Test backend offlining.
	err = orchestrator.DeleteBackend(ctx(), backendName)
	if err != nil {
		t.Fatalf("Unable to delete backend: %v", err)
	}
	if !backend.Driver().Initialized() {
		t.Errorf("Deleted backend with volumes %s is not initialized.", backendName)
	}
	_, err = orchestrator.AddVolume(ctx(), tu.GenerateVolumeConfig(offlineVolumeName, 50, scName, config.File))
	if err == nil {
		t.Error("Created volume volume on offline backend.")
	}
	orchestrator.mutex.Lock()
	pools := sc.GetStoragePoolsForProtocol(ctx(), config.File, config.ReadWriteOnce)
	if len(pools) == 1 {
		t.Error("Offline backend not removed from storage pool in storage class.")
	}
	foundBackend, err := orchestrator.getBackendByBackendUUID(volume.BackendUUID)
	if err != nil {
		t.Errorf("Couldn't find backend: %v", err)
	}
	if foundBackend != backend {
		t.Error("Backend changed for volume after offlining.")
	}
	if volume.Pool != pool {
		t.Error("Storage pool changed for volume after backend offlined.")
	}
	persistentBackend, err := orchestrator.storeClient.GetBackend(ctx(), backendName)
	if err != nil {
		t.Errorf("Unable to retrieve backend from store client after offlining: %v", err)
	} else if persistentBackend.State.IsOnline() {
		t.Error("Online not set to true in the backend.")
	}
	orchestrator.mutex.Unlock()

	// Ensure that new storage classes do not get the offline backend assigned
	// to them.
	newSCExternal, err := orchestrator.AddStorageClass(
		ctx(), &storageclass.Config{
			Name: newSCName,
			Attributes: map[string]sa.Request{
				sa.Media:            sa.NewStringRequest("hdd"),
				sa.TestingAttribute: sa.NewBoolRequest(true),
			},
		},
	)
	if err != nil {
		t.Fatal("Unable to add new storage class after offlining: ", err)
	}
	if _, ok = newSCExternal.StoragePools[backendName]; ok {
		t.Error("Offline backend added to new storage class.")
	}

	// Test that online gets set properly after bootstrapping.
	newOrchestrator := getOrchestrator(t, false)
	// We need to lock the orchestrator mutex here because we call
	// ConstructExternal on the original backend in the else if clause.
	orchestrator.mutex.Lock()
	if bootstrappedBackend, _ := newOrchestrator.GetBackend(ctx(), backendName); bootstrappedBackend == nil {
		t.Error("Unable to find backend after bootstrapping.")
	} else if !reflect.DeepEqual(bootstrappedBackend, backend.ConstructExternal(ctx())) {
		diffExternalBackends(t, backend.ConstructExternal(ctx()), bootstrappedBackend)
	}

	orchestrator.mutex.Unlock()

	newOrchestrator.mutex.Lock()
	for _, name := range []string{scName, newSCName} {
		newSC, ok := newOrchestrator.storageClasses[name]
		if !ok {
			t.Fatalf(
				"Unable to find storage class %s after bootstrapping.",
				name,
			)
		}
		pools = newSC.GetStoragePoolsForProtocol(ctx(), config.File, config.ReadOnlyMany)
		if len(pools) == 1 {
			t.Errorf(
				"Offline backend readded to storage class %s after "+
					"bootstrapping.", name,
			)
		}
	}
	newOrchestrator.mutex.Unlock()

	// Test that deleting the volume causes the backend to be deleted.
	err = orchestrator.DeleteVolume(ctx(), volumeName)
	if err != nil {
		t.Fatal("Unable to delete volume for offline backend: ", err)
	}
	if backend.Driver().Initialized() {
		t.Errorf("Deleted backend %s is still initialized.", backendName)
	}
	persistentBackend, err = orchestrator.storeClient.GetBackend(ctx(), backendName)
	if err == nil {
		t.Error(
			"Backend remained on store client after deleting the last " +
				"volume present.",
		)
	}
	orchestrator.mutex.Lock()

	missingBackend, _ := orchestrator.getBackendByBackendName(backendName)
	if missingBackend != nil {
		t.Error("Empty offlined backend not removed from memory.")
	}
	orchestrator.mutex.Unlock()
	cleanup(t, orchestrator)
}

func backendPasswordsInLogsHelper(t *testing.T, debugTraceFlags map[string]bool) {
	level := logging.GetLogLevel()
	_ = logging.SetDefaultLogLevel("debug")
	defer func() { _ = logging.SetDefaultLogLevel(level) }()

	backendName := "passwordBackend"
	backendProtocol := config.File

	orchestrator := getOrchestrator(t, false)

	fakeConfig, err := fakedriver.NewFakeStorageDriverConfigJSONWithDebugTraceFlags(
		backendName, backendProtocol,
		debugTraceFlags, "prefix1_",
	)
	if err != nil {
		t.Fatalf("Unable to generate config JSON for %s: %v", backendName, err)
	}

	_, err = orchestrator.AddBackend(ctx(), fakeConfig, "")
	if err != nil {
		t.Errorf("Unable to add backend %s: %v", backendName, err)
	}

	newConfigJSON, err := fakedriver.NewFakeStorageDriverConfigJSONWithDebugTraceFlags(
		backendName, backendProtocol,
		debugTraceFlags, "prefix2_",
	)
	if err != nil {
		t.Errorf("%s: unable to generate new backend config: %v", backendName, err)
	}

	output := captureOutput(
		func() {
			_, err = orchestrator.UpdateBackend(ctx(), backendName, newConfigJSON, "")
		},
	)

	if err != nil {
		t.Errorf("%s: unable to update backend with a nonconflicting change: %v", backendName, err)
	}

	assert.Contains(t, output, "configJSON")
	outputArr := strings.Split(output, "configJSON")
	outputArr = strings.Split(outputArr[1], "=\"")
	outputArr = strings.Split(outputArr[1], "\"")

	assert.Equal(t, outputArr[0], "<suppressed>")
	cleanup(t, orchestrator)
}

func TestBackendPasswordsInLogs(t *testing.T) {
	backendPasswordsInLogsHelper(t, nil)
	backendPasswordsInLogsHelper(t, map[string]bool{"method": true})
}

func TestEmptyBackendDeletion(t *testing.T) {
	const (
		backendName     = "emptyBackend"
		backendProtocol = config.File
	)

	orchestrator := getOrchestrator(t, false)
	// Note that we don't care about the storage class here, but it's easier
	// to reuse functionality.
	addBackendStorageClass(t, orchestrator, backendName, "none", backendProtocol)
	backend, errLookup := orchestrator.getBackendByBackendName(backendName)
	if backend == nil || errLookup != nil {
		t.Fatalf("Backend %s not stored in orchestrator", backendName)
	}

	err := orchestrator.DeleteBackend(ctx(), backendName)
	if err != nil {
		t.Fatalf("Unable to delete backend: %v", err)
	}
	if backend.Driver().Initialized() {
		t.Errorf("Deleted backend %s is still initialized.", backendName)
	}
	_, err = orchestrator.storeClient.GetBackend(ctx(), backendName)
	if err == nil {
		t.Error("Empty backend remained on store client after offlining")
	}
	orchestrator.mutex.Lock()
	missingBackend, _ := orchestrator.getBackendByBackendName(backendName)
	if missingBackend != nil {
		t.Error("Empty offlined backend not removed from memory.")
	}
	orchestrator.mutex.Unlock()
	cleanup(t, orchestrator)
}

func TestBootstrapSnapshotMissingVolume(t *testing.T) {
	const (
		offlineBackendName = "snapNoVolBackend"
		scName             = "snapNoVolSC"
		volumeName         = "snapNoVolVolume"
		snapName           = "snapNoVolSnapshot"
		backendProtocol    = config.File
	)

	orchestrator := getOrchestrator(t, false)
	defer cleanup(t, orchestrator)
	addBackendStorageClass(t, orchestrator, offlineBackendName, scName, backendProtocol)
	_, err := orchestrator.AddVolume(
		ctx(), tu.GenerateVolumeConfig(
			volumeName, 50,
			scName, config.File,
		),
	)
	if err != nil {
		t.Fatal("Unable to create volume: ", err)
	}

	// For the full test, we create everything and recreate the AddSnapshot transaction.
	snapshotConfig := generateSnapshotConfig(snapName, volumeName, volumeName)
	if _, err := orchestrator.CreateSnapshot(ctx(), snapshotConfig); err != nil {
		t.Fatal("Unable to add snapshot: ", err)
	}

	// Simulate deleting the existing volume without going through Trident then bootstrapping
	vol, ok := orchestrator.volumes[volumeName]
	if !ok {
		t.Fatalf("Unable to find volume %s in backend.", volumeName)
	}
	orchestrator.mutex.Lock()
	err = orchestrator.storeClient.DeleteVolume(ctx(), vol)
	if err != nil {
		t.Fatalf("Unable to delete volume from store: %v", err)
	}
	orchestrator.mutex.Unlock()

	newOrchestrator := getOrchestrator(t, false)
	bootstrappedSnapshot, err := newOrchestrator.GetSnapshot(ctx(), snapshotConfig.VolumeName, snapshotConfig.Name)
	if err != nil {
		t.Fatalf("error getting snapshot: %v", err)
	}
	if bootstrappedSnapshot == nil {
		t.Error("Volume not found during bootstrap.")
	}
	if !bootstrappedSnapshot.State.IsMissingVolume() {
		t.Error("Unexpected snapshot state.")
	}
	// Delete volume in missing_volume state
	err = newOrchestrator.DeleteSnapshot(ctx(), volumeName, snapName)
	if err != nil {
		t.Error("could not delete snapshot with missing volume")
	}
}

func TestBootstrapSnapshotMissingBackend(t *testing.T) {
	const (
		offlineBackendName = "snapNoBackBackend"
		scName             = "snapNoBackSC"
		volumeName         = "snapNoBackVolume"
		snapName           = "snapNoBackSnapshot"
		backendProtocol    = config.File
	)

	orchestrator := getOrchestrator(t, false)
	defer cleanup(t, orchestrator)
	addBackendStorageClass(t, orchestrator, offlineBackendName, scName, backendProtocol)
	_, err := orchestrator.AddVolume(
		ctx(), tu.GenerateVolumeConfig(
			volumeName, 50,
			scName, config.File,
		),
	)
	if err != nil {
		t.Fatal("Unable to create volume: ", err)
	}

	// For the full test, we create everything and recreate the AddSnapshot transaction.
	snapshotConfig := generateSnapshotConfig(snapName, volumeName, volumeName)
	if _, err := orchestrator.CreateSnapshot(ctx(), snapshotConfig); err != nil {
		t.Fatal("Unable to add snapshot: ", err)
	}

	// Simulate deleting the existing backend without going through Trident then bootstrapping
	backend, err := orchestrator.getBackendByBackendName(offlineBackendName)
	if err != nil {
		t.Fatalf("Unable to get backend from store: %v", err)
	}
	orchestrator.mutex.Lock()
	err = orchestrator.storeClient.DeleteBackend(ctx(), backend)
	if err != nil {
		t.Fatalf("Unable to delete volume from store: %v", err)
	}
	orchestrator.mutex.Unlock()

	newOrchestrator := getOrchestrator(t, false)
	bootstrappedSnapshot, err := newOrchestrator.GetSnapshot(ctx(), snapshotConfig.VolumeName, snapshotConfig.Name)
	if err != nil {
		t.Fatalf("error getting snapshot: %v", err)
	}
	if bootstrappedSnapshot == nil {
		t.Error("Volume not found during bootstrap.")
	}
	if !bootstrappedSnapshot.State.IsMissingBackend() {
		t.Error("Unexpected snapshot state.")
	}
	// Delete snapshot in missing_backend state
	err = newOrchestrator.DeleteSnapshot(ctx(), volumeName, snapName)
	if err != nil {
		t.Error("could not delete snapshot with missing backend")
	}
}

func TestBootstrapVolumeMissingBackend(t *testing.T) {
	const (
		offlineBackendName = "bootstrapVolBackend"
		scName             = "bootstrapVolSC"
		volumeName         = "bootstrapVolVolume"
		backendProtocol    = config.File
	)

	orchestrator := getOrchestrator(t, false)
	defer cleanup(t, orchestrator)
	addBackendStorageClass(t, orchestrator, offlineBackendName, scName, backendProtocol)
	_, err := orchestrator.AddVolume(
		ctx(), tu.GenerateVolumeConfig(
			volumeName, 50,
			scName, config.File,
		),
	)
	if err != nil {
		t.Fatal("Unable to create volume: ", err)
	}

	// Simulate deleting the existing backend without going through Trident then bootstrapping
	backend, err := orchestrator.getBackendByBackendName(offlineBackendName)
	if err != nil {
		t.Fatalf("Unable to get backend from store: %v", err)
	}
	orchestrator.mutex.Lock()
	err = orchestrator.storeClient.DeleteBackend(ctx(), backend)
	if err != nil {
		t.Fatalf("Unable to delete volume from store: %v", err)
	}
	orchestrator.mutex.Unlock()

	newOrchestrator := getOrchestrator(t, false)
	bootstrappedVolume, err := newOrchestrator.GetVolume(ctx(), volumeName)
	if err != nil {
		t.Fatalf("error getting volume: %v", err)
	}
	if bootstrappedVolume == nil {
		t.Error("volume not found during bootstrap")
	}
	if !bootstrappedVolume.State.IsMissingBackend() {
		t.Error("unexpected volume state")
	}

	// Delete volume in missing_backend state
	err = newOrchestrator.DeleteVolume(ctx(), volumeName)
	if err != nil {
		t.Error("could not delete volume with missing backend")
	}
}

func TestBackendCleanup(t *testing.T) {
	const (
		offlineBackendName = "cleanupBackend"
		onlineBackendName  = "onlineBackend"
		scName             = "cleanupBackendTest"
		volumeName         = "cleanupVolume"
		backendProtocol    = config.File
	)

	orchestrator := getOrchestrator(t, false)
	addBackendStorageClass(t, orchestrator, offlineBackendName, scName, backendProtocol)
	_, err := orchestrator.AddVolume(
		ctx(), tu.GenerateVolumeConfig(
			volumeName, 50,
			scName, config.File,
		),
	)
	if err != nil {
		t.Fatal("Unable to create volume: ", err)
	}

	// This needs to go after the volume addition to ensure that the volume
	// ends up on the backend to be offlined.
	addBackend(t, orchestrator, onlineBackendName, backendProtocol)

	err = orchestrator.DeleteBackend(ctx(), offlineBackendName)
	if err != nil {
		t.Fatalf("Unable to delete backend %s: %v", offlineBackendName, err)
	}
	// Simulate deleting the existing volume and then bootstrapping
	orchestrator.mutex.Lock()
	vol, ok := orchestrator.volumes[volumeName]
	if !ok {
		t.Fatalf("Unable to find volume %s in backend.", volumeName)
	}
	err = orchestrator.storeClient.DeleteVolume(ctx(), vol)
	if err != nil {
		t.Fatalf("Unable to delete volume from store: %v", err)
	}
	orchestrator.mutex.Unlock()

	newOrchestrator := getOrchestrator(t, false)
	if bootstrappedBackend, _ := newOrchestrator.GetBackend(ctx(), offlineBackendName); bootstrappedBackend != nil {
		t.Error("Empty offline backend not deleted during bootstrap.")
	}
	if bootstrappedBackend, _ := newOrchestrator.GetBackend(ctx(), onlineBackendName); bootstrappedBackend == nil {
		t.Error("Empty online backend deleted during bootstrap.")
	}
}

func TestAddBackend_SetsConcurrentFlag(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	o := getOrchestrator(t, false)
	defer cleanup(t, o)

	// Create a simple fake backend config
	configJSON := `{
		"version": 1,
		"storageDriverName": "fake",
		"storagePrefix": "test_"
	}`

	backendExternal, err := o.AddBackend(context.Background(), configJSON, "")
	assert.NoError(t, err)
	assert.NotNil(t, backendExternal)

	// Verify the backend was added
	backend, found := o.backends[backendExternal.BackendUUID]
	assert.True(t, found)
	assert.NotNil(t, backend)

	// Verify the Flags map contains the concurrent flag set to "false"
	driver := backend.Driver()
	commonConfig := driver.GetCommonConfig(context.Background())
	assert.NotNil(t, commonConfig.Flags)
	assert.Equal(t, "false", commonConfig.Flags["concurrent"])
}

func TestLoadBackend(t *testing.T) {
	const (
		backendName = "load-backend-test"
	)
	// volumes must be nil in order to satisfy reflect.DeepEqual comparison. It isn't recommended to compare slices with deepEqual
	var volumes []fake.Volume
	orchestrator := getOrchestrator(t, false)
	configJSON, err := fakedriver.NewFakeStorageDriverConfigJSON(
		backendName,
		config.File,
		map[string]*fake.StoragePool{
			"primary": {
				Attrs: map[string]sa.Offer{
					sa.Media:            sa.NewStringOffer("hdd"),
					sa.ProvisioningType: sa.NewStringOffer("thick", "thin"),
					sa.TestingAttribute: sa.NewBoolOffer(true),
				},
				Bytes: 100 * 1024 * 1024 * 1024,
			},
		},
		volumes,
	)
	originalBackend, err := orchestrator.AddBackend(ctx(), configJSON, "")
	if err != nil {
		t.Fatal("Unable to initially add backend: ", err)
	}
	persistentBackend, err := orchestrator.storeClient.GetBackend(ctx(), backendName)
	if err != nil {
		t.Fatal("Unable to retrieve backend from store client: ", err)
	}
	// Note that this will register as an update, but it should be close enough
	newConfig, err := persistentBackend.MarshalConfig()
	if err != nil {
		t.Fatal("Unable to marshal config from stored backend: ", err)
	}
	newBackend, err := orchestrator.AddBackend(ctx(), newConfig, "")
	if err != nil {
		t.Error("Unable to update backend from config: ", err)
	} else if !reflect.DeepEqual(newBackend, originalBackend) {
		t.Error("Newly loaded backend differs.")
	}

	newOrchestrator := getOrchestrator(t, false)
	if bootstrappedBackend, _ := newOrchestrator.GetBackend(ctx(), backendName); bootstrappedBackend == nil {
		t.Error("Unable to find backend after bootstrapping.")
	} else if !reflect.DeepEqual(bootstrappedBackend, originalBackend) {
		t.Errorf("External backends differ.")
		diffExternalBackends(t, originalBackend, bootstrappedBackend)
	}
	cleanup(t, orchestrator)
}

func prepRecoveryTest(
	t *testing.T, orchestrator *TridentOrchestrator, backendName, scName string,
) {
	configJSON, err := fakedriver.NewFakeStorageDriverConfigJSON(
		backendName,
		config.File,
		map[string]*fake.StoragePool{
			"primary": {
				Attrs: map[string]sa.Offer{
					sa.Media:            sa.NewStringOffer("hdd"),
					sa.ProvisioningType: sa.NewStringOffer("thick", "thin"),
					sa.RecoveryTest:     sa.NewBoolOffer(true),
				},
				Bytes: 100 * 1024 * 1024 * 1024,
			},
		},
		[]fake.Volume{},
	)
	_, err = orchestrator.AddBackend(ctx(), configJSON, "")
	if err != nil {
		t.Fatal("Unable to initialize backend: ", err)
	}
	_, err = orchestrator.AddStorageClass(
		ctx(), &storageclass.Config{
			Name: scName,
			Attributes: map[string]sa.Request{
				sa.Media:            sa.NewStringRequest("hdd"),
				sa.ProvisioningType: sa.NewStringRequest("thick"),
				sa.RecoveryTest:     sa.NewBoolRequest(true),
			},
		},
	)
	if err != nil {
		t.Fatal("Unable to add storage class: ", err)
	}
}

func runRecoveryTests(
	t *testing.T,
	orchestrator *TridentOrchestrator,
	backendName string,
	op storage.VolumeOperation,
	testCases []recoveryTest,
) {
	for _, c := range testCases {
		// Manipulate the persistent store directly, since it's
		// easier to store the results of a partially completed volume addition
		// than to actually inject a failure.
		volTxn := &storage.VolumeTransaction{
			Config: c.volumeConfig,
			Op:     op,
		}
		err := orchestrator.storeClient.AddVolumeTransaction(ctx(), volTxn)
		if err != nil {
			t.Fatalf("%s: Unable to create volume transaction: %v", c.name, err)
		}
		newOrchestrator := getOrchestrator(t, false)
		newOrchestrator.mutex.Lock()
		if _, ok := newOrchestrator.volumes[c.volumeConfig.Name]; ok {
			t.Errorf("%s: volume still present in orchestrator.", c.name)
			// Note: assume that if the volume's still present in the
			// top-level map, it's present everywhere else and that, if it's
			// absent there, it's absent everywhere else in memory
		}
		backend, err := newOrchestrator.getBackendByBackendName(backendName)
		if backend == nil || err != nil {
			t.Fatalf("%s: Backend not found after bootstrapping.", c.name)
		}
		f, ok := backend.Driver().(*fakedriver.StorageDriver)
		if !ok {
			t.Fatalf("%e", errors.TypeAssertionError("backend.Driver().(*fakedriver.StorageDriver)"))
		}
		// Destroy should be always called on the backend
		if _, ok := f.DestroyedVolumes[f.GetInternalVolumeName(ctx(), c.volumeConfig, nil)]; !ok && c.expectDestroy {
			t.Errorf("%s: Destroy not called on volume.", c.name)
		}
		_, err = newOrchestrator.storeClient.GetVolume(ctx(), c.volumeConfig.Name)
		if err != nil {
			if !persistentstore.MatchKeyNotFoundErr(err) {
				t.Errorf("%s: unable to communicate with backing store: %v", c.name, err)
			}
		} else {
			t.Errorf("%s: Found VolumeConfig still stored in store.", c.name)
		}
		if txns, err := newOrchestrator.storeClient.GetVolumeTransactions(ctx()); err != nil {
			t.Errorf("%s: Unable to retrieve transactions from backing store: %v", c.name, err)
		} else if len(txns) > 0 {
			t.Errorf("%s: Transaction not cleared from the backing store", c.name)
		}
		newOrchestrator.mutex.Unlock()
	}
}

func TestAddVolumeRecovery(t *testing.T) {
	const (
		backendName      = "addRecoveryBackend"
		scName           = "addRecoveryBackendSC"
		fullVolumeName   = "addRecoveryVolumeFull"
		txOnlyVolumeName = "addRecoveryVolumeTxOnly"
	)
	orchestrator := getOrchestrator(t, false)
	prepRecoveryTest(t, orchestrator, backendName, scName)
	// It's easier to add the volume and then reinject the transaction begin
	// afterwards
	fullVolumeConfig := tu.GenerateVolumeConfig(fullVolumeName, 50, scName, config.File)
	_, err := orchestrator.AddVolume(ctx(), fullVolumeConfig)
	if err != nil {
		t.Fatal("Unable to add volume: ", err)
	}
	txOnlyVolumeConfig := tu.GenerateVolumeConfig(txOnlyVolumeName, 50, scName, config.File)
	// BEGIN actual test
	runRecoveryTests(
		t, orchestrator, backendName, storage.AddVolume,
		[]recoveryTest{
			{name: "full", volumeConfig: fullVolumeConfig, expectDestroy: true},
			{name: "txOnly", volumeConfig: txOnlyVolumeConfig, expectDestroy: true},
		},
	)
	cleanup(t, orchestrator)
}

func TestAddVolumeWithTMRNonONTAPNAS(t *testing.T) {
	// Add a single backend of fake
	// create volume with relationship attribute added
	// witness failure
	const (
		backendName    = "addRecoveryBackend"
		scName         = "addRecoveryBackendSC"
		fullVolumeName = "addRecoveryVolumeFull"
	)
	orchestrator := getOrchestrator(t, false)
	prepRecoveryTest(t, orchestrator, backendName, scName)
	// It's easier to add the volume and then reinject the transaction begin
	// afterwards
	fullVolumeConfig := tu.GenerateVolumeConfig(
		fullVolumeName, 50, scName,
		config.File,
	)
	fullVolumeConfig.PeerVolumeHandle = "fakesvm:fakevolume"
	fullVolumeConfig.IsMirrorDestination = true
	_, err := orchestrator.AddVolume(ctx(), fullVolumeConfig)
	if err == nil || !strings.Contains(err.Error(), "no suitable") {
		t.Fatal("Unexpected failure")
	}
	cleanup(t, orchestrator)
}

func TestDeleteVolumeRecovery(t *testing.T) {
	const (
		backendName      = "deleteRecoveryBackend"
		scName           = "deleteRecoveryBackendSC"
		fullVolumeName   = "deleteRecoveryVolumeFull"
		txOnlyVolumeName = "deleteRecoveryVolumeTxOnly"
	)
	orchestrator := getOrchestrator(t, false)
	prepRecoveryTest(t, orchestrator, backendName, scName)

	// For the full test, we delete everything but the ending transaction.
	fullVolumeConfig := tu.GenerateVolumeConfig(fullVolumeName, 50, scName, config.File)
	if _, err := orchestrator.AddVolume(ctx(), fullVolumeConfig); err != nil {
		t.Fatal("Unable to add volume: ", err)
	}
	if err := orchestrator.DeleteVolume(ctx(), fullVolumeName); err != nil {
		t.Fatal("Unable to remove full volume: ", err)
	}

	txOnlyVolumeConfig := tu.GenerateVolumeConfig(txOnlyVolumeName, 50, scName, config.File)
	if _, err := orchestrator.AddVolume(ctx(), txOnlyVolumeConfig); err != nil {
		t.Fatal("Unable to add tx only volume: ", err)
	}

	// BEGIN actual test
	runRecoveryTests(
		t, orchestrator, backendName,
		storage.DeleteVolume, []recoveryTest{
			{name: "full", volumeConfig: fullVolumeConfig, expectDestroy: false},
			{name: "txOnly", volumeConfig: txOnlyVolumeConfig, expectDestroy: true},
		},
	)
	cleanup(t, orchestrator)
}

func generateSnapshotConfig(
	name, volumeName, volumeInternalName string,
) *storage.SnapshotConfig {
	return &storage.SnapshotConfig{
		Version:            config.OrchestratorAPIVersion,
		Name:               name,
		VolumeName:         volumeName,
		VolumeInternalName: volumeInternalName,
	}
}

func runSnapshotRecoveryTests(
	t *testing.T,
	orchestrator *TridentOrchestrator,
	backendName string,
	op storage.VolumeOperation,
	testCases []recoveryTest,
) {
	for _, c := range testCases {
		// Manipulate the persistent store directly, since it's
		// easier to store the results of a partially completed snapshot addition
		// than to actually inject a failure.
		volTxn := &storage.VolumeTransaction{
			Config:         c.volumeConfig,
			SnapshotConfig: c.snapshotConfig,
			Op:             op,
		}
		if err := orchestrator.storeClient.AddVolumeTransaction(ctx(), volTxn); err != nil {
			t.Fatalf("%s: Unable to create volume transaction: %v", c.name, err)
		}
		newOrchestrator := getOrchestrator(t, false)
		newOrchestrator.mutex.Lock()
		if _, ok := newOrchestrator.snapshots[c.snapshotConfig.ID()]; ok {
			t.Errorf("%s: snapshot still present in orchestrator.", c.name)
			// Note: assume that if the snapshot's still present in the
			// top-level map, it's present everywhere else and that, if it's
			// absent there, it's absent everywhere else in memory
		}
		backend, err := newOrchestrator.getBackendByBackendName(backendName)
		if err != nil {
			t.Fatalf("%s: Backend not found after bootstrapping.", c.name)
		}
		f, ok := backend.Driver().(*fakedriver.StorageDriver)
		if !ok {
			t.Fatalf("%e", errors.TypeAssertionError("backend.Driver().(*fakedriver.StorageDriver)"))
		}

		_, ok = f.DestroyedSnapshots[c.snapshotConfig.ID()]
		if !ok && c.expectDestroy {
			t.Errorf("%s: Destroy not called on snapshot.", c.name)
		} else if ok && !c.expectDestroy {
			t.Errorf("%s: Destroy should not have been called on snapshot.", c.name)
		}

		_, err = newOrchestrator.storeClient.GetSnapshot(ctx(), c.snapshotConfig.VolumeName, c.snapshotConfig.Name)
		if err != nil {
			if !persistentstore.MatchKeyNotFoundErr(err) {
				t.Errorf("%s: unable to communicate with backing store: %v", c.name, err)
			}
		} else {
			t.Errorf("%s: Found SnapshotConfig still stored in store.", c.name)
		}
		if txns, err := newOrchestrator.storeClient.GetVolumeTransactions(ctx()); err != nil {
			t.Errorf("%s: Unable to retrieve transactions from backing store: %v", c.name, err)
		} else if len(txns) > 0 {
			t.Errorf("%s: Transaction not cleared from the backing store", c.name)
		}
		newOrchestrator.mutex.Unlock()
	}
}

func TestAddSnapshotRecovery(t *testing.T) {
	const (
		backendName        = "addSnapshotRecoveryBackend"
		scName             = "addSnapshotRecoveryBackendSC"
		volumeName         = "addSnapshotRecoveryVolume"
		fullSnapshotName   = "addSnapshotRecoverySnapshotFull"
		txOnlySnapshotName = "addSnapshotRecoverySnapshotTxOnly"
	)
	orchestrator := getOrchestrator(t, false)
	prepRecoveryTest(t, orchestrator, backendName, scName)

	// It's easier to add the volume/snapshot and then reinject the transaction again afterwards.
	volumeConfig := tu.GenerateVolumeConfig(volumeName, 50, scName, config.File)
	if _, err := orchestrator.AddVolume(ctx(), volumeConfig); err != nil {
		t.Fatal("Unable to add volume: ", err)
	}

	// For the full test, we create everything and recreate the AddSnapshot transaction.
	fullSnapshotConfig := generateSnapshotConfig(fullSnapshotName, volumeName, volumeName)
	if _, err := orchestrator.CreateSnapshot(ctx(), fullSnapshotConfig); err != nil {
		t.Fatal("Unable to add snapshot: ", err)
	}

	// For the partial test, we add only the AddSnapshot transaction.
	txOnlySnapshotConfig := generateSnapshotConfig(txOnlySnapshotName, volumeName, volumeName)

	// BEGIN actual test.  Note that the delete idempotency is handled at the backend layer
	// (above the driver), so if the snapshot doesn't exist after bootstrapping, the driver
	// will not be called to delete the snapshot.
	runSnapshotRecoveryTests(
		t, orchestrator, backendName, storage.AddSnapshot,
		[]recoveryTest{
			{name: "full", volumeConfig: volumeConfig, snapshotConfig: fullSnapshotConfig, expectDestroy: true},
			{name: "txOnly", volumeConfig: volumeConfig, snapshotConfig: txOnlySnapshotConfig, expectDestroy: false},
		},
	)
	cleanup(t, orchestrator)
}

func TestDeleteSnapshotRecovery(t *testing.T) {
	const (
		backendName        = "deleteSnapshotRecoveryBackend"
		scName             = "deleteSnapshotRecoveryBackendSC"
		volumeName         = "deleteSnapshotRecoveryVolume"
		fullSnapshotName   = "deleteSnapshotRecoverySnapshotFull"
		txOnlySnapshotName = "deleteSnapshotRecoverySnapshotTxOnly"
	)
	orchestrator := getOrchestrator(t, false)
	prepRecoveryTest(t, orchestrator, backendName, scName)

	// For the full test, we delete everything and recreate the delete transaction.
	volumeConfig := tu.GenerateVolumeConfig(volumeName, 50, scName, config.File)
	if _, err := orchestrator.AddVolume(ctx(), volumeConfig); err != nil {
		t.Fatal("Unable to add volume: ", err)
	}
	fullSnapshotConfig := generateSnapshotConfig(fullSnapshotName, volumeName, volumeName)
	if _, err := orchestrator.CreateSnapshot(ctx(), fullSnapshotConfig); err != nil {
		t.Fatal("Unable to add snapshot: ", err)
	}
	if err := orchestrator.DeleteSnapshot(ctx(), volumeName, fullSnapshotName); err != nil {
		t.Fatal("Unable to remove full snapshot: ", err)
	}

	// For the partial test, we ensure the snapshot will be restored during bootstrapping,
	// and the delete transaction will ensure everything is deleted.
	txOnlySnapshotConfig := generateSnapshotConfig(txOnlySnapshotName, volumeName, volumeName)
	if _, err := orchestrator.CreateSnapshot(ctx(), txOnlySnapshotConfig); err != nil {
		t.Fatal("Unable to add snapshot: ", err)
	}

	// BEGIN actual test.  Note that the delete idempotency is handled at the backend layer
	// (above the driver), so if the snapshot doesn't exist after bootstrapping, the driver
	// will not be called to delete the snapshot.
	runSnapshotRecoveryTests(
		t, orchestrator, backendName, storage.DeleteSnapshot,
		[]recoveryTest{
			{name: "full", snapshotConfig: fullSnapshotConfig, expectDestroy: false},
			{name: "txOnly", snapshotConfig: txOnlySnapshotConfig, expectDestroy: true},
		},
	)
	cleanup(t, orchestrator)
}

// The next series of tests test that bootstrap doesn't exit early if it
// encounters a key error for one of the main types of entries.
func TestStorageClassOnlyBootstrap(t *testing.T) {
	const scName = "storageclass-only"

	orchestrator := getOrchestrator(t, false)
	originalSC, err := orchestrator.AddStorageClass(
		ctx(), &storageclass.Config{
			Name: scName,
			Attributes: map[string]sa.Request{
				sa.Media:            sa.NewStringRequest("hdd"),
				sa.ProvisioningType: sa.NewStringRequest("thick"),
				sa.RecoveryTest:     sa.NewBoolRequest(true),
			},
		},
	)
	if err != nil {
		t.Fatal("Unable to add storage class: ", err)
	}
	newOrchestrator := getOrchestrator(t, false)
	bootstrappedSC, err := newOrchestrator.GetStorageClass(ctx(), scName)
	if bootstrappedSC == nil || err != nil {
		t.Error("Unable to find storage class after bootstrapping.")
	} else if !reflect.DeepEqual(bootstrappedSC, originalSC) {
		t.Errorf("External storage classs differ:\n\tOriginal: %v\n\tBootstrapped: %v", originalSC, bootstrappedSC)
	}
	cleanup(t, orchestrator)
}

func TestFirstVolumeRecovery(t *testing.T) {
	const (
		backendName      = "firstRecoveryBackend"
		scName           = "firstRecoveryBackendSC"
		txOnlyVolumeName = "firstRecoveryVolumeTxOnly"
	)
	orchestrator := getOrchestrator(t, false)
	prepRecoveryTest(t, orchestrator, backendName, scName)
	txOnlyVolumeConfig := tu.GenerateVolumeConfig(txOnlyVolumeName, 50, scName, config.File)
	// BEGIN actual test
	runRecoveryTests(
		t, orchestrator, backendName, storage.AddVolume, []recoveryTest{
			{
				name: "firstTXOnly", volumeConfig: txOnlyVolumeConfig,
				expectDestroy: true,
			},
		},
	)
	cleanup(t, orchestrator)
}

func TestOrchestratorNotReady(t *testing.T) {
	var (
		err            error
		backend        *storage.BackendExternal
		backends       []*storage.BackendExternal
		volume         *storage.VolumeExternal
		volumes        []*storage.VolumeExternal
		snapshot       *storage.SnapshotExternal
		snapshots      []*storage.SnapshotExternal
		storageClass   *storageclass.External
		storageClasses []*storageclass.External
	)

	orchestrator := getOrchestrator(t, false)
	orchestrator.bootstrapped = false
	orchestrator.bootstrapError = errors.NotReadyError()

	backend, err = orchestrator.AddBackend(ctx(), "", "")
	if backend != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected AddBackend to return an error.")
	}

	backend, err = orchestrator.GetBackend(ctx(), "")
	if backend != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected GetBackend to return an error.")
	}

	backends, err = orchestrator.ListBackends(ctx())
	if backends != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected ListBackends to return an error.")
	}

	err = orchestrator.DeleteBackend(ctx(), "")
	if !errors.IsNotReadyError(err) {
		t.Errorf("Expected DeleteBackend to return an error.")
	}

	volume, err = orchestrator.AddVolume(ctx(), nil)
	if volume != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected AddVolume to return an error.")
	}

	volume, err = orchestrator.CloneVolume(ctx(), nil)
	if volume != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected CloneVolume to return an error.")
	}

	volume, err = orchestrator.GetVolume(ctx(), "")
	if volume != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected GetVolume to return an error.")
	}

	volumes, err = orchestrator.ListVolumes(ctx())
	if volumes != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected ListVolumes to return an error.")
	}

	err = orchestrator.DeleteVolume(ctx(), "")
	if !errors.IsNotReadyError(err) {
		t.Errorf("Expected DeleteVolume to return an error.")
	}

	err = orchestrator.AttachVolume(ctx(), "", "", nil)
	if !errors.IsNotReadyError(err) {
		t.Errorf("Expected AttachVolume to return an error.")
	}

	err = orchestrator.DetachVolume(ctx(), "", "")
	if !errors.IsNotReadyError(err) {
		t.Errorf("Expected DetachVolume to return an error.")
	}

	snapshot, err = orchestrator.CreateSnapshot(ctx(), nil)
	if snapshot != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected CreateSnapshot to return an error.")
	}

	snapshot, err = orchestrator.GetSnapshot(ctx(), "", "")
	if snapshot != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected GetSnapshot to return an error.")
	}

	snapshots, err = orchestrator.ListSnapshots(ctx())
	if snapshots != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected ListSnapshots to return an error.")
	}

	snapshots, err = orchestrator.ReadSnapshotsForVolume(ctx(), "")
	if snapshots != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected ReadSnapshotsForVolume to return an error.")
	}

	err = orchestrator.DeleteSnapshot(ctx(), "", "")
	if !errors.IsNotReadyError(err) {
		t.Errorf("Expected DeleteSnapshot to return an error.")
	}

	err = orchestrator.ReloadVolumes(ctx())
	if !errors.IsNotReadyError(err) {
		t.Errorf("Expected ReloadVolumes to return an error.")
	}

	storageClass, err = orchestrator.AddStorageClass(ctx(), nil)
	if storageClass != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected AddStorageClass to return an error.")
	}

	storageClass, err = orchestrator.UpdateStorageClass(ctx(), nil)
	if storageClass != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected UpdateStorageClass to return an error.")
	}

	storageClass, err = orchestrator.GetStorageClass(ctx(), "")
	if storageClass != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected GetStorageClass to return an error.")
	}

	storageClasses, err = orchestrator.ListStorageClasses(ctx())
	if storageClasses != nil || !errors.IsNotReadyError(err) {
		t.Errorf("Expected ListStorageClasses to return an error.")
	}

	err = orchestrator.DeleteStorageClass(ctx(), "")
	if !errors.IsNotReadyError(err) {
		t.Errorf("Expected DeleteStorageClass to return an error.")
	}
}

func importVolumeSetup(
	t *testing.T, backendName, scName, volumeName, importOriginalName string,
	backendProtocol config.Protocol,
) (*TridentOrchestrator, *storage.VolumeConfig) {
	// Object setup
	orchestrator := getOrchestrator(t, false)
	addBackendStorageClass(t, orchestrator, backendName, scName, backendProtocol)

	orchestrator.mutex.Lock()
	_, ok := orchestrator.storageClasses[scName]
	if !ok {
		t.Fatal("Storageclass not found in orchestrator map")
	}
	orchestrator.mutex.Unlock()

	backendUUID := ""
	for _, b := range orchestrator.backends {
		if b.Name() == backendName {
			backendUUID = b.BackendUUID()
			break
		}
	}

	if backendUUID == "" {
		t.Fatal("BackendUUID not found")
	}

	volumeConfig := tu.GenerateVolumeConfig(volumeName, 50, scName, backendProtocol)
	// Set size matching to fake driver.
	volumeConfig.Size = fmt.Sprintf("%d", 1000000000)
	volumeConfig.ImportOriginalName = importOriginalName
	volumeConfig.ImportBackendUUID = backendUUID
	return orchestrator, volumeConfig
}

func TestReportedImportSizeBelowRequest(t *testing.T) {
	const (
		oneGiB         = "1073741824"
		oneGiBPlusLUKS = "1092616192" // 1 GiB + 18 MiB LUKS metadata
	)

	err := reportedImportSizeBelowRequest(oneGiB, oneGiB)
	assert.NoError(t, err)

	err = reportedImportSizeBelowRequest(oneGiB, oneGiBPlusLUKS)
	assert.NoError(t, err)

	err = reportedImportSizeBelowRequest(oneGiBPlusLUKS, oneGiB)
	require.Error(t, err)
	assert.ErrorContains(t, err, "imported volume size 1073741824 is less than requested size 1092616192")
	ok, _ := errors.HasUnsupportedCapacityRangeError(err)
	assert.True(t, ok)

	err = reportedImportSizeBelowRequest(oneGiB, "not-a-size")
	assert.ErrorContains(t, err, "could not determine reported size of imported volume")

	err = reportedImportSizeBelowRequest("not-a-size", oneGiB)
	assert.ErrorContains(t, err, "could not determine requested size to import")
}

func TestImportVolume(t *testing.T) {
	const (
		backendName     = "backend02"
		scName          = "sc01"
		volumeName01    = "volume01"
		volumeName02    = "volume02"
		originalName01  = "origVolume01"
		originalName02  = "origVolume02"
		backendProtocol = config.File
	)

	orchestrator, volumeConfig := importVolumeSetup(
		t, backendName, scName, volumeName01, originalName01, backendProtocol,
	)

	notManagedVolConfig := volumeConfig.ConstructClone()
	notManagedVolConfig.Name = volumeName02
	notManagedVolConfig.ImportOriginalName = originalName02
	notManagedVolConfig.ImportNotManaged = true

	// Test configuration
	for _, c := range []struct {
		name                 string
		volumeConfig         *storage.VolumeConfig
		expectedInternalName string
	}{
		{
			name:                 "managed",
			volumeConfig:         volumeConfig,
			expectedInternalName: volumeName01,
		},
		{
			name:                 "notManaged",
			volumeConfig:         notManagedVolConfig,
			expectedInternalName: originalName02,
		},
	} {
		// The test code
		volExternal, err := orchestrator.ImportVolume(ctx(), c.volumeConfig)
		if err != nil {
			t.Errorf("%s: unexpected error %v", c.name, err)
		} else {
			if volExternal.Config.InternalName != c.expectedInternalName {
				t.Errorf(
					"%s: expected matching internal names %s - %s",
					c.name, c.expectedInternalName, volExternal.Config.InternalName,
				)
			}
			if _, ok := orchestrator.volumes[volExternal.Config.Name]; !ok {
				t.Errorf("%s: managed volume %s should be persisted", c.name, volExternal.Config.Name)
			}
		}

	}
	cleanup(t, orchestrator)
}

func TestValidateImportVolumeNasBackend(t *testing.T) {
	const (
		backendName     = "backend01"
		scName          = "sc01"
		volumeName      = "volume01"
		originalName    = "origVolume01"
		backendProtocol = config.File
	)

	orchestrator, volumeConfig := importVolumeSetup(t, backendName, scName, volumeName, originalName, backendProtocol)

	_, err := orchestrator.AddVolume(ctx(), volumeConfig)
	if err != nil {
		t.Fatal("Unable to add volume: ", err)
	}

	// The volume exists on the backend with the original name since we added it above.
	// Set volumeConfig.InternalName to the expected volumeName post import.
	volumeConfig.InternalName = volumeName

	// Create VolumeConfig objects for the remaining error conditions
	pvExistsVolConfig := volumeConfig.ConstructClone()
	pvExistsVolConfig.ImportOriginalName = volumeName

	unknownSCVolConfig := volumeConfig.ConstructClone()
	unknownSCVolConfig.StorageClass = "sc02"

	missingVolConfig := volumeConfig.ConstructClone()
	missingVolConfig.ImportOriginalName = "noVol"

	accessModeVolConfig := volumeConfig.ConstructClone()
	accessModeVolConfig.AccessMode = config.ReadWriteMany
	accessModeVolConfig.Protocol = config.Block

	volumeModeVolConfig := volumeConfig.ConstructClone()
	volumeModeVolConfig.VolumeMode = config.RawBlock
	volumeModeVolConfig.Protocol = config.File

	protocolVolConfig := volumeConfig.ConstructClone()
	protocolVolConfig.Protocol = config.Block

	for _, c := range []struct {
		name         string
		volumeConfig *storage.VolumeConfig
		valid        bool
		error        string
	}{
		{name: "volumeConfig", volumeConfig: volumeConfig, valid: true, error: ""},
		{name: "pvExists", volumeConfig: pvExistsVolConfig, valid: false, error: "already exists"},
		{name: "unknownSC", volumeConfig: unknownSCVolConfig, valid: false, error: "unknown storage class"},
		{name: "missingVolume", volumeConfig: missingVolConfig, valid: false, error: "volume noVol was not found"},
		{
			name:         "accessMode",
			volumeConfig: accessModeVolConfig,
			valid:        false,
			error:        "incompatible",
		},
		{name: "volumeMode", volumeConfig: volumeModeVolConfig, valid: false, error: "incompatible volume mode "},
		{name: "protocol", volumeConfig: protocolVolConfig, valid: false, error: "incompatible with the backend"},
	} {
		// The test code
		err = orchestrator.validateImportVolume(coreCtx, c.volumeConfig)
		if err != nil {
			if c.valid {
				t.Errorf("%s: unexpected error %v", c.name, err)
			} else {
				if !strings.Contains(err.Error(), c.error) {
					t.Errorf("%s: expected %s but received error %v", c.name, c.error, err)
				}
			}
		} else if !c.valid {
			t.Errorf("%s: expected error but passed test", c.name)
		}
	}

	cleanup(t, orchestrator)
}

func TestValidateImportVolumeSanBackend(t *testing.T) {
	const (
		backendName     = "backend01"
		scName          = "sc01"
		volumeName      = "volume01"
		originalName    = "origVolume01"
		backendProtocol = config.Block
	)

	orchestrator, volumeConfig := importVolumeSetup(t, backendName, scName, volumeName, originalName, backendProtocol)

	_, err := orchestrator.AddVolume(ctx(), volumeConfig)
	if err != nil {
		t.Fatal("Unable to add volume: ", err)
	}

	// The volume exists on the backend with the original name since we added it above.
	// Set volumeConfig.InternalName to the expected volumeName post import.
	volumeConfig.InternalName = volumeName

	// Create VolumeConfig objects for the remaining error conditions
	protocolVolConfig := volumeConfig.ConstructClone()
	protocolVolConfig.Protocol = config.File

	ext4RawBlockFSVolConfig := volumeConfig.ConstructClone()
	ext4RawBlockFSVolConfig.VolumeMode = config.RawBlock
	ext4RawBlockFSVolConfig.Protocol = config.Block
	ext4RawBlockFSVolConfig.FileSystem = "ext4"

	sizeGreaterVolConfig := volumeConfig.ConstructClone()
	sizeGreaterVolConfig.Size = fmt.Sprintf("%d", 50*1024*1024*1024) // bigger size than fake driver reported size

	for _, c := range []struct {
		name         string
		volumeConfig *storage.VolumeConfig
		valid        bool
		error        string
	}{
		{name: "protocol", volumeConfig: protocolVolConfig, valid: false, error: "incompatible with the backend"},
		{
			name:         "invalidFS",
			volumeConfig: ext4RawBlockFSVolConfig,
			valid:        false,
			error:        "cannot create raw-block volume",
		},
		{
			name:         "invalidSize",
			volumeConfig: sizeGreaterVolConfig,
			valid:        false,
			error:        "requested size is more than actual size",
		},
	} {
		// The test code
		err = orchestrator.validateImportVolume(coreCtx, c.volumeConfig)
		if err != nil {
			if c.valid {
				t.Errorf("%s: unexpected error %v", c.name, err)
			} else {
				if !strings.Contains(err.Error(), c.error) {
					t.Errorf("%s: expected %s but received error %v", c.name, c.error, err)
				}
			}
		} else if !c.valid {
			t.Errorf("%s: expected error but passed test", c.name)
		}
	}

	cleanup(t, orchestrator)
}

func TestAddVolumePublication(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create a fake VolumePublication
	fakePub := &models.VolumePublication{
		Name:       "foo/bar",
		NodeName:   "bar",
		VolumeName: "foo",
		ReadOnly:   true,
		AccessMode: 1,
	}
	// Verify that the core calls the store client with the correct object, returning success
	mockStoreClient.EXPECT().AddVolumePublication(gomock.Any(), fakePub).Return(nil)

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient

	err := orchestrator.addVolumePublication(context.Background(), fakePub)
	assert.Nilf(t, err, fmt.Sprintf("unexpected error adding volume publication: %v", err))
	assert.Contains(t, orchestrator.volumePublications.Map(), fakePub.VolumeName,
		"volume publication missing from orchestrator's cache")
	assert.NotNil(t, orchestrator.volumePublications.Get(fakePub.VolumeName, fakePub.NodeName),
		"volume publication missing from orchestrator's cache")
	assert.Equal(t, fakePub, orchestrator.volumePublications.Get(fakePub.VolumeName, fakePub.NodeName),
		"volume publication was not correctly added")
}

func TestAddVolumePublicationError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create a fake VolumePublication
	fakePub := &models.VolumePublication{
		Name:       "foo/bar",
		NodeName:   "bar",
		VolumeName: "foo",
		ReadOnly:   true,
		AccessMode: 1,
	}
	// Verify that the core calls the store client with the correct object, but return an error
	mockStoreClient.EXPECT().AddVolumePublication(gomock.Any(), fakePub).Return(fmt.Errorf("fake error"))

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient

	err := orchestrator.addVolumePublication(context.Background(), fakePub)
	assert.NotNilf(t, err, "add volume publication did not return an error")
	assert.NotContains(t, orchestrator.volumePublications.Map(), fakePub.VolumeName,
		"volume publication was added orchestrator's cache")
}

func TestGetVolumePublication(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create a fake VolumePublication
	fakePub := &models.VolumePublication{
		Name:       "foo/bar",
		NodeName:   "bar",
		VolumeName: "foo",
		ReadOnly:   true,
		AccessMode: 1,
	}
	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient
	if err := orchestrator.volumePublications.Set(fakePub.VolumeName, fakePub.NodeName, fakePub); err != nil {
		t.Fatal("unable to set cache value")
	}

	actualPub, err := orchestrator.GetVolumePublication(ctx(), fakePub.VolumeName, fakePub.NodeName)
	assert.Nilf(t, err, fmt.Sprintf("unexpected error getting volume publication: %v", err))
	assert.Equal(t, fakePub, actualPub, "volume publication was not correctly retrieved")
}

func TestGetVolumePublicationNotFound(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient

	actualPub, err := orchestrator.GetVolumePublication(ctx(), "NotFound", "NotFound")
	assert.NotNilf(t, err, fmt.Sprintf("unexpected success getting volume publication: %v", err))
	assert.True(t, errors.IsNotFoundError(err), "incorrect error type returned")
	assert.Empty(t, actualPub, "non-empty publication returned")
}

func TestGetVolumePublicationError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create a fake VolumePublication
	fakePub := &models.VolumePublication{
		Name:       "foo/bar",
		NodeName:   "bar",
		VolumeName: "foo",
		ReadOnly:   true,
		AccessMode: 1,
	}
	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient
	if err := orchestrator.volumePublications.Set(fakePub.VolumeName, fakePub.NodeName, fakePub); err != nil {
		t.Fatal("unable to set cache value")
	}

	// Simulate a bootstrap error
	orchestrator.bootstrapError = fmt.Errorf("some error")

	actualPub, err := orchestrator.GetVolumePublication(ctx(), fakePub.VolumeName, fakePub.NodeName)
	assert.NotNilf(t, err, fmt.Sprintf("unexpected success getting volume publication: %v", err))
	assert.False(t, errors.IsNotFoundError(err), "incorrect error type returned")
	assert.Empty(t, actualPub, "non-empty publication returned")
}

func TestListVolumePublications(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create a fake VolumePublication
	fakePub1 := &models.VolumePublication{
		Name:       "foo/bar",
		NodeName:   "bar",
		VolumeName: "foo",
		ReadOnly:   true,
		AccessMode: 1,
	}
	fakePub2 := &models.VolumePublication{
		Name:       "baz/biz",
		NodeName:   "biz",
		VolumeName: "baz",
		ReadOnly:   true,
		AccessMode: 1,
	}
	fakePub3 := &models.VolumePublication{
		Name:       fmt.Sprintf("%s/buz", fakePub1.VolumeName),
		NodeName:   "buz",
		VolumeName: fakePub1.VolumeName,
		ReadOnly:   true,
		AccessMode: 1,
	}
	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient
	// Populate volume publications
	err := orchestrator.volumePublications.Set(fakePub1.VolumeName, fakePub1.NodeName, fakePub1)
	err = orchestrator.volumePublications.Set(fakePub2.VolumeName, fakePub2.NodeName, fakePub2)
	err = orchestrator.volumePublications.Set(fakePub3.VolumeName, fakePub3.NodeName, fakePub3)
	if err != nil {
		t.Fatal("unable to set cache value")
	}

	expectedAllPubs := []*models.VolumePublicationExternal{
		fakePub1.ConstructExternal(),
		fakePub2.ConstructExternal(),
		fakePub3.ConstructExternal(),
	}

	actualPubs, err := orchestrator.ListVolumePublications(context.Background())
	assert.Nilf(t, err, fmt.Sprintf("unexpected error listing volume publications: %v", err))
	assert.ElementsMatch(t, expectedAllPubs, actualPubs, "incorrect publication list returned")
}

func TestListVolumePublicationsNotFound(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient

	actualPubs, err := orchestrator.ListVolumePublications(context.Background())
	assert.Nilf(t, err, fmt.Sprintf("unexpected error listing volume publications: %v", err))
	assert.Empty(t, actualPubs, "non-empty publication list returned")
}

func TestListVolumePublicationsError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create a fake VolumePublication
	fakePub := &models.VolumePublication{
		Name:       "foo/bar",
		NodeName:   "bar",
		VolumeName: "foo",
		ReadOnly:   true,
		AccessMode: 1,
	}
	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient
	// Populate volume publications
	if err := orchestrator.volumePublications.Set(fakePub.VolumeName, fakePub.NodeName, fakePub); err != nil {
		t.Fatal("unable to set cache value")
	}

	// Simulate a bootstrap error
	orchestrator.bootstrapError = fmt.Errorf("some error")

	actualPubs, err := orchestrator.ListVolumePublications(context.Background())
	assert.NotNil(t, err, fmt.Sprintf("unexpected success listing volume publications"))
	assert.Empty(t, actualPubs, "non-empty publication list returned")
}

func TestListVolumePublicationsForVolume(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create a fake VolumePublication
	fakePub1 := &models.VolumePublication{
		Name:       "foo/bar",
		NodeName:   "bar",
		VolumeName: "foo",
		ReadOnly:   true,
		AccessMode: 1,
	}
	fakePub2 := &models.VolumePublication{
		Name:       "baz/biz",
		NodeName:   "biz",
		VolumeName: "baz",
		ReadOnly:   true,
		AccessMode: 1,
	}
	fakePub3 := &models.VolumePublication{
		Name:       fmt.Sprintf("%s/buz", fakePub1.VolumeName),
		NodeName:   "buz",
		VolumeName: fakePub1.VolumeName,
		ReadOnly:   true,
		AccessMode: 1,
	}
	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient
	// Populate volume publications
	err := orchestrator.volumePublications.Set(fakePub1.VolumeName, fakePub1.NodeName, fakePub1)
	err = orchestrator.volumePublications.Set(fakePub2.VolumeName, fakePub2.NodeName, fakePub2)
	err = orchestrator.volumePublications.Set(fakePub3.VolumeName, fakePub3.NodeName, fakePub3)
	if err != nil {
		t.Fatal("unable to set cache value")
	}

	expectedAllPubs := []*models.VolumePublicationExternal{fakePub1.ConstructExternal(), fakePub3.ConstructExternal()}

	actualPubs, err := orchestrator.ListVolumePublicationsForVolume(context.Background(), fakePub1.VolumeName)
	assert.Nilf(t, err, fmt.Sprintf("unexpected error listing volume publications: %v", err))
	assert.ElementsMatch(t, expectedAllPubs, actualPubs, "incorrect publication list returned")
}

func TestListVolumePublicationsForVolumeNotFound(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create a fake VolumePublication
	fakePub := &models.VolumePublication{
		Name:       "foo/bar",
		NodeName:   "bar",
		VolumeName: "foo",
		ReadOnly:   true,
		AccessMode: 1,
	}
	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient
	// Populate volume publications
	if err := orchestrator.volumePublications.Set(fakePub.VolumeName, fakePub.NodeName, fakePub); err != nil {
		t.Fatal("unable to set cache value")
	}

	actualPubs, err := orchestrator.ListVolumePublicationsForVolume(context.Background(), "NotFound")
	assert.Nilf(t, err, fmt.Sprintf("unexpected error listing volume publications: %v", err))
	assert.Empty(t, actualPubs, "non-empty publication list returned")
}

func TestListVolumePublicationsForVolumeError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create a fake VolumePublication
	fakePub := &models.VolumePublication{
		Name:       "foo/bar",
		NodeName:   "bar",
		VolumeName: "foo",
		ReadOnly:   true,
		AccessMode: 1,
	}
	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient
	// Populate volume publications
	if err := orchestrator.volumePublications.Set(fakePub.VolumeName, fakePub.NodeName, fakePub); err != nil {
		t.Fatal("unable to set cache value")
	}

	// Simulate a bootstrap error
	orchestrator.bootstrapError = fmt.Errorf("some error")

	actualPubs, err := orchestrator.ListVolumePublicationsForVolume(context.Background(), fakePub.VolumeName)
	assert.NotNil(t, err, fmt.Sprintf("unexpected success listing volume publications"))
	assert.Empty(t, actualPubs, "non-empty publication list returned")
}

func TestListVolumePublicationsForNode(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create a fake VolumePublication
	fakePub1 := &models.VolumePublication{
		Name:       "foo/bar",
		NodeName:   "bar",
		VolumeName: "foo",
		ReadOnly:   true,
		AccessMode: 1,
	}
	fakePub2 := &models.VolumePublication{
		Name:       "baz/biz",
		NodeName:   "biz",
		VolumeName: "baz",
		ReadOnly:   true,
		AccessMode: 1,
	}
	fakePub3 := &models.VolumePublication{
		Name:       fmt.Sprintf("%s/buz", fakePub1.VolumeName),
		NodeName:   "buz",
		VolumeName: fakePub1.VolumeName,
		ReadOnly:   true,
		AccessMode: 1,
	}
	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient
	// Populate volume publications
	err := orchestrator.volumePublications.Set(fakePub1.VolumeName, fakePub1.NodeName, fakePub1)
	err = orchestrator.volumePublications.Set(fakePub2.VolumeName, fakePub2.NodeName, fakePub2)
	err = orchestrator.volumePublications.Set(fakePub3.VolumeName, fakePub3.NodeName, fakePub3)
	if err != nil {
		t.Fatal("unable to set cache value")
	}

	expectedAllPubs := []*models.VolumePublicationExternal{fakePub2.ConstructExternal()}

	actualPubs, err := orchestrator.ListVolumePublicationsForNode(context.Background(), fakePub2.NodeName)
	assert.Nilf(t, err, fmt.Sprintf("unexpected error listing volume publications: %v", err))
	assert.ElementsMatch(t, expectedAllPubs, actualPubs, "incorrect publication list returned")
}

func TestListVolumePublicationsForNodeNotFound(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create a fake VolumePublication
	fakePub := &models.VolumePublication{
		Name:       "foo/bar",
		NodeName:   "bar",
		VolumeName: "foo",
		ReadOnly:   true,
		AccessMode: 1,
	}
	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient
	// Populate volume publications
	if err := orchestrator.volumePublications.Set(fakePub.VolumeName, fakePub.NodeName, fakePub); err != nil {
		t.Fatal("unable to set cache value")
	}

	actualPubs, err := orchestrator.ListVolumePublicationsForNode(context.Background(), "NotFound")
	assert.Nilf(t, err, fmt.Sprintf("unexpected error listing volume publications: %v", err))
	assert.Empty(t, actualPubs, "non-empty publication list returned")
}

func TestListVolumePublicationsForNodeError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create a fake VolumePublication
	fakePub := &models.VolumePublication{
		Name:       "foo/bar",
		NodeName:   "bar",
		VolumeName: "foo",
		ReadOnly:   true,
		AccessMode: 1,
	}
	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient
	// Populate volume publications
	if err := orchestrator.volumePublications.Set(fakePub.VolumeName, fakePub.NodeName, fakePub); err != nil {
		t.Fatal("unable to set cache value")
	}

	// Simulate a bootstrap error
	orchestrator.bootstrapError = fmt.Errorf("some error")

	actualPubs, err := orchestrator.ListVolumePublicationsForNode(context.Background(), fakePub.NodeName)
	assert.NotNil(t, err, fmt.Sprintf("unexpected success listing volume publications"))
	assert.Empty(t, actualPubs, "non-empty publication list returned")
}

func TestListVolumePublicationsForNodePublicationsNotSyncedError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Create a fake VolumePublication
	fakePub := &models.VolumePublication{
		Name:       "foo/bar",
		NodeName:   "bar",
		VolumeName: "foo",
		ReadOnly:   true,
		AccessMode: 1,
	}
	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Setting this to false will cause a not ready error.
	orchestrator.volumePublicationsSynced = false
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient
	// Populate volume publications
	err := orchestrator.volumePublications.Set(fakePub.VolumeName, fakePub.NodeName, fakePub)
	assert.NoError(t, err)

	actualPubs, err := orchestrator.ListVolumePublicationsForNode(context.Background(), fakePub.NodeName)
	assert.Error(t, err)
	assert.Nil(t, actualPubs, "non-empty publication list returned")
}

func TestSyncVolumePublications_SingleVP(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()

	// Create a volume publication to sync
	vp := &models.VolumePublication{
		Name:         "vol1/node1",
		NodeName:     "node1",
		VolumeName:   "vol1",
		ReadOnly:     false,
		AccessMode:   5,
		StorageClass: "gold",
		BackendUUID:  "backend-123",
		Pool:         "pool-1",
		Labels:       map[string]string{"key": "value"},
	}

	// Expect the store client to be called once for the single VP
	mockStoreClient.EXPECT().UpdateVolumePublication(gomock.Any(), vp).Return(nil).Times(1)

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient

	// Add VP to cache first
	err := orchestrator.volumePublications.Set(vp.VolumeName, vp.NodeName, vp)
	assert.NoError(t, err)

	// Propagate single VP (this runs synchronously in goroutine)
	orchestrator.SyncVolumePublications(context.Background(), []*models.VolumePublication{vp})

	// Allow goroutine to complete
	time.Sleep(200 * time.Millisecond)
}

func TestSyncVolumePublications_MultipleVPs(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()

	// Create multiple volume publications to sync
	vps := []*models.VolumePublication{
		{
			Name:         "vol1/node1",
			NodeName:     "node1",
			VolumeName:   "vol1",
			StorageClass: "gold",
			BackendUUID:  "backend-1",
			Pool:         "pool-1",
		},
		{
			Name:         "vol1/node2",
			NodeName:     "node2",
			VolumeName:   "vol1",
			StorageClass: "gold",
			BackendUUID:  "backend-1",
			Pool:         "pool-1",
		},
		{
			Name:         "vol2/node1",
			NodeName:     "node1",
			VolumeName:   "vol2",
			StorageClass: "silver",
			BackendUUID:  "backend-2",
			Pool:         "pool-2",
		},
	}

	// Expect the store client to be called for each VP
	for _, vp := range vps {
		mockStoreClient.EXPECT().UpdateVolumePublication(gomock.Any(), vp).Return(nil).Times(1)
	}

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient

	// Add all VPs to cache first
	for _, vp := range vps {
		err := orchestrator.volumePublications.Set(vp.VolumeName, vp.NodeName, vp)
		assert.NoError(t, err)
	}

	// Propagate multiple VPs (runs asynchronously)
	orchestrator.SyncVolumePublications(context.Background(), vps)

	// Allow goroutines to complete (with rate limiting, needs more time)
	time.Sleep(500 * time.Millisecond)
}

func TestSyncVolumePublications_VPDeletedBeforePersist(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()

	// Create a volume publication that will be deleted before persist
	vp := &models.VolumePublication{
		Name:       "vol1/node1",
		NodeName:   "node1",
		VolumeName: "vol1",
	}

	// Store should NOT be called because VP is deleted before persist
	mockStoreClient.EXPECT().UpdateVolumePublication(gomock.Any(), gomock.Any()).Times(0)

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient

	// Add VP to cache
	err := orchestrator.volumePublications.Set(vp.VolumeName, vp.NodeName, vp)
	assert.NoError(t, err)

	// Delete VP from cache immediately (simulates deletion before persist)
	orchestrator.volumePublications.Delete(vp.VolumeName, vp.NodeName)

	// Try to propagate - should be skipped because VP no longer in cache
	orchestrator.SyncVolumePublications(context.Background(), []*models.VolumePublication{vp})

	// Allow goroutine to complete
	time.Sleep(200 * time.Millisecond)
}

func TestSyncVolumePublications_StoreError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()

	// Create a volume publication
	vp := &models.VolumePublication{
		Name:       "vol1/node1",
		NodeName:   "node1",
		VolumeName: "vol1",
	}

	// Simulate store error - retry logic keeps calling until VP is removed from cache.
	// updateCallCount is read by the assert.Eventually poller while the background
	// sync goroutine writes it, so it must be accessed atomically.
	var updateCallCount atomic.Int32
	mockStoreClient.EXPECT().UpdateVolumePublication(gomock.Any(), vp).DoAndReturn(
		func(ctx context.Context, pub *models.VolumePublication) error {
			updateCallCount.Add(1)
			return fmt.Errorf("store error")
		},
	).MinTimes(1)

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	withUnlimitedVPSyncRateLimiter(t)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient

	// Add VP to cache
	err := orchestrator.volumePublications.Set(vp.VolumeName, vp.NodeName, vp)
	assert.NoError(t, err)

	// Run sync in the background; it retries until the VP is gone from the cache.
	syncCtx, cancelSync := context.WithCancel(context.Background())
	defer cancelSync()

	done := make(chan struct{})
	go func() {
		orchestrator.SyncVolumePublications(syncCtx, []*models.VolumePublication{vp})
		close(done)
	}()

	assert.Eventually(t, func() bool {
		return updateCallCount.Load() >= 1
	}, vpSyncTestEventuallyTimeout, 10*time.Millisecond, "SyncVolumePublications should attempt at least one store update")

	orchestrator.volumePublications.Delete(vp.VolumeName, vp.NodeName)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("background SyncVolumePublications should return after VP is removed from cache")
	}

	assert.GreaterOrEqual(t, int(updateCallCount.Load()), 1)

	// VP should no longer be in cache
	cachedVP := orchestrator.volumePublications.Get(vp.VolumeName, vp.NodeName)
	assert.Nil(t, cachedVP, "VP should have been deleted from cache")
}

func TestSyncVolumePublications_EmptyList(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()

	// No store calls expected for empty list
	mockStoreClient.EXPECT().UpdateVolumePublication(gomock.Any(), gomock.Any()).Times(0)

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient

	// Propagate empty list - should do nothing
	orchestrator.SyncVolumePublications(context.Background(), []*models.VolumePublication{})

	// Allow any potential goroutine to complete
	time.Sleep(100 * time.Millisecond)
}

func TestSyncVolumePublications_StoreRetryWithBackoff(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()

	// Create a volume publication
	vp := &models.VolumePublication{
		Name:       "vol1/node1",
		NodeName:   "node1",
		VolumeName: "vol1",
	}

	// Simulate store failures followed by success (exponential backoff retry logic)
	callCount := 0
	mockStoreClient.EXPECT().UpdateVolumePublication(gomock.Any(), vp).DoAndReturn(
		func(ctx context.Context, pub *models.VolumePublication) error {
			callCount++
			if callCount < 3 {
				return fmt.Errorf("temporary store error")
			}
			return nil // Success on 3rd attempt
		},
	).Times(3)

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient

	// Add VP to cache
	err := orchestrator.volumePublications.Set(vp.VolumeName, vp.NodeName, vp)
	assert.NoError(t, err)

	startTime := time.Now()
	// Propagate - should retry with backoff and eventually succeed
	orchestrator.SyncVolumePublications(context.Background(), []*models.VolumePublication{vp})
	duration := time.Since(startTime)

	// Verify it took some time (backoff delays; test intervals are ms-scale via TestMain)
	assert.GreaterOrEqual(t, duration.Seconds(), 0.02, "Expected backoff delays")

	// Verify it was called 3 times (2 failures + 1 success)
	assert.Equal(t, 3, callCount, "Expected 3 store update attempts")
}

func TestSyncVolumePublications_RateLimiterBackoff(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()

	// Create multiple VPs to trigger rate limiting
	vps := make([]*models.VolumePublication, 10)
	for i := 0; i < 10; i++ {
		vps[i] = &models.VolumePublication{
			Name:       fmt.Sprintf("vol%d/node1", i),
			NodeName:   "node1",
			VolumeName: fmt.Sprintf("vol%d", i),
		}
		mockStoreClient.EXPECT().UpdateVolumePublication(gomock.Any(), vps[i]).Return(nil).Times(1)
	}

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient
	withUnlimitedVPSyncRateLimiter(t)

	// Add all VPs to cache
	for _, vp := range vps {
		err := orchestrator.volumePublications.Set(vp.VolumeName, vp.NodeName, vp)
		assert.NoError(t, err)
	}

	// Propagate - should use rate limiter with exponential backoff
	// The actual timing depends on system load and rate limiter configuration
	// Just verify all VPs are persisted successfully
	orchestrator.SyncVolumePublications(context.Background(), vps)

	// Verify all VPs were processed (they should still be in cache)
	for _, vp := range vps {
		cachedVP := orchestrator.volumePublications.Get(vp.VolumeName, vp.NodeName)
		assert.NotNil(t, cachedVP, "VP should still be in cache")
	}
}

func TestSyncVolumePublications_VPDeletedDuringRetry(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()

	// Create a volume publication
	vp := &models.VolumePublication{
		Name:       "vol1/node1",
		NodeName:   "node1",
		VolumeName: "vol1",
	}

	// Simulate store failure first, then VP gets deleted from cache.
	// callCount is read from the assert.Eventually poller while the background
	// sync goroutine writes it, so it must be accessed atomically.
	var callCount atomic.Int32
	mockStoreClient.EXPECT().UpdateVolumePublication(gomock.Any(), vp).DoAndReturn(
		func(ctx context.Context, pub *models.VolumePublication) error {
			if callCount.Add(1) == 1 {
				return fmt.Errorf("temporary store error")
			}
			// Should not reach here as VP will be deleted
			return nil
		},
	).AnyTimes()

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	withUnlimitedVPSyncRateLimiter(t)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient

	// Add VP to cache
	err := orchestrator.volumePublications.Set(vp.VolumeName, vp.NodeName, vp)
	assert.NoError(t, err)

	// Start propagation in goroutine
	go orchestrator.SyncVolumePublications(context.Background(), []*models.VolumePublication{vp})

	// Wait for at least one persist attempt before deleting from cache.
	assert.Eventually(t, func() bool {
		return callCount.Load() >= 1
	}, vpSyncTestEventuallyTimeout, 10*time.Millisecond, "Expected an initial persist attempt")

	// Delete VP from cache (simulates deletion during retry)
	orchestrator.volumePublications.Delete(vp.VolumeName, vp.NodeName)

	// Ensure retries stop quickly once the cache entry is removed.
	lastCount := callCount.Load()
	assert.Eventually(t, func() bool {
		current := callCount.Load()
		stable := current == lastCount
		lastCount = current
		return stable
	}, vpSyncTestEventuallyTimeout, 10*time.Millisecond, "Expected retries to stop after VP deletion")

	// Should have attempted at least once, but stopped retrying after VP was deleted
	assert.GreaterOrEqual(t, int(callCount.Load()), 1, "Expected at least one attempt")
}

func TestPersistVolumePublicationUpdate_Success(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()

	// Create a volume publication
	vp := &models.VolumePublication{
		Name:         "vol1/node1",
		NodeName:     "node1",
		VolumeName:   "vol1",
		StorageClass: "gold",
	}

	// Expect successful store update
	mockStoreClient.EXPECT().UpdateVolumePublication(gomock.Any(), vp).Return(nil).Times(1)

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient

	// Add VP to cache
	err := orchestrator.volumePublications.Set(vp.VolumeName, vp.NodeName, vp)
	assert.NoError(t, err)

	// Call syncVolumePublications directly (with lock held)
	orchestrator.mutex.Lock()
	err = orchestrator.syncVolumePublications(context.Background(), vp)
	orchestrator.mutex.Unlock()

	assert.NoError(t, err, "Expected successful persist")
}

func TestPersistVolumePublicationUpdate_VPNotInCache(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()

	// Create a volume publication
	vp := &models.VolumePublication{
		Name:       "vol1/node1",
		NodeName:   "node1",
		VolumeName: "vol1",
	}

	// Should NOT call store update since VP is not in cache
	mockStoreClient.EXPECT().UpdateVolumePublication(gomock.Any(), gomock.Any()).Times(0)

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient

	// Don't add VP to cache - it's deleted/missing

	// Call syncVolumePublications directly (with lock held)
	orchestrator.mutex.Lock()
	err := orchestrator.syncVolumePublications(context.Background(), vp)
	orchestrator.mutex.Unlock()

	assert.NoError(t, err, "Expected no error when VP not in cache (skip case)")
}

func TestPersistVolumePublicationUpdate_StoreError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()

	// Create a volume publication
	vp := &models.VolumePublication{
		Name:       "vol1/node1",
		NodeName:   "node1",
		VolumeName: "vol1",
	}

	// Expect store update to fail
	mockStoreClient.EXPECT().UpdateVolumePublication(gomock.Any(), vp).Return(fmt.Errorf("store error")).Times(1)

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient

	// Add VP to cache
	err := orchestrator.volumePublications.Set(vp.VolumeName, vp.NodeName, vp)
	assert.NoError(t, err)

	// Call syncVolumePublications directly (with lock held)
	orchestrator.mutex.Lock()
	err = orchestrator.syncVolumePublications(context.Background(), vp)
	orchestrator.mutex.Unlock()

	assert.Error(t, err, "Expected error from store update failure")
	assert.Contains(t, err.Error(), "store error")
}

func TestSyncVolumePublicationFields_SubordinateVolume(t *testing.T) {
	tests := []struct {
		name           string
		volume         *storage.Volume
		vp             *models.VolumePublication
		expectSync     bool
		expectedFields map[string]interface{}
	}{
		{
			name: "SubordinateVolume_AllFieldsNeedSync",
			volume: &storage.Volume{
				Config: &storage.VolumeConfig{
					Name:                    "sub-vol-1",
					StorageClass:            "gold",
					ShareSourceVolume:       "source-vol",
					RequestedAutogrowPolicy: "aggressive",
				},
				BackendUUID: "backend-123",
				Pool:        "pool-abc",
				State:       storage.VolumeStateSubordinate,
			},
			vp: &models.VolumePublication{
				VolumeName:     "sub-vol-1",
				NodeName:       "node-1",
				StorageClass:   "", // Empty, needs sync
				BackendUUID:    "", // Empty, needs sync
				Pool:           "", // Empty, needs sync
				AutogrowPolicy: "", // Empty, needs sync
			},
			expectSync: true,
			expectedFields: map[string]interface{}{
				"StorageClass":   "gold",
				"BackendUUID":    "backend-123",
				"Pool":           "pool-abc",
				"AutogrowPolicy": "aggressive",
			},
		},
		{
			name: "SubordinateVolume_SomeFieldsNeedSync",
			volume: &storage.Volume{
				Config: &storage.VolumeConfig{
					Name:                    "sub-vol-2",
					StorageClass:            "silver",
					ShareSourceVolume:       "source-vol",
					RequestedAutogrowPolicy: "moderate",
				},
				BackendUUID: "backend-456",
				Pool:        "pool-xyz",
				State:       storage.VolumeStateSubordinate,
			},
			vp: &models.VolumePublication{
				VolumeName:     "sub-vol-2",
				NodeName:       "node-2",
				StorageClass:   "silver", // Already correct
				BackendUUID:    "",       // Needs sync
				Pool:           "",       // Needs sync
				AutogrowPolicy: "",       // Needs sync
			},
			expectSync: true,
			expectedFields: map[string]interface{}{
				"StorageClass":   "silver",
				"BackendUUID":    "backend-456",
				"Pool":           "pool-xyz",
				"AutogrowPolicy": "moderate",
			},
		},
		{
			name: "SubordinateVolume_NoSyncNeeded",
			volume: &storage.Volume{
				Config: &storage.VolumeConfig{
					Name:                    "sub-vol-3",
					StorageClass:            "bronze",
					ShareSourceVolume:       "source-vol",
					RequestedAutogrowPolicy: "conservative",
				},
				BackendUUID: "backend-789",
				Pool:        "pool-def",
				State:       storage.VolumeStateSubordinate,
			},
			vp: &models.VolumePublication{
				VolumeName:     "sub-vol-3",
				NodeName:       "node-3",
				StorageClass:   "bronze",       // Already synced
				BackendUUID:    "backend-789",  // Already synced
				Pool:           "pool-def",     // Already synced
				AutogrowPolicy: "conservative", // Already synced
				Labels: map[string]string{ // Labels already set
					config.TridentNodeNameLabel: "node-3",
				},
			},
			expectSync: false,
			expectedFields: map[string]interface{}{
				"StorageClass":   "bronze",
				"BackendUUID":    "backend-789",
				"Pool":           "pool-def",
				"AutogrowPolicy": "conservative",
			},
		},
		{
			name: "RegularVolume_WithSubordinateFields",
			volume: &storage.Volume{
				Config: &storage.VolumeConfig{
					Name:                    "regular-vol",
					StorageClass:            "premium",
					RequestedAutogrowPolicy: "fast",
				},
				BackendUUID: "backend-111",
				Pool:        "pool-premium",
				State:       storage.VolumeStateOnline, // Not subordinate
			},
			vp: &models.VolumePublication{
				VolumeName:     "regular-vol",
				NodeName:       "node-4",
				StorageClass:   "",
				BackendUUID:    "",
				Pool:           "",
				AutogrowPolicy: "",
			},
			expectSync: true,
			expectedFields: map[string]interface{}{
				"StorageClass":   "premium",
				"BackendUUID":    "backend-111",
				"Pool":           "pool-premium",
				"AutogrowPolicy": "fast",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Store original identity fields to verify they remain unchanged
			originalVolumeName := tt.vp.VolumeName
			originalNodeName := tt.vp.NodeName

			// Call syncVolumePublicationFields
			syncNeeded := syncVolumePublicationFields(tt.volume, tt.vp)

			// Verify sync result
			assert.Equal(t, tt.expectSync, syncNeeded, "syncNeeded should match expected value")

			// Verify all fields were synced correctly
			assert.Equal(t, tt.expectedFields["StorageClass"], tt.vp.StorageClass, "StorageClass should match")
			assert.Equal(t, tt.expectedFields["BackendUUID"], tt.vp.BackendUUID, "BackendUUID should match")
			assert.Equal(t, tt.expectedFields["Pool"], tt.vp.Pool, "Pool should match")
			assert.Equal(t, tt.expectedFields["AutogrowPolicy"], tt.vp.AutogrowPolicy, "AutogrowPolicy should match")

			// Verify VP identity unchanged
			assert.Equal(t, originalVolumeName, tt.vp.VolumeName, "VolumeName should not change")
			assert.Equal(t, originalNodeName, tt.vp.NodeName, "NodeName should not change")
		})
	}
}

func TestAddNode(t *testing.T) {
	node := &models.Node{
		Name:             "testNode",
		IQN:              "myIQN",
		IPs:              []string{"1.1.1.1", "2.2.2.2"},
		TopologyLabels:   map[string]string{"topology.kubernetes.io/region": "Region1"},
		Deleted:          false,
		PublicationState: models.NodeClean,
	}
	orchestrator := getOrchestrator(t, false)
	if err := orchestrator.AddNode(ctx(), node, nil); err != nil {
		t.Errorf("adding node failed; %v", err)
	}
}

func TestAddNode_ClearsDeletedTombstoneOnReRegistration(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	orchestrator := getOrchestrator(t, false)
	orchestrator.storeClient = mockStoreClient

	nodeName := "test-node-1"
	orchestrator.nodes.Set(nodeName, &models.Node{
		Name:             nodeName,
		Deleted:          true,
		PublicationState: models.NodeCleanable,
	})

	mockStoreClient.EXPECT().AddOrUpdateNode(gomock.Any(), gomock.Any()).Return(nil).Times(1)

	err := orchestrator.AddNode(ctx(), &models.Node{Name: nodeName}, nil)
	assert.NoError(t, err)

	node := orchestrator.nodes.Get(nodeName)
	assert.NotNil(t, node)
	assert.False(t, node.Deleted, "re-registration should clear the soft-delete tombstone")
	assert.Equal(t, models.NodeCleanable, node.PublicationState,
		"re-registration should preserve publication state")
}

func TestUpdateNode(t *testing.T) {
	nodeName := "FakeNode"

	// Test configuration
	tests := []struct {
		name              string
		initialNodeState  models.NodePublicationState
		expectedNodeState models.NodePublicationState
		flags             *models.NodePublicationStateFlags
	}{
		{
			name:              "noFlagsStayClean",
			initialNodeState:  models.NodeClean,
			expectedNodeState: models.NodeClean,
			flags:             nil,
		},
		{
			name:              "noFlagsStayCleanable",
			initialNodeState:  models.NodeCleanable,
			expectedNodeState: models.NodeCleanable,
			flags:             nil,
		},
		{
			name:              "noFlagsStayDirty",
			initialNodeState:  models.NodeDirty,
			expectedNodeState: models.NodeDirty,
			flags:             nil,
		},
		{
			name:              "readyStayClean",
			initialNodeState:  models.NodeClean,
			expectedNodeState: models.NodeClean,
			flags:             &models.NodePublicationStateFlags{OrchestratorReady: new(true), AdministratorReady: new(false)},
		},
		{
			name:              "cleanedStayClean",
			initialNodeState:  models.NodeClean,
			expectedNodeState: models.NodeClean,
			flags:             &models.NodePublicationStateFlags{ProvisionerReady: new(true)},
		},
		{
			name:              "cleanToDirty",
			initialNodeState:  models.NodeClean,
			expectedNodeState: models.NodeDirty,
			flags:             &models.NodePublicationStateFlags{OrchestratorReady: new(false), AdministratorReady: new(false)},
		},
		{
			name:              "cleanableToClean",
			initialNodeState:  models.NodeCleanable,
			expectedNodeState: models.NodeClean,
			flags: &models.NodePublicationStateFlags{
				OrchestratorReady:  new(true),
				AdministratorReady: new(true),
				ProvisionerReady:   new(true),
			},
		},
		{
			name:              "readyStayCleanable",
			initialNodeState:  models.NodeCleanable,
			expectedNodeState: models.NodeCleanable,
			flags:             &models.NodePublicationStateFlags{OrchestratorReady: new(true), AdministratorReady: new(true)},
		},
		{
			name:              "cleanableToDirty",
			initialNodeState:  models.NodeCleanable,
			expectedNodeState: models.NodeDirty,
			flags:             &models.NodePublicationStateFlags{OrchestratorReady: new(false), AdministratorReady: new(false)},
		},
		{
			name:              "dirtyToCleanable",
			initialNodeState:  models.NodeDirty,
			expectedNodeState: models.NodeCleanable,
			flags:             &models.NodePublicationStateFlags{OrchestratorReady: new(true), AdministratorReady: new(true)},
		},
		{
			name:              "notReadyStayDirty",
			initialNodeState:  models.NodeDirty,
			expectedNodeState: models.NodeDirty,
			flags:             &models.NodePublicationStateFlags{OrchestratorReady: new(false), AdministratorReady: new(true)},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

			orchestrator := getOrchestrator(t, false)
			orchestrator.storeClient = mockStoreClient

			node := &models.Node{
				Name:             nodeName,
				IQN:              "myIQN",
				IPs:              []string{"1.1.1.1", "2.2.2.2"},
				TopologyLabels:   map[string]string{"topology.kubernetes.io/region": "Region1"},
				Deleted:          false,
				PublicationState: test.initialNodeState,
			}
			orchestrator.nodes.Set(node.Name, node)

			if test.initialNodeState != test.expectedNodeState {
				mockStoreClient.EXPECT().AddOrUpdateNode(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			}

			result := orchestrator.UpdateNode(ctx(), nodeName, test.flags)

			assert.Nil(t, result, "UpdateNode failed")
			updatedNode, _ := orchestrator.GetNode(ctx(), nodeName)
			assert.Equal(t, test.expectedNodeState, updatedNode.PublicationState, "Unexpected node state")
		})
	}
}

func TestUpdateNode_BootstrapError(t *testing.T) {
	orchestrator := getOrchestrator(t, false)

	expectedError := errors.New("bootstrap_error")
	orchestrator.bootstrapError = expectedError

	result := orchestrator.UpdateNode(ctx(), "testNode1",
		&models.NodePublicationStateFlags{OrchestratorReady: new(false)})

	assert.Equal(t, expectedError, result, "UpdateNode did not return bootstrap error")
}

func TestUpdateNode_NodeNotFound(t *testing.T) {
	orchestrator := getOrchestrator(t, false)

	result := orchestrator.UpdateNode(ctx(), "testNode1",
		&models.NodePublicationStateFlags{OrchestratorReady: new(false)})

	assert.True(t, errors.IsNotFoundError(result), "UpdateNode did not fail")
}

func TestUpdateNode_NodeStoreUpdateFailed(t *testing.T) {
	node1 := &models.Node{
		Name:             "testNode1",
		IQN:              "myIQN2",
		IPs:              []string{"1.1.1.1", "2.2.2.2"},
		TopologyLabels:   map[string]string{"topology.kubernetes.io/region": "Region1"},
		Deleted:          false,
		PublicationState: models.NodeClean,
	}
	expectedError := errors.New("failure")
	flags := &models.NodePublicationStateFlags{
		OrchestratorReady:  new(false),
		AdministratorReady: new(false),
	}

	mockCtrl := gomock.NewController(t)
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	orchestrator := getOrchestrator(t, false)
	orchestrator.storeClient = mockStoreClient

	mockStoreClient.EXPECT().AddOrUpdateNode(gomock.Any(), gomock.Any()).Return(nil).Times(1)
	mockStoreClient.EXPECT().AddOrUpdateNode(gomock.Any(), gomock.Any()).Return(expectedError).Times(1)

	_ = orchestrator.AddNode(ctx(), node1, nil)

	result := orchestrator.UpdateNode(ctx(), "testNode1", flags)
	assert.NotNil(t, result, "UpdateNode failed")

	updatedNode1, _ := orchestrator.GetNode(ctx(), "testNode1")
	assert.Equal(t, updatedNode1.PublicationState, models.NodeDirty, "Node not dirty")
}

func TestGetNode(t *testing.T) {
	orchestrator := getOrchestrator(t, false)
	expectedNode := &models.Node{
		Name:           "testNode",
		IQN:            "myIQN",
		IPs:            []string{"1.1.1.1", "2.2.2.2"},
		TopologyLabels: map[string]string{"topology.kubernetes.io/region": "Region1"},
		Deleted:        false,
	}
	unexpectedNode := &models.Node{
		Name:           "testNode2",
		IQN:            "myOtherIQN",
		IPs:            []string{"3.3.3.3", "4.4.4.4"},
		TopologyLabels: map[string]string{"topology.kubernetes.io/region": "Region2"},
		Deleted:        false,
	}
	orchestrator.nodes.Set(expectedNode.Name, expectedNode)
	orchestrator.nodes.Set(unexpectedNode.Name, unexpectedNode)

	actualNode, err := orchestrator.GetNode(ctx(), expectedNode.Name)
	if err != nil {
		t.Errorf("error getting node; %v", err)
	}

	expectedExternalNode := expectedNode.ConstructExternal()

	assert.Equalf(t, expectedExternalNode, actualNode,
		"Did not get expected node back; expected %+v, got %+v", expectedExternalNode, actualNode)
}

func TestListNodes(t *testing.T) {
	orchestrator := getOrchestrator(t, false)
	expectedNode1 := &models.Node{
		Name:    "testNode",
		IQN:     "myIQN",
		IPs:     []string{"1.1.1.1", "2.2.2.2"},
		Deleted: false,
	}
	expectedNode2 := &models.Node{
		Name:    "testNode2",
		IQN:     "myOtherIQN",
		IPs:     []string{"3.3.3.3", "4.4.4.4"},
		Deleted: false,
	}
	orchestrator.nodes.Set(expectedNode1.Name, expectedNode1)
	orchestrator.nodes.Set(expectedNode2.Name, expectedNode2)
	expectedNodes := []*models.Node{expectedNode1, expectedNode2}

	actualNodes, err := orchestrator.ListNodes(ctx())
	if err != nil {
		t.Errorf("error listing nodes; %v", err)
	}

	expectedExternalNodes := make([]*models.NodeExternal, 0, len(expectedNodes))
	for _, n := range expectedNodes {
		expectedExternalNodes = append(expectedExternalNodes, n.ConstructExternal())
	}

	assert.ElementsMatchf(t, actualNodes, expectedExternalNodes,
		"node list values do not match; expected %v, found %v", expectedExternalNodes, actualNodes)
}

func TestDeleteNode(t *testing.T) {
	orchestrator := getOrchestrator(t, false)
	initialNode := &models.Node{
		Name:    "testNode",
		IQN:     "myIQN",
		IPs:     []string{"1.1.1.1", "2.2.2.2"},
		Deleted: false,
	}
	orchestrator.nodes.Set(initialNode.Name, initialNode)

	if err := orchestrator.DeleteNode(ctx(), initialNode.Name); err != nil {
		t.Errorf("error deleting node; %v", err)
	}

	if n := orchestrator.nodes.Get(initialNode.Name); n != nil {
		t.Errorf("node was not properly deleted")
	}
}

// TestDeleteNode_SoftDeleteUpdatesCacheDeletedFlag verifies that when a node is
// soft-deleted (marked Deleted=true because it still has volume publications),
// the in-memory cache is updated with the Deleted flag.
func TestDeleteNode_SoftDeleteUpdatesCacheDeletedFlag(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient

	nodeName := "test-node-1"
	volumeName := "test-vol-1"

	// Set up a node.
	o.nodes.Set(nodeName, &models.Node{
		Name:    nodeName,
		IPs:     []string{"10.0.0.1"},
		Deleted: false,
	})

	// Set up a volume publication so DeleteNode takes the soft-delete path.
	err := o.volumePublications.Set(volumeName, nodeName, &models.VolumePublication{
		NodeName:   nodeName,
		VolumeName: volumeName,
	})
	assert.NoError(t, err)

	// Mock: AddOrUpdateNode is called to persist the soft-delete.
	mockStoreClient.EXPECT().AddOrUpdateNode(gomock.Any(), gomock.Any()).Return(nil)

	// Act: Delete the node while it still has publications -> soft-delete.
	err = o.DeleteNode(ctx(), nodeName)
	assert.NoError(t, err)

	// Assert: Node should still be in cache (not hard-deleted).
	node := o.nodes.Get(nodeName)
	assert.NotNil(t, node, "Node should still be in cache after soft-delete")

	// Assert: The Deleted flag in the cache MUST be true.
	// NodeCache.Get() returns a deep copy.
	// DeleteNode was modifying the copy and persisting to store, but never
	// calling o.nodes.Set() to update the cache. So the cache still had Deleted=false.
	assert.True(t, node.Deleted,
		"Node in cache should have Deleted=true after soft-delete; "+
			"if this fails, the cache was not updated")
}

// TestDeleteNode_SoftDeletedNodeCleanedUpAfterLastUnpublish verifies the full
// end-to-end flow: when a node is soft-deleted and then all its volumes are
// unpublished, the tridentNode CR (and cache entry) should be cleaned up.
func TestDeleteNode_SoftDeletedNodeCleanedUpAfterLastUnpublish(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	backendUUID := "backend-uuid-1"
	nodeName := "test-node-1"
	volumeName := "test-vol-1"

	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient

	// Set up a node.
	o.nodes.Set(nodeName, &models.Node{
		Name:    nodeName,
		IPs:     []string{"10.0.0.1"},
		Deleted: false,
	})

	// Set up a volume.
	o.volumes = map[string]*storage.Volume{
		volumeName: {
			BackendUUID: backendUUID,
			Config:      &storage.VolumeConfig{Name: volumeName},
		},
	}

	// Set up a single volume publication.
	err := o.volumePublications.Set(volumeName, nodeName, &models.VolumePublication{
		NodeName:   nodeName,
		VolumeName: volumeName,
	})
	assert.NoError(t, err)

	// --- Step 1: Delete the node (soft-delete because publication exists) ---
	// Note: Don't add the mock backend to o.backends yet, because DeleteNode calls
	// updateMetrics() which would call backend methods we don't want to mock here.
	mockStoreClient.EXPECT().AddOrUpdateNode(gomock.Any(), gomock.Any()).Return(nil)

	err = o.DeleteNode(ctx(), nodeName)
	assert.NoError(t, err)

	// Node should still exist in cache (soft-deleted).
	node := o.nodes.Get(nodeName)
	assert.NotNil(t, node, "Node should still be in cache after soft-delete")

	// --- Step 2: Unpublish the last volume from the soft-deleted node ---
	// Now add the backend (needed for the unpublish flow).
	o.backends[backendUUID] = mockBackend

	// Mock expectations for the unpublish flow.
	mockBackend.EXPECT().UnpublishVolume(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	mockStoreClient.EXPECT().UpdateVolume(gomock.Any(), gomock.Any()).Return(nil)
	mockStoreClient.EXPECT().DeleteVolumePublication(gomock.Any(), gomock.Any()).Return(nil)

	// These are called by deleteNode() when the soft-deleted node is finally cleaned up.
	// We require exactly one call each to verify the persistent-store cleanup and
	// backend invalidation actually occur on the success path.
	nodeDeleted := false
	mockStoreClient.EXPECT().DeleteNode(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ *models.Node) error {
			nodeDeleted = true
			return nil
		}).Times(1)
	mockBackend.EXPECT().InvalidateNodeAccess().Times(1)

	err = o.unpublishVolume(coreCtx, volumeName, nodeName)
	assert.NoError(t, err)

	// Assert: deleteNode was called to remove the soft-deleted node from the persistent store.
	assert.True(t, nodeDeleted,
		"storeClient.DeleteNode should have been called to clean up the soft-deleted node")

	// Assert: The node should now be fully removed from cache.
	node = o.nodes.Get(nodeName)
	assert.Nil(t, node,
		"Node should be removed from cache after last volume is unpublished from soft-deleted node")
}

// TestDeleteNode_ReRegisteredNodeSurvivesStalePublicationUnpublish verifies that when a
// soft-deleted node re-registers before its stale publications are unpublished, the node
// is not hard-deleted when the final publication is removed.
func TestDeleteNode_ReRegisteredNodeSurvivesStalePublicationUnpublish_Legacy(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	backendUUID := "backend-uuid-1"
	nodeName := "test-node-1"
	volumeName := "test-vol-1"

	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient

	o.nodes.Set(nodeName, &models.Node{
		Name:    nodeName,
		IPs:     []string{"10.0.0.1"},
		Deleted: false,
	})

	o.volumes = map[string]*storage.Volume{
		volumeName: {
			BackendUUID: backendUUID,
			Config:      &storage.VolumeConfig{Name: volumeName},
		},
	}

	err := o.volumePublications.Set(volumeName, nodeName, &models.VolumePublication{
		NodeName:   nodeName,
		VolumeName: volumeName,
	})
	assert.NoError(t, err)

	// Step 1: Delete the node (soft-delete because publication exists).
	mockStoreClient.EXPECT().AddOrUpdateNode(gomock.Any(), gomock.Any()).Return(nil).Times(1)

	err = o.DeleteNode(ctx(), nodeName)
	assert.NoError(t, err)

	node := o.nodes.Get(nodeName)
	assert.NotNil(t, node, "Node should still be in cache after soft-delete")
	assert.True(t, node.Deleted)

	// Step 2: Re-register the node (simulates worker rejoining the cluster).
	mockStoreClient.EXPECT().AddOrUpdateNode(gomock.Any(), gomock.Any()).Return(nil).Times(1)

	err = o.AddNode(ctx(), &models.Node{Name: nodeName, IPs: []string{"10.0.0.1"}}, nil)
	assert.NoError(t, err)

	node = o.nodes.Get(nodeName)
	assert.NotNil(t, node)
	assert.False(t, node.Deleted, "Re-registration should clear the soft-delete tombstone")

	// Step 3: Unpublish the stale publication from the re-registered node.
	o.backends[backendUUID] = mockBackend

	mockBackend.EXPECT().UnpublishVolume(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	mockStoreClient.EXPECT().UpdateVolume(gomock.Any(), gomock.Any()).Return(nil)
	mockStoreClient.EXPECT().DeleteVolumePublication(gomock.Any(), gomock.Any()).Return(nil)
	mockStoreClient.EXPECT().DeleteNode(gomock.Any(), gomock.Any()).Times(0)

	err = o.unpublishVolume(coreCtx, volumeName, nodeName)
	assert.NoError(t, err)

	node = o.nodes.Get(nodeName)
	assert.NotNil(t, node,
		"Node should survive stale publication unpublish after re-registration")
	assert.False(t, node.Deleted)
}

func TestSnapshotVolumes(t *testing.T) {
	mockPools := tu.GetFakePools()
	orchestrator := getOrchestrator(t, false)

	errored := false
	for _, c := range []struct {
		name      string
		protocol  config.Protocol
		poolNames []string
	}{
		{
			name:      "fast-a",
			protocol:  config.File,
			poolNames: []string{tu.FastSmall, tu.FastThinOnly},
		},
		{
			name:      "fast-b",
			protocol:  config.File,
			poolNames: []string{tu.FastThinOnly, tu.FastUniqueAttr},
		},
		{
			name:      "slow-file",
			protocol:  config.File,
			poolNames: []string{tu.SlowNoSnapshots, tu.SlowSnapshots},
		},
		{
			name:      "slow-block",
			protocol:  config.Block,
			poolNames: []string{tu.SlowNoSnapshots, tu.SlowSnapshots, tu.MediumOverlap},
		},
	} {
		pools := make(map[string]*fake.StoragePool, len(c.poolNames))
		for _, poolName := range c.poolNames {
			pools[poolName] = mockPools[poolName]
		}
		cfg, err := fakedriver.NewFakeStorageDriverConfigJSON(c.name, c.protocol, pools, make([]fake.Volume, 0))
		if err != nil {
			t.Fatalf("Unable to generate cfg JSON for %s: %v", c.name, err)
		}
		_, err = orchestrator.AddBackend(ctx(), cfg, "")
		if err != nil {
			t.Errorf("Unable to add backend %s: %v", c.name, err)
			errored = true
		}
		orchestrator.mutex.Lock()
		backend, err := orchestrator.getBackendByBackendName(c.name)
		if err != nil {
			t.Fatalf("Backend %s not stored in orchestrator", c.name)
		}
		persistentBackend, err := orchestrator.storeClient.GetBackend(ctx(), c.name)
		if err != nil {
			t.Fatalf("Unable to get backend %s from persistent store: %v", c.name, err)
		} else if !reflect.DeepEqual(
			backend.ConstructPersistent(ctx()),
			persistentBackend,
		) {
			t.Error("Wrong data stored for backend ", c.name)
		}
		orchestrator.mutex.Unlock()
	}
	if errored {
		t.Fatal("Failed to add all backends; aborting remaining tests.")
	}

	// Add storage classes
	storageClasses := []storageClassTest{
		{
			config: &storageclass.Config{
				Name: "slow",
				Attributes: map[string]sa.Request{
					sa.IOPS:             sa.NewIntRequest(40),
					sa.Snapshots:        sa.NewBoolRequest(true),
					sa.ProvisioningType: sa.NewStringRequest("thin"),
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "slow-file", Pool: tu.SlowSnapshots},
				{Backend: "slow-block", Pool: tu.SlowSnapshots},
			},
		},
		{
			config: &storageclass.Config{
				Name: "fast",
				Attributes: map[string]sa.Request{
					sa.IOPS:             sa.NewIntRequest(2000),
					sa.Snapshots:        sa.NewBoolRequest(true),
					sa.ProvisioningType: sa.NewStringRequest("thin"),
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastUniqueAttr},
			},
		},
	}
	for _, s := range storageClasses {
		_, err := orchestrator.AddStorageClass(ctx(), s.config)
		if err != nil {
			t.Errorf("Unable to add storage class %s: %v", s.config.Name, err)
			continue
		}
		validateStorageClass(t, orchestrator, s.config.Name, s.expected)
	}

	for _, s := range []struct {
		name            string
		config          *storage.VolumeConfig
		expectedSuccess bool
		expectedMatches []*tu.PoolMatch
	}{
		{
			name:            "file",
			config:          tu.GenerateVolumeConfig("file", 1, "fast", config.File),
			expectedSuccess: true,
			expectedMatches: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastThinOnly},
				{Backend: "fast-b", Pool: tu.FastUniqueAttr},
			},
		},
		{
			name:            "block",
			config:          tu.GenerateVolumeConfig("block", 1, "slow", config.Block),
			expectedSuccess: true,
			expectedMatches: []*tu.PoolMatch{
				{Backend: "slow-block", Pool: tu.SlowSnapshots},
				{Backend: "slow-block", Pool: tu.SlowSnapshots},
			},
		},
	} {
		// Create the source volume
		_, err := orchestrator.AddVolume(ctx(), s.config)
		if err != nil {
			t.Errorf("%s: could not add volume: %v", s.name, err)
			continue
		}

		orchestrator.mutex.Lock()
		volume, found := orchestrator.volumes[s.config.Name]
		if s.expectedSuccess && !found {
			t.Errorf("%s: did not get volume where expected.", s.name)
			continue
		}
		orchestrator.mutex.Unlock()

		// Now take a snapshot and ensure everything looks fine
		snapshotName := "snapshot-" + uuid.New().String()
		snapshotConfig := &storage.SnapshotConfig{
			Version:    config.OrchestratorAPIVersion,
			Name:       snapshotName,
			VolumeName: volume.Config.Name,
		}
		snapshotExternal, err := orchestrator.CreateSnapshot(ctx(), snapshotConfig)
		if err != nil {
			t.Fatalf("%s: got unexpected error creating snapshot: %v", s.name, err)
		}

		orchestrator.mutex.Lock()
		// Snapshot should be registered in the store
		persistentSnapshot, err := orchestrator.storeClient.GetSnapshot(ctx(), volume.Config.Name, snapshotName)
		if err != nil {
			t.Errorf("%s: unable to communicate with backing store: %v", snapshotName, err)
		}
		persistentSnapshotExternal := persistentSnapshot.ConstructExternal()
		if !reflect.DeepEqual(persistentSnapshotExternal, snapshotExternal) {
			t.Errorf(
				"%s: external snapshot %s stored in backend does not match created snapshot.",
				snapshotName, persistentSnapshot.Config.Name,
			)
			externalSnapshotJSON, err := json.Marshal(persistentSnapshotExternal)
			if err != nil {
				t.Fatal("Unable to remarshal JSON: ", err)
			}
			origSnapshotJSON, err := json.Marshal(snapshotExternal)
			if err != nil {
				t.Fatal("Unable to remarshal JSON: ", err)
			}
			t.Logf("\tExpected: %s\n\tGot: %s\n", string(externalSnapshotJSON), string(origSnapshotJSON))
		}
		orchestrator.mutex.Unlock()

		err = orchestrator.DeleteSnapshot(ctx(), volume.Config.Name, snapshotName)
		if err != nil {
			t.Fatalf("%s: got unexpected error deleting snapshot: %v", s.name, err)
		}

		orchestrator.mutex.Lock()
		// Snapshot should not be registered in the store
		persistentSnapshot, err = orchestrator.storeClient.GetSnapshot(ctx(), volume.Config.Name, snapshotName)
		if err != nil && !persistentstore.MatchKeyNotFoundErr(err) {
			t.Errorf("%s: unable to communicate with backing store: %v", snapshotName, err)
		}
		if persistentSnapshot != nil {
			t.Errorf("%s: got snapshot when not expected.", snapshotName)
			continue
		}
		orchestrator.mutex.Unlock()
	}

	cleanup(t, orchestrator)
}

func TestGroupSnapshotVolumes(t *testing.T) {
	mockPools := tu.GetFakePools()
	orchestrator := getOrchestrator(t, false)

	groupID := fmt.Sprintf("groupsnapshot-%s", uuid.New().String())
	sourceVolumeIDs := make([]string, 0)

	errored := false
	for _, c := range []struct {
		name      string
		protocol  config.Protocol
		poolNames []string
	}{
		{
			name:      "fast-a",
			protocol:  config.File,
			poolNames: []string{tu.FastSmall, tu.FastThinOnly},
		},
	} {
		pools := make(map[string]*fake.StoragePool, len(c.poolNames))
		for _, poolName := range c.poolNames {
			pools[poolName] = mockPools[poolName]
		}
		cfg, err := fakedriver.NewFakeStorageDriverConfigJSON(c.name, c.protocol, pools, make([]fake.Volume, 0))
		if err != nil {
			t.Fatalf("Unable to generate cfg JSON for %s: %v", c.name, err)
		}
		_, err = orchestrator.AddBackend(ctx(), cfg, "")
		if err != nil {
			t.Errorf("Unable to add backend %s: %v", c.name, err)
			errored = true
		}
		orchestrator.mutex.Lock()
		backend, err := orchestrator.getBackendByBackendName(c.name)
		if err != nil {
			t.Fatalf("Backend %s not stored in orchestrator", c.name)
		}
		persistentBackend, err := orchestrator.storeClient.GetBackend(ctx(), c.name)
		if err != nil {
			t.Fatalf("Unable to get backend %s from persistent store: %v", c.name, err)
		} else if !reflect.DeepEqual(
			backend.ConstructPersistent(ctx()),
			persistentBackend,
		) {
			t.Error("Wrong data stored for backend ", c.name)
		}
		orchestrator.mutex.Unlock()
	}
	if errored {
		t.Fatal("Failed to add all backends; aborting remaining tests.")
	}

	// Add storage classes.
	storageClasses := []storageClassTest{
		{
			config: &storageclass.Config{
				Name: "fast",
				Attributes: map[string]sa.Request{
					sa.IOPS:             sa.NewIntRequest(2000),
					sa.Snapshots:        sa.NewBoolRequest(true),
					sa.ProvisioningType: sa.NewStringRequest("thin"),
				},
			},
			expected: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
			},
		},
	}
	for _, s := range storageClasses {
		_, err := orchestrator.AddStorageClass(ctx(), s.config)
		if err != nil {
			t.Errorf("Unable to add storage class %s: %v", s.config.Name, err)
			continue
		}
		validateStorageClass(t, orchestrator, s.config.Name, s.expected)
	}

	for _, s := range []struct {
		name            string
		config          *storage.VolumeConfig
		expectedSuccess bool
		expectedMatches []*tu.PoolMatch
	}{
		{
			name:            "pvc1",
			config:          tu.GenerateVolumeConfig("pvc1", 1, "fast", config.File),
			expectedSuccess: true,
			expectedMatches: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
			},
		},
		{
			name:            "pvc2",
			config:          tu.GenerateVolumeConfig("pvc2", 1, "fast", config.File),
			expectedSuccess: true,
			expectedMatches: []*tu.PoolMatch{
				{Backend: "fast-a", Pool: tu.FastSmall},
				{Backend: "fast-a", Pool: tu.FastThinOnly},
			},
		},
	} {
		// Create the source volumes.
		_, err := orchestrator.AddVolume(ctx(), s.config)
		if err != nil {
			t.Errorf("%s: could not add volume: %v", s.name, err)
			continue
		}

		orchestrator.mutex.Lock()
		volume, found := orchestrator.volumes[s.config.Name]
		if s.expectedSuccess && !found {
			t.Errorf("%s: did not get volume where expected.", s.name)
			continue
		}
		sourceVolumeIDs = append(sourceVolumeIDs, volume.Config.Name)
		orchestrator.mutex.Unlock()
	}

	// Now take a group snapshot and ensure everything looks fine.
	groupSnapshotConfig := &storage.GroupSnapshotConfig{
		Name:        groupID,
		VolumeNames: sourceVolumeIDs,
	}
	groupSnapshotExternal, err := orchestrator.CreateGroupSnapshot(ctx(), groupSnapshotConfig)
	if err != nil {
		t.Fatalf("%s: got unexpected error creating group snapshot: %v", groupID, err)
	}

	// Group snapshot should be in cache.
	_, found := orchestrator.groupSnapshots[groupSnapshotExternal.ID()]
	if !found {
		t.Errorf("%s: did not get group snapshot where expected.", groupID)
	}

	// All constituent snapshots should exist.
	orchestrator.mutex.Lock()
	for _, snapshotID := range groupSnapshotExternal.GetSnapshotIDs() {
		volumeName, snapName, err := storage.ParseSnapshotID(snapshotID)
		assert.NoError(t, err)

		// Get each snapshot from the store.
		persistentSnapshot, err := orchestrator.storeClient.GetSnapshot(ctx(), volumeName, snapName)
		if err != nil {
			t.Errorf("%s: unable to communicate with backing store: %v", snapName, err)
		}
		assert.NotNil(t, persistentSnapshot, "snapshot should not be nil")
	}
	orchestrator.mutex.Unlock()

	// Delete the group snapshot.
	err = orchestrator.DeleteGroupSnapshot(ctx(), groupSnapshotExternal.ID())
	if err != nil {
		t.Fatalf("%s: got unexpected error deleting group snapshot: %v", groupID, err)
	}

	// Group snapshot should no longer be in cache.
	_, found = orchestrator.groupSnapshots[groupSnapshotExternal.ID()]
	if found {
		t.Errorf("%s: group snapshot found where no longer expected.", groupID)
	}

	// Constituent snapshots should no longer exist.
	orchestrator.mutex.Lock()
	for _, snapshotID := range groupSnapshotExternal.GetSnapshotIDs() {
		volumeName, snapName, err := storage.ParseSnapshotID(snapshotID)
		assert.NoError(t, err)

		// Get each snapshot from the store.
		persistentSnapshot, err := orchestrator.storeClient.GetSnapshot(ctx(), volumeName, snapName)
		assert.Error(t, err)              // Not Found or Unable to find key errors.
		assert.Nil(t, persistentSnapshot) // persisted snapshot should always be nil here.

		// Double-check the cache does not have the constituent snapshots.
		_, found := orchestrator.snapshots[snapshotID]
		assert.False(t, found)
	}
	orchestrator.mutex.Unlock()

	cleanup(t, orchestrator)
}

func TestAddStorageClass(t *testing.T) {
	orchestrator := getOrchestrator(t, false)
	defer cleanup(t, orchestrator)

	storageClassConfig := &storageclass.Config{
		Name: "test-storage-class",
		Attributes: map[string]sa.Request{
			sa.IOPS: sa.NewIntRequest(1000),
		},
	}

	// First add should work
	storageClassExt, err := orchestrator.AddStorageClass(ctx(), storageClassConfig)
	if err != nil {
		t.Errorf("Failed to add storage class: %v", err)
	}

	if _, ok := orchestrator.storageClasses[storageClassExt.GetName()]; !ok {
		t.Errorf("Storage class %s not found in orchestrator", storageClassExt.GetName())
	}

	// Second add should fail
	storageClassExt, err = orchestrator.AddStorageClass(ctx(), storageClassConfig)

	assert.Nil(t, storageClassExt, "Value should be nil")
	assert.Error(t, err, "Add should have failed")
}

func TestAddStorageClass_PersistentStoreError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	orchestrator := newTestTridentOrchestrator(t, mockStoreClient)
	orchestrator.bootstrapped = true
	orchestrator.bootstrapError = nil

	mockStoreClient.EXPECT().AddBackend(gomock.Any(), gomock.Any()).Return(nil)
	mockStoreClient.EXPECT().AddStorageClass(gomock.Any(), gomock.Any()).Return(errors.New("failed"))

	// Add backend with two pools
	mockPools := tu.GetFakePools()
	pools := map[string]*fake.StoragePool{
		"fast-small":     mockPools[tu.FastSmall],
		"slow-snapshots": mockPools[tu.SlowSnapshots],
	}
	cfg, err := fakedriver.NewFakeStorageDriverConfigJSON("backendWithTwoPools", config.File, pools, make([]fake.Volume, 0))
	if err != nil {
		t.Fatalf("Unable to generate cfg JSON: %v", err)
	}
	_, err = orchestrator.AddBackend(ctx(), cfg, "")
	if err != nil {
		t.Fatalf("Unable to add backend: %v", err)
	}

	// Add initial storage class
	initialStorageClassConfig := &storageclass.Config{
		Name: "initial-storage-class",
		Attributes: map[string]sa.Request{
			sa.IOPS: sa.NewIntRequest(2000),
		},
	}
	_, err = orchestrator.AddStorageClass(ctx(), initialStorageClassConfig)
	assert.Error(t, err, "AddStorageClass should have failed")
}

func TestUpdateStorageClass(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	orchestrator := newTestTridentOrchestrator(t, mockStoreClient)
	orchestrator.bootstrapError = nil

	// Test 1: Update existing storage class
	scConfig := &storageclass.Config{Name: "testSC"}
	sc := storageclass.New(scConfig)
	orchestrator.storageClasses[sc.GetName()] = sc

	mockStoreClient.EXPECT().UpdateStorageClass(gomock.Any(), sc).Return(nil).Times(1)
	_, err := orchestrator.UpdateStorageClass(ctx(), scConfig)
	assert.NoError(t, err, "should not return an error when updating an existing storage class")

	// Test 2: Update non-existing storage class
	scConfig = &storageclass.Config{Name: "nonExistentSC"}
	_, err = orchestrator.UpdateStorageClass(ctx(), scConfig)
	assert.Error(t, err, "should return an error when updating a non-existing storage class")

	// Test 3: Error updating storage class in store
	scConfig = &storageclass.Config{Name: "testSC"}
	sc = storageclass.New(scConfig)
	orchestrator.storageClasses[sc.GetName()] = sc

	mockStoreClient.EXPECT().UpdateStorageClass(gomock.Any(), sc).Return(fmt.Errorf("store error")).Times(1)
	_, err = orchestrator.UpdateStorageClass(ctx(), scConfig)
	assert.Error(t, err, "should return an error when store client fails to update storage class")
}

func TestUpdateStorageClassWithBackends(t *testing.T) {
	// Ensure backend-to-storageclass mapping is updated

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	orchestrator := newTestTridentOrchestrator(t, mockStoreClient)
	orchestrator.bootstrapped = true
	orchestrator.bootstrapError = nil

	mockStoreClient.EXPECT().AddBackend(gomock.Any(), gomock.Any()).Return(nil)
	mockStoreClient.EXPECT().AddStorageClass(gomock.Any(), gomock.Any()).Return(nil)
	mockStoreClient.EXPECT().UpdateStorageClass(gomock.Any(), gomock.Any()).Return(nil)

	// Add backend with two pools
	mockPools := tu.GetFakePools()
	pools := map[string]*fake.StoragePool{
		"fast-small":     mockPools[tu.FastSmall],
		"slow-snapshots": mockPools[tu.SlowSnapshots],
	}
	cfg, err := fakedriver.NewFakeStorageDriverConfigJSON("backendWithTwoPools", config.File, pools, make([]fake.Volume, 0))
	if err != nil {
		t.Fatalf("Unable to generate cfg JSON: %v", err)
	}
	_, err = orchestrator.AddBackend(ctx(), cfg, "")
	if err != nil {
		t.Fatalf("Unable to add backend: %v", err)
	}

	// Add initial storage class
	initialStorageClassConfig := &storageclass.Config{
		Name: "initial-storage-class",
		Attributes: map[string]sa.Request{
			sa.IOPS: sa.NewIntRequest(2000),
		},
	}
	_, err = orchestrator.AddStorageClass(ctx(), initialStorageClassConfig)
	if err != nil {
		t.Fatalf("Unable to add initial storage class: %v", err)
	}

	// Validate initial storage class matches pool1
	mockStoreClient.EXPECT().GetStorageClass(gomock.Any(), gomock.Any()).Return(
		orchestrator.storageClasses["initial-storage-class"].ConstructPersistent(), nil)

	validateStorageClass(t, orchestrator, initialStorageClassConfig.Name, []*tu.PoolMatch{
		{Backend: "backendWithTwoPools", Pool: tu.FastSmall},
	})

	// Update storage class to match pool2
	updatedStorageClassConfig := &storageclass.Config{
		Name: "initial-storage-class",
		Attributes: map[string]sa.Request{
			sa.IOPS: sa.NewIntRequest(40),
		},
	}
	_, err = orchestrator.UpdateStorageClass(ctx(), updatedStorageClassConfig)
	if err != nil {
		t.Fatalf("Unable to update storage class: %v", err)
	}

	// Validate updated storage class matches pool2
	mockStoreClient.EXPECT().GetStorageClass(gomock.Any(), gomock.Any()).Return(
		orchestrator.storageClasses["initial-storage-class"].ConstructPersistent(), nil)

	validateStorageClass(t, orchestrator, updatedStorageClassConfig.Name, []*tu.PoolMatch{
		{Backend: "backendWithTwoPools", Pool: tu.SlowSnapshots},
	})
}

func TestUpdateStorageClassWithBackends_PersistentStoreError(t *testing.T) {
	// Ensure backend-to-storageclass mapping is not updated if persistent store update fails
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	orchestrator := newTestTridentOrchestrator(t, mockStoreClient)
	orchestrator.bootstrapped = true
	orchestrator.bootstrapError = nil

	mockStoreClient.EXPECT().AddBackend(gomock.Any(), gomock.Any()).Return(nil)
	mockStoreClient.EXPECT().AddStorageClass(gomock.Any(), gomock.Any()).Return(nil)
	mockStoreClient.EXPECT().UpdateStorageClass(gomock.Any(), gomock.Any()).Return(errors.New("failed"))

	// Add backend with two pools
	mockPools := tu.GetFakePools()
	pools := map[string]*fake.StoragePool{
		"fast-small":     mockPools[tu.FastSmall],
		"slow-snapshots": mockPools[tu.SlowSnapshots],
	}
	cfg, err := fakedriver.NewFakeStorageDriverConfigJSON("backendWithTwoPools", config.File, pools, make([]fake.Volume, 0))
	if err != nil {
		t.Fatalf("Unable to generate cfg JSON: %v", err)
	}
	_, err = orchestrator.AddBackend(ctx(), cfg, "")
	if err != nil {
		t.Fatalf("Unable to add backend: %v", err)
	}

	// Add initial storage class
	initialStorageClassConfig := &storageclass.Config{
		Name: "initial-storage-class",
		Attributes: map[string]sa.Request{
			sa.IOPS: sa.NewIntRequest(2000),
		},
	}
	_, err = orchestrator.AddStorageClass(ctx(), initialStorageClassConfig)
	if err != nil {
		t.Fatalf("Unable to add initial storage class: %v", err)
	}

	// Validate initial storage class matches pool1
	mockStoreClient.EXPECT().GetStorageClass(gomock.Any(), gomock.Any()).Return(
		orchestrator.storageClasses["initial-storage-class"].ConstructPersistent(), nil)

	validateStorageClass(t, orchestrator, initialStorageClassConfig.Name, []*tu.PoolMatch{
		{Backend: "backendWithTwoPools", Pool: tu.FastSmall},
	})

	// Update storage class to match pool2
	updatedStorageClassConfig := &storageclass.Config{
		Name: "initial-storage-class",
		Attributes: map[string]sa.Request{
			sa.IOPS: sa.NewIntRequest(40),
		},
	}
	_, err = orchestrator.UpdateStorageClass(ctx(), updatedStorageClassConfig)
	assert.Error(t, err, "UpdateStorageClass should have failed")

	// Validate storage class still matches pool1
	mockStoreClient.EXPECT().GetStorageClass(gomock.Any(), gomock.Any()).Return(
		orchestrator.storageClasses["initial-storage-class"].ConstructPersistent(), nil)

	validateStorageClass(t, orchestrator, updatedStorageClassConfig.Name, []*tu.PoolMatch{
		{Backend: "backendWithTwoPools", Pool: tu.FastSmall},
	})
}

func TestGetBackend(t *testing.T) {
	// Boilerplate mocking code
	mockCtrl := gomock.NewController(t)

	// Set fake values
	backendName := "foobar"
	backendUUID := "1234"
	// Create the expected return object
	expectedBackendExternal := &storage.BackendExternal{
		Name:        backendName,
		BackendUUID: backendUUID,
	}

	// Create a mocked backend
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	// Set backend behavior we don't care about for this testcase
	mockBackend.EXPECT().Name().Return(backendName).AnyTimes()        // Always return the fake name
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes() // Always return the fake uuid
	// Set backend behavior we do care about for this testcase
	mockBackend.EXPECT().ConstructExternal(gomock.Any()).Return(expectedBackendExternal) // Return the expected object

	// Create an instance of the orchestrator
	orchestrator := getOrchestrator(t, false)
	// Add the mocked backend to the orchestrator
	orchestrator.backends[backendUUID] = mockBackend

	// Run the test
	actualBackendExternal, err := orchestrator.GetBackend(ctx(), backendName)

	// Verify the results
	assert.Nilf(t, err, "Error getting backend; %v", err)
	assert.Equal(t, expectedBackendExternal, actualBackendExternal, "Did not get the expected backend object")
}

func TestGetBackendByBackendUUID(t *testing.T) {
	// Boilerplate mocking code
	mockCtrl := gomock.NewController(t)

	// Set fake values
	backendName := "foobar"
	backendUUID := "1234"
	// Create the expected return object
	expectedBackendExternal := &storage.BackendExternal{
		Name:        backendName,
		BackendUUID: backendUUID,
	}

	// Create mocked backend that returns the expected object
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockBackend.EXPECT().ConstructExternal(gomock.Any()).Times(1).Return(expectedBackendExternal)

	// Create an instance of the orchestrator
	orchestrator := getOrchestrator(t, false)
	// Add the mocked backend to the orchestrator
	orchestrator.backends[backendUUID] = mockBackend

	// Run the test
	actualBackendExternal, err := orchestrator.GetBackendByBackendUUID(ctx(), backendUUID)

	// Verify the results
	assert.Nilf(t, err, "Error getting backend; %v", err)
	assert.Equal(t, expectedBackendExternal, actualBackendExternal, "Did not get the expected backend object")
}

func TestListBackends(t *testing.T) {
	// Boilerplate mocking code
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	// Create list of 2 fake objects that we expect to be returned
	expectedBackendExternal1 := &storage.BackendExternal{
		Name:        "foo",
		BackendUUID: "12345",
	}
	expectedBackendExternal2 := &storage.BackendExternal{
		Name:        "bar",
		BackendUUID: "67890",
	}
	expectedBackendList := []*storage.BackendExternal{expectedBackendExternal1, expectedBackendExternal2}

	// Create 2 mocked backends that each return one of the expected fake objects when called
	mockBackend1 := mockstorage.NewMockBackend(mockCtrl)
	mockBackend1.EXPECT().ConstructExternal(gomock.Any()).Return(expectedBackendExternal1)
	mockBackend2 := mockstorage.NewMockBackend(mockCtrl)
	mockBackend2.EXPECT().ConstructExternal(gomock.Any()).Return(expectedBackendExternal2)

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked backends to the orchestrator
	orchestrator.backends[expectedBackendExternal1.BackendUUID] = mockBackend1
	orchestrator.backends[expectedBackendExternal2.BackendUUID] = mockBackend2

	// Perform the test
	actualBackendList, err := orchestrator.ListBackends(ctx())

	// Verify the results
	assert.Nilf(t, err, "Error listing backends; %v", err)
	assert.ElementsMatch(t, expectedBackendList, actualBackendList, "Did not get expected list of backends")
}

func TestDeleteBackend(t *testing.T) {
	// Boilerplate mocking code
	mockCtrl := gomock.NewController(t)

	// Set fake values
	backendName := "foobar"
	backendUUID := "1234"

	// Create a mocked storage backend
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	// Set backend behavior we don't care about for this testcase
	mockBackend.EXPECT().Name().Return(backendName).AnyTimes()           // Always return the fake name
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()    // Always return the fake UUID
	mockBackend.EXPECT().ConfigRef().Return("").AnyTimes()               // Always return an empty configRef
	mockBackend.EXPECT().GetDriverName().Return("baz").AnyTimes()        // Always return a fake driver name
	mockBackend.EXPECT().StoragePools().Return(new(sync.Map)).AnyTimes() // Always return an empty storage list
	mockBackend.EXPECT().HasVolumes().Return(false).AnyTimes()           // Always return no volumes
	// Set the backend behavior we do care about for this testcase
	mockBackend.EXPECT().SetState(storage.Deleting) // The backend should be set to deleting
	mockBackend.EXPECT().SetOnline(false)           // The backend should be set offline
	mockBackend.EXPECT().Terminate(gomock.Any())    // The backend should be terminated

	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	// Set the store client behavior we don't care about for this testcase
	mockStoreClient.EXPECT().GetVolumeTransactions(gomock.Any()).Return([]*storage.VolumeTransaction{}, nil).AnyTimes()
	// Set the store client behavior we do care about for this testcase
	mockStoreClient.EXPECT().DeleteBackend(gomock.Any(), mockBackend).Return(nil)

	// Create an instance of the orchestrator for this test
	orchestrator := getOrchestrator(t, false)
	// Add the mocked objects to the orchestrator
	orchestrator.storeClient = mockStoreClient
	orchestrator.backends[backendUUID] = mockBackend

	// Perform the test
	err := orchestrator.DeleteBackend(ctx(), backendName)

	// Verify the results
	assert.Nilf(t, err, "Error getting backend; %v", err)
	_, ok := orchestrator.backends[backendUUID]
	assert.False(t, ok, "Backend was not properly deleted")
}

func TestPublishVolumeFailedToUpdatePersistentStore(t *testing.T) {
	config.CurrentDriverContext = config.ContextCSI
	defer func() { config.CurrentDriverContext = "" }()

	// Boilerplate mocking code
	mockCtrl := gomock.NewController(t)

	// Set fake values
	backendUUID := "1234"
	expectedError := fmt.Errorf("failure")

	// Create mocked backend that returns the expected object
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockBackend.EXPECT().CanEnablePublishEnforcement().Return(false)

	// Create a mocked persistent store client
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	mockStoreClient.EXPECT().AddVolumePublication(gomock.Any(), gomock.Any()).Return(expectedError)

	// Create an instance of the orchestrator
	orchestrator := getOrchestrator(t, false)
	orchestrator.storeClient = mockStoreClient
	// Add the mocked backend to the orchestrator
	orchestrator.backends[backendUUID] = mockBackend
	volConfig := tu.GenerateVolumeConfig("fake-volume", 1, "fast", config.File)
	orchestrator.volumes["fake-volume"] = &storage.Volume{BackendUUID: backendUUID, Config: volConfig}

	// Run the test
	err := orchestrator.PublishVolume(ctx(), "fake-volume", &models.VolumePublishInfo{})
	assert.Error(t, err, "Unexpected success publishing volume.")
}

func TestGetCHAP(t *testing.T) {
	// Boilerplate mocking code
	mockCtrl := gomock.NewController(t)

	// Set fake values
	backendUUID := "1234"
	volumeName := "foobar"
	volume := &storage.Volume{
		BackendUUID: backendUUID,
	}
	nodeName := "foobar"
	expectedChapInfo := &models.IscsiChapInfo{
		UseCHAP:              true,
		IscsiUsername:        "foo",
		IscsiInitiatorSecret: "bar",
		IscsiTargetUsername:  "baz",
		IscsiTargetSecret:    "biz",
	}

	// Create mocked backend that returns the expected object
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockBackend.EXPECT().GetChapInfo(gomock.Any(), volumeName, nodeName).Return(expectedChapInfo, nil)
	// Create an instance of the orchestrator
	orchestrator := getOrchestrator(t, false)
	// Add the mocked backend and fake volume to the orchestrator
	orchestrator.backends[backendUUID] = mockBackend
	orchestrator.volumes[volumeName] = volume
	actualChapInfo, err := orchestrator.GetCHAP(ctx(), volumeName, nodeName)
	assert.Nil(t, err, "Unexpected error")
	assert.Equal(t, expectedChapInfo, actualChapInfo, "Unexpected chap info returned.")
}

func TestGetCHAPFailure(t *testing.T) {
	// Boilerplate mocking code
	mockCtrl := gomock.NewController(t)

	// Set fake values
	backendUUID := "1234"
	volumeName := "foobar"
	volume := &storage.Volume{
		BackendUUID: backendUUID,
	}
	nodeName := "foobar"
	expectedError := fmt.Errorf("some error")

	// Create mocked backend that returns the expected object
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockBackend.EXPECT().GetChapInfo(gomock.Any(), volumeName, nodeName).Return(nil, expectedError)
	// Create an instance of the orchestrator
	orchestrator := getOrchestrator(t, false)
	// Add the mocked backend and fake volume to the orchestrator
	orchestrator.backends[backendUUID] = mockBackend
	orchestrator.volumes[volumeName] = volume
	actualChapInfo, actualErr := orchestrator.GetCHAP(ctx(), volumeName, nodeName)
	assert.Nil(t, actualChapInfo, "Unexpected CHAP info")
	assert.Equal(t, expectedError, actualErr, "Unexpected error")
}

func TestPublishVolume(t *testing.T) {
	var (
		backendUUID        = "1234"
		nodeName           = "foo"
		volumeName         = "bar"
		subordinateVolName = "subvol"
		volume             = &storage.Volume{
			BackendUUID: backendUUID,
			Config:      &storage.VolumeConfig{AccessInfo: models.VolumeAccessInfo{}},
		}
		subordinatevolume = &storage.Volume{
			BackendUUID: backendUUID,
			Config:      &storage.VolumeConfig{ShareSourceVolume: volumeName},
		}
		node = &models.Node{Deleted: false, PublicationState: models.NodeClean}
	)
	tt := []struct {
		name               string
		volumeName         string
		shareSourceName    string
		subordinateVolName string
		subordinateVolumes map[string]*storage.Volume
		volumes            map[string]*storage.Volume
		subVolConfig       *storage.VolumeConfig
		nodes              map[string]*models.Node
		pubsSynced         bool
		lastPub            time.Time
		volumeEnforceable  bool
		mocks              func(
			mockBackend *mockstorage.MockBackend,
			mockStoreClient *mockpersistentstore.MockStoreClient, volume *storage.Volume,
		)
		wantErr     assert.ErrorAssertionFunc
		pubTime     assert.ValueAssertionFunc
		pubEnforced assert.BoolAssertionFunc
		synced      assert.BoolAssertionFunc
	}{
		{
			name:              "LegacyVolumePubsNotSyncedNoPublicationsYet",
			volumeName:        volumeName,
			volumes:           map[string]*storage.Volume{volumeName: volume},
			nodes:             map[string]*models.Node{nodeName: node},
			pubsSynced:        false,
			volumeEnforceable: false,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockStoreClient.EXPECT().AddVolumePublication(coreCtx, gomock.Any()).Return(nil)
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(false)
				mockBackend.EXPECT().ReconcileNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().SetNodeAccessUpToDate()
				mockBackend.EXPECT().PublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(false)
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, volume).Return(nil)
			},
			wantErr:     assert.NoError,
			pubTime:     assert.IsIncreasing,
			pubEnforced: assert.False,
			synced:      assert.False,
		},
		{
			name:              "LegacyVolumePubsNotSyncedTooSoon",
			volumeName:        volumeName,
			volumes:           map[string]*storage.Volume{volumeName: volume},
			nodes:             map[string]*models.Node{nodeName: node},
			pubsSynced:        false,
			volumeEnforceable: false,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockStoreClient.EXPECT().AddVolumePublication(coreCtx, gomock.Any()).Return(nil)
				mockBackend.EXPECT().ReconcileNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().SetNodeAccessUpToDate()
				mockBackend.EXPECT().PublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(false).Times(2)
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, volume).Return(nil)
			},
			wantErr:     assert.NoError,
			pubTime:     assert.IsIncreasing,
			pubEnforced: assert.False,
			synced:      assert.False,
		},
		{
			name:              "LegacyVolumePubsSynced",
			volumeName:        volumeName,
			volumes:           map[string]*storage.Volume{volumeName: volume},
			nodes:             map[string]*models.Node{nodeName: node},
			pubsSynced:        true,
			volumeEnforceable: false,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockStoreClient.EXPECT().AddVolumePublication(coreCtx, gomock.Any()).Return(nil)
				mockBackend.EXPECT().EnablePublishEnforcement(coreCtx, volume).DoAndReturn(
					func(ctx context.Context, volume *storage.Volume) error {
						volume.Config.AccessInfo.PublishEnforcement = true
						return nil
					})
				mockBackend.EXPECT().ReconcileNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().ReconcileVolumeNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().SetNodeAccessUpToDate()
				mockBackend.EXPECT().Volumes().Return(makeSyncMap(map[string]*storage.Volume{volumeName: volume})).
					Times(2)
				mockBackend.EXPECT().PublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true).Times(2)
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, volume).Return(nil)
			},
			wantErr:     assert.NoError,
			pubTime:     assert.IsIncreasing,
			pubEnforced: assert.True,
			synced:      assert.True,
		},
		{
			name:              "EnforcedVolumePubsNotSyncedNoPubsYet",
			volumeName:        volumeName,
			volumes:           map[string]*storage.Volume{volumeName: volume},
			nodes:             map[string]*models.Node{nodeName: node},
			pubsSynced:        false,
			volumeEnforceable: true,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockStoreClient.EXPECT().AddVolumePublication(coreCtx, gomock.Any()).Return(nil)
				mockBackend.EXPECT().ReconcileNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().ReconcileVolumeNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().SetNodeAccessUpToDate()
				mockBackend.EXPECT().Volumes().Return(makeSyncMap(map[string]*storage.Volume{volumeName: volume})).
					Times(2)
				mockBackend.EXPECT().PublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true).Times(2)
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, volume).Return(nil)
			},
			wantErr:     assert.NoError,
			pubTime:     assert.IsIncreasing,
			pubEnforced: assert.True,
			synced:      assert.False,
		},
		{
			name:              "EnforcedVolumePubsNotSyncedTooSoon",
			volumeName:        volumeName,
			volumes:           map[string]*storage.Volume{volumeName: volume},
			nodes:             map[string]*models.Node{nodeName: node},
			pubsSynced:        false,
			volumeEnforceable: true,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockStoreClient.EXPECT().AddVolumePublication(coreCtx, gomock.Any()).Return(nil)
				mockBackend.EXPECT().ReconcileNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().ReconcileVolumeNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().SetNodeAccessUpToDate()
				mockBackend.EXPECT().Volumes().Return(makeSyncMap(map[string]*storage.Volume{volumeName: volume})).
					Times(2)
				mockBackend.EXPECT().PublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true).Times(2)
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, volume).Return(nil)
			},
			wantErr:     assert.NoError,
			pubTime:     assert.IsIncreasing,
			pubEnforced: assert.True,
			synced:      assert.False,
		},
		{
			name:              "EnforcedVolumePubsSynced",
			volumeName:        volumeName,
			volumes:           map[string]*storage.Volume{volumeName: volume},
			nodes:             map[string]*models.Node{nodeName: node},
			pubsSynced:        true,
			volumeEnforceable: true,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockStoreClient.EXPECT().AddVolumePublication(coreCtx, gomock.Any()).Return(nil)
				mockBackend.EXPECT().ReconcileNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().ReconcileVolumeNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().SetNodeAccessUpToDate()
				mockBackend.EXPECT().Volumes().Return(makeSyncMap(map[string]*storage.Volume{volumeName: volume})).
					Times(2)
				mockBackend.EXPECT().PublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true).Times(2)
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, volume).Return(nil)
			},
			wantErr:     assert.NoError,
			pubTime:     assert.IsIncreasing,
			pubEnforced: assert.True,
			synced:      assert.True,
		},
		{
			name:              "VolumeNotFound",
			volumeName:        volumeName,
			volumes:           map[string]*storage.Volume{},
			pubsSynced:        false,
			volumeEnforceable: false,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
			},
			wantErr:     assert.Error,
			pubTime:     assert.IsNonIncreasing,
			pubEnforced: assert.False,
			synced:      assert.False,
		},
		{
			name:              "VolumeIsDeleting",
			volumeName:        volumeName,
			volumes:           map[string]*storage.Volume{volumeName: volume},
			nodes:             map[string]*models.Node{nodeName: node},
			pubsSynced:        false,
			volumeEnforceable: false,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				volume.State = storage.VolumeStateDeleting
			},
			wantErr:     assert.Error,
			pubTime:     assert.IsNonIncreasing,
			pubEnforced: assert.False,
			synced:      assert.False,
		},
		{
			name:              "ErrorEnablingEnforcement",
			volumeName:        volumeName,
			volumes:           map[string]*storage.Volume{volumeName: volume},
			nodes:             map[string]*models.Node{nodeName: node},
			pubsSynced:        true,
			volumeEnforceable: false,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockStoreClient.EXPECT().AddVolumePublication(coreCtx, gomock.Any()).Return(nil)
				mockBackend.EXPECT().EnablePublishEnforcement(coreCtx, gomock.Any()).Return(fmt.Errorf("some error"))
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true)
			},
			wantErr:     assert.Error,
			pubTime:     assert.IsIncreasing,
			pubEnforced: assert.False,
			synced:      assert.True,
		},
		{
			name:       "DoesNotErrorButFailsToEnableEnforcementOnUnsupportedBackend",
			volumeName: volumeName,
			volumes:    map[string]*storage.Volume{volumeName: volume},
			nodes:      map[string]*models.Node{nodeName: node},
			pubsSynced: true,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockStoreClient.EXPECT().AddVolumePublication(coreCtx, gomock.Any()).Return(nil)
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true).Times(2)
				mockBackend.EXPECT().EnablePublishEnforcement(coreCtx, gomock.Any()).Return(
					errors.UnsupportedError("unsupported error"))
				mockBackend.EXPECT().ReconcileNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().ReconcileVolumeNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().SetNodeAccessUpToDate()
				mockBackend.EXPECT().Volumes().Return(makeSyncMap(map[string]*storage.Volume{volumeName: volume})).
					Times(2)
				mockBackend.EXPECT().PublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, volume).Return(nil)
			},
			wantErr:     assert.NoError,
			pubTime:     assert.IsIncreasing,
			pubEnforced: assert.False,
			synced:      assert.True,
		},
		{
			name:       "ErrorEnablingEnforcementOnBackend",
			volumeName: volumeName,
			volumes:    map[string]*storage.Volume{volumeName: volume},
			nodes:      map[string]*models.Node{nodeName: node},
			pubsSynced: true,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockStoreClient.EXPECT().AddVolumePublication(coreCtx, gomock.Any()).Return(nil)
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true)
				mockBackend.EXPECT().EnablePublishEnforcement(coreCtx, gomock.Any()).Return(
					fmt.Errorf("unexpected error"))
			},
			wantErr:     assert.Error,
			pubTime:     assert.IsIncreasing,
			pubEnforced: assert.False,
			synced:      assert.True,
		},
		{
			name:              "ErrorReconcilingNodeAccessEnforcement",
			volumeName:        volumeName,
			volumes:           map[string]*storage.Volume{volumeName: volume},
			nodes:             map[string]*models.Node{nodeName: node},
			pubsSynced:        true,
			volumeEnforceable: false,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockStoreClient.EXPECT().AddVolumePublication(coreCtx, gomock.Any()).Return(nil)
				mockBackend.EXPECT().EnablePublishEnforcement(coreCtx, volume).DoAndReturn(
					func(ctx context.Context, volume *storage.Volume) error {
						volume.Config.AccessInfo.PublishEnforcement = true
						return nil
					})
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true).Times(2)
				mockBackend.EXPECT().ReconcileNodeAccess(coreCtx, gomock.Any(), gomock.Any()).
					Return(fmt.Errorf("some error"))
				mockBackend.EXPECT().ReconcileVolumeNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().Volumes().Return(makeSyncMap(map[string]*storage.Volume{volumeName: volume})).
					Times(2)
				mockBackend.EXPECT().Name().Return("").AnyTimes()
			},
			wantErr:     assert.Error,
			pubTime:     assert.IsNonIncreasing,
			pubEnforced: assert.True,
			synced:      assert.True,
		},
		{
			name:              "ErrorPublishingVolume",
			volumeName:        volumeName,
			volumes:           map[string]*storage.Volume{volumeName: volume},
			nodes:             map[string]*models.Node{nodeName: node},
			pubsSynced:        true,
			volumeEnforceable: false,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockStoreClient.EXPECT().AddVolumePublication(coreCtx, gomock.Any()).Return(nil)
				mockBackend.EXPECT().EnablePublishEnforcement(coreCtx, volume).DoAndReturn(
					func(ctx context.Context, volume *storage.Volume) error {
						volume.Config.AccessInfo.PublishEnforcement = true
						return nil
					})
				mockBackend.EXPECT().ReconcileNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().ReconcileVolumeNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().SetNodeAccessUpToDate()
				mockBackend.EXPECT().Volumes().Return(makeSyncMap(map[string]*storage.Volume{volumeName: volume})).
					Times(2)
				mockBackend.EXPECT().PublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(fmt.Errorf("some error"))
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true).Times(2)
			},
			wantErr:     assert.Error,
			pubTime:     assert.IsNonIncreasing,
			pubEnforced: assert.True,
			synced:      assert.True,
		},
		{
			name:              "ErrorUpdatingVolume",
			volumeName:        volumeName,
			volumes:           map[string]*storage.Volume{volumeName: volume},
			nodes:             map[string]*models.Node{nodeName: node},
			pubsSynced:        true,
			volumeEnforceable: false,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockStoreClient.EXPECT().AddVolumePublication(coreCtx, gomock.Any()).Return(nil)
				mockBackend.EXPECT().EnablePublishEnforcement(coreCtx, volume).DoAndReturn(
					func(ctx context.Context, volume *storage.Volume) error {
						volume.Config.AccessInfo.PublishEnforcement = true
						return nil
					})
				mockBackend.EXPECT().ReconcileNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().ReconcileVolumeNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().SetNodeAccessUpToDate()
				mockBackend.EXPECT().Volumes().Return(makeSyncMap(map[string]*storage.Volume{volumeName: volume})).
					Times(2)
				mockBackend.EXPECT().PublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true).Times(2)
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, volume).Return(fmt.Errorf("some error"))
			},
			wantErr:     assert.Error,
			pubTime:     assert.IsNonIncreasing,
			pubEnforced: assert.True,
			synced:      assert.True,
		},
		{
			name:               "SubordinateVolumeTest",
			shareSourceName:    volumeName,
			volumeName:         subordinateVolName,
			subordinateVolumes: map[string]*storage.Volume{subordinateVolName: subordinatevolume},
			volumes:            map[string]*storage.Volume{volumeName: volume},
			subVolConfig:       tu.GenerateVolumeConfig("subvol", 1, "fakeSC", config.File),
			nodes:              map[string]*models.Node{nodeName: node},
			pubsSynced:         false,
			volumeEnforceable:  false,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockStoreClient.EXPECT().AddVolumePublication(coreCtx, gomock.Any()).Return(nil)
				mockBackend.EXPECT().ReconcileNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().ReconcileVolumeNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().SetNodeAccessUpToDate()
				mockBackend.EXPECT().Volumes().Return(makeSyncMap(map[string]*storage.Volume{volumeName: volume})).
					Times(2)
				mockBackend.EXPECT().PublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true).Times(2)
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, volume).Return(nil)
			},
			wantErr:     assert.NoError,
			pubTime:     assert.IsIncreasing,
			pubEnforced: assert.False,
			synced:      assert.False,
		},
		{
			name:               "SubordinateVolumeTestFail",
			shareSourceName:    volumeName,
			volumeName:         subordinateVolName,
			subordinateVolumes: map[string]*storage.Volume{subordinateVolName: subordinatevolume},
			volumes:            map[string]*storage.Volume{"newsrcvol": volume},
			subVolConfig:       tu.GenerateVolumeConfig("subvol", 1, "fakeSC", config.File),
			nodes:              map[string]*models.Node{nodeName: node},
			pubsSynced:         false,
			volumeEnforceable:  false,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
			},
			wantErr:     assert.Error,
			pubTime:     assert.IsNonIncreasing,
			pubEnforced: assert.False,
			synced:      assert.False,
		},
		{
			name:              "RejectPublicationOnDirtyNode",
			volumeName:        volumeName,
			volumes:           map[string]*storage.Volume{volumeName: volume},
			nodes:             map[string]*models.Node{nodeName: {PublicationState: models.NodeDirty}},
			pubsSynced:        true,
			volumeEnforceable: true,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true)
				mockBackend.EXPECT().GetDriverName().Return("ontap-san")
			},
			wantErr:     assert.Error,
			pubTime:     assert.IsNonIncreasing,
			pubEnforced: assert.True,
			synced:      assert.True,
		},
		{
			name:              "RejectPublicationOnCleanableNode",
			volumeName:        volumeName,
			volumes:           map[string]*storage.Volume{volumeName: volume},
			nodes:             map[string]*models.Node{nodeName: {PublicationState: models.NodeCleanable}},
			pubsSynced:        true,
			volumeEnforceable: true,
			mocks: func(
				mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient,
				volume *storage.Volume,
			) {
				mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true)
				mockBackend.EXPECT().GetDriverName().Return("ontap-san")
			},
			wantErr:     assert.Error,
			pubTime:     assert.IsNonIncreasing,
			pubEnforced: assert.True,
			synced:      assert.True,
		},
	}

	for _, tr := range tt {
		t.Run(tr.name, func(t *testing.T) {
			config.CurrentDriverContext = config.ContextCSI
			defer func() { config.CurrentDriverContext = "" }()
			volume.State = storage.VolumeStateOnline
			// Boilerplate mocking code
			mockCtrl := gomock.NewController(t)

			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

			// Create an instance of the orchestrator
			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend
			o.volumes = tr.volumes
			o.subordinateVolumes = tr.subordinateVolumes
			o.volumePublicationsSynced = tr.pubsSynced
			volume.Config.AccessInfo.PublishEnforcement = tr.volumeEnforceable
			subordinatevolume.Config.AccessInfo.PublishEnforcement = tr.volumeEnforceable
			subordinatevolume.Config.ShareSourceVolume = tr.shareSourceName
			tr.mocks(mockBackend, mockStoreClient, volume)
			for name, n := range tr.nodes {
				o.nodes.Set(name, n)
			}

			// Run the test
			err := o.publishVolume(coreCtx, tr.volumeName, &models.VolumePublishInfo{HostName: nodeName})
			if !tr.wantErr(t, err, "Unexpected Result") {
				return
			}
			if !tr.pubEnforced(t, volume.Config.AccessInfo.PublishEnforcement) {
				return
			}
			if !tr.synced(t, o.volumePublicationsSynced) {
				return
			}
		})
	}
}

func TestPublishVolume_UpdateExistingVP(t *testing.T) {
	// This test verifies the VP update/sync path when a VP already exists (lines 3632-3655 in orchestrator_core.go)
	// We publish twice to the same node and verify fields are synced from volume to VP on second publish

	config.CurrentDriverContext = config.ContextCSI
	defer func() { config.CurrentDriverContext = "" }()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	volumeName := "test-volume"
	nodeName := "test-node"
	backendUUID := "backend-123"
	poolName := "pool1"
	storageClassName := "gold"

	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	volume := &storage.Volume{
		BackendUUID: backendUUID,
		Pool:        poolName,
		Config: &storage.VolumeConfig{
			Name:                    volumeName,
			StorageClass:            storageClassName,
			RequestedAutogrowPolicy: "aggressive",
			AccessInfo:              models.VolumeAccessInfo{},
		},
		State: storage.VolumeStateOnline,
	}

	node := &models.Node{
		Name:             nodeName,
		Deleted:          false,
		PublicationState: models.NodeClean,
	}

	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient
	o.backends[backendUUID] = mockBackend
	o.volumes = map[string]*storage.Volume{volumeName: volume}
	o.volumePublicationsSynced = true
	o.nodes.Set(nodeName, node)

	// First publish - creates VP with empty legacy fields
	mockStoreClient.EXPECT().AddVolumePublication(coreCtx, gomock.Any()).Return(nil)
	mockBackend.EXPECT().EnablePublishEnforcement(coreCtx, volume).DoAndReturn(
		func(ctx context.Context, volume *storage.Volume) error {
			volume.Config.AccessInfo.PublishEnforcement = true
			return nil
		})
	mockBackend.EXPECT().ReconcileNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
	mockBackend.EXPECT().ReconcileVolumeNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
	mockBackend.EXPECT().SetNodeAccessUpToDate()
	mockBackend.EXPECT().Volumes().Return(makeSyncMap(map[string]*storage.Volume{volumeName: volume})).Times(2)
	mockBackend.EXPECT().PublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
	mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true).Times(2)
	mockStoreClient.EXPECT().UpdateVolume(coreCtx, volume).Return(nil)

	err := o.publishVolume(coreCtx, volumeName, &models.VolumePublishInfo{HostName: nodeName})
	assert.NoError(t, err, "First publish should succeed")

	// Verify VP exists but legacy fields (StorageClass, Pool) are initially empty
	// Note: AutogrowPolicy and Labels ARE set on first publish via generateVolumePublication
	vp := o.volumePublications.Get(volumeName, nodeName)
	assert.NotNil(t, vp)
	assert.Equal(t, "", vp.StorageClass, "StorageClass initially empty (not in publishInfo)")
	assert.Equal(t, "", vp.Pool, "Pool initially empty (not in publishInfo)")
	assert.Equal(t, "aggressive", vp.AutogrowPolicy, "AutogrowPolicy set from volConfig on first publish")
	assert.Equal(t, false, vp.AutogrowIneligible, "AutogrowIneligible initially false")
	assert.Equal(t, nodeName, vp.Labels[config.TridentNodeNameLabel], "Labels initialized on first publish")

	// Second publish - should sync fields from volume to VP
	mockStoreClient.EXPECT().UpdateVolumePublication(coreCtx, gomock.Any()).Return(nil) // This is the key call we're testing
	mockBackend.EXPECT().ReconcileNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
	mockBackend.EXPECT().ReconcileVolumeNodeAccess(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
	mockBackend.EXPECT().SetNodeAccessUpToDate()
	mockBackend.EXPECT().Volumes().Return(makeSyncMap(map[string]*storage.Volume{volumeName: volume})).Times(2)
	mockBackend.EXPECT().PublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
	mockBackend.EXPECT().CanEnablePublishEnforcement().Return(true).Times(2)
	mockStoreClient.EXPECT().UpdateVolume(coreCtx, volume).Return(nil)

	err = o.publishVolume(coreCtx, volumeName, &models.VolumePublishInfo{HostName: nodeName})
	assert.NoError(t, err, "Second publish should succeed")

	// Verify VP fields were synced from volume (StorageClass, Pool, BackendUUID, AutogrowPolicy, AutogrowIneligible, Labels)
	updatedVP := o.volumePublications.Get(volumeName, nodeName)
	assert.NotNil(t, updatedVP)
	assert.Equal(t, storageClassName, updatedVP.StorageClass, "StorageClass should be synced from volume")
	assert.Equal(t, poolName, updatedVP.Pool, "Pool should be synced from volume")
	assert.Equal(t, backendUUID, updatedVP.BackendUUID, "BackendUUID should be synced from volume")
	assert.Equal(t, "aggressive", updatedVP.AutogrowPolicy, "AutogrowPolicy should be synced from volume")
	assert.Equal(t, false, updatedVP.AutogrowIneligible, "AutogrowIneligible should be synced (false for normal volumes)")
	assert.NotNil(t, updatedVP.Labels, "Labels should be initialized")
	assert.Equal(t, nodeName, updatedVP.Labels[config.TridentNodeNameLabel], "Labels should contain node name")
}

func TestUnpublishVolume(t *testing.T) {
	var (
		backendUUID     = "1234"
		nodeName        = "foo"
		otherNodeName   = "fiz"
		volumeName      = "bar"
		otherVolumeName = "baz"
		parentSubVols   = map[string]interface{}{"dummy": nil}
		volConfig       = &storage.VolumeConfig{Name: volumeName, SubordinateVolumes: parentSubVols}
		volume          = &storage.Volume{BackendUUID: backendUUID, Config: volConfig}
		subordinateVol  = &storage.Volume{Config: &storage.VolumeConfig{Name: "dummy", ShareSourceVolume: "abc"}}
		volumeNoBackend = &storage.Volume{Config: volConfig}
		node            = &models.Node{Deleted: false}
		deletedNode     = &models.Node{Deleted: true}
		publication     = &models.VolumePublication{
			NodeName:   nodeName,
			VolumeName: volumeName,
		}
		otherVolPublication = &models.VolumePublication{
			NodeName:   nodeName,
			VolumeName: otherVolumeName,
		}
		otherNodePublication = &models.VolumePublication{
			NodeName:   otherNodeName,
			VolumeName: volumeName,
		}
		otherNodeAndVolPublication = &models.VolumePublication{
			NodeName:   otherNodeName,
			VolumeName: otherVolumeName,
		}
	)
	tt := []struct {
		name                   string
		volumeName             string
		nodeName               string
		driverContext          config.DriverContext
		volumes                map[string]*storage.Volume
		nodes                  map[string]*models.Node
		publications           map[string]map[string]*models.VolumePublication
		mocks                  func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient)
		wantErr                assert.ErrorAssertionFunc
		publicationShouldExist bool
	}{
		{
			name:          "NoOtherPublications",
			volumeName:    volumeName,
			nodeName:      nodeName,
			driverContext: config.ContextCSI,
			volumes:       map[string]*storage.Volume{volumeName: volume},
			nodes:         map[string]*models.Node{nodeName: node},
			publications:  map[string]map[string]*models.VolumePublication{volumeName: {nodeName: publication}},
			mocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient) {
				mockBackend.EXPECT().UnpublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, gomock.Any()).Return(nil)
				mockStoreClient.EXPECT().DeleteVolumePublication(coreCtx, gomock.Any()).Return(nil)
			},
			wantErr:                assert.NoError,
			publicationShouldExist: false,
		},
		{
			name:          "OtherPublications",
			volumeName:    volumeName,
			nodeName:      nodeName,
			driverContext: config.ContextCSI,
			volumes:       map[string]*storage.Volume{volumeName: volume},
			nodes:         map[string]*models.Node{nodeName: deletedNode},
			publications: map[string]map[string]*models.VolumePublication{
				volumeName: {
					nodeName: publication,
				},
				otherVolumeName: {
					nodeName: otherVolPublication,
				},
			},
			mocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient) {
				mockBackend.EXPECT().UnpublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, gomock.Any()).Return(nil)
				mockStoreClient.EXPECT().DeleteVolumePublication(coreCtx, gomock.Any()).Return(nil)
			},
			wantErr:                assert.NoError,
			publicationShouldExist: false,
		},
		{
			name:          "OtherPublicationsDifferentNode",
			volumeName:    volumeName,
			nodeName:      nodeName,
			driverContext: config.ContextCSI,
			volumes:       map[string]*storage.Volume{volumeName: volume},
			nodes: map[string]*models.Node{
				nodeName:      node,
				otherNodeName: node,
			},
			publications: map[string]map[string]*models.VolumePublication{
				volumeName: {
					nodeName:      publication,
					otherNodeName: otherNodePublication,
				},
			},
			mocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient) {
				mockBackend.EXPECT().UnpublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, gomock.Any()).Return(nil)
				mockStoreClient.EXPECT().DeleteVolumePublication(coreCtx, gomock.Any()).Return(nil)
			},
			wantErr:                assert.NoError,
			publicationShouldExist: false,
		},
		{
			name:          "VolumeNotFound",
			volumeName:    volumeName,
			nodeName:      nodeName,
			driverContext: config.ContextCSI,
			volumes:       map[string]*storage.Volume{},
			nodes:         map[string]*models.Node{nodeName: node},
			publications:  map[string]map[string]*models.VolumePublication{volumeName: {nodeName: publication}},
			mocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient) {
			},
			wantErr:                assert.Error,
			publicationShouldExist: true,
		},
		{
			name:          "BackendNotFound",
			volumeName:    volumeName,
			nodeName:      nodeName,
			driverContext: config.ContextCSI,
			volumes:       map[string]*storage.Volume{volumeName: volumeNoBackend},
			nodes:         map[string]*models.Node{nodeName: node},
			publications:  map[string]map[string]*models.VolumePublication{volumeName: {nodeName: publication}},
			mocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient) {
			},
			wantErr:                assert.Error,
			publicationShouldExist: true,
		},
		{
			name:          "PublicationNotFound_CSI",
			volumeName:    volumeName,
			nodeName:      nodeName,
			driverContext: config.ContextCSI,
			volumes:       map[string]*storage.Volume{volumeName: volume},
			nodes:         map[string]*models.Node{nodeName: node},
			publications:  map[string]map[string]*models.VolumePublication{},
			mocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient) {
				// There is no publication, so there is nothing to unpublish, so no calls should be made
			},
			wantErr:                assert.NoError,
			publicationShouldExist: false,
		},
		{
			name:          "PublicationNotFound_Docker",
			volumeName:    volumeName,
			nodeName:      nodeName,
			driverContext: config.ContextDocker,
			volumes:       map[string]*storage.Volume{volumeName: volume},
			nodes:         map[string]*models.Node{nodeName: node},
			publications:  map[string]map[string]*models.VolumePublication{},
			mocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient) {
				// There is no publication, but there might still be a volume published, so call it anyway
				mockBackend.EXPECT().UnpublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, gomock.Any()).Return(nil)
			},
			wantErr:                assert.NoError,
			publicationShouldExist: false,
		},
		{
			name:          "BackendUnpublishError",
			volumeName:    volumeName,
			nodeName:      nodeName,
			driverContext: config.ContextCSI,
			volumes:       map[string]*storage.Volume{volumeName: volume},
			nodes:         map[string]*models.Node{nodeName: node},
			publications:  map[string]map[string]*models.VolumePublication{volumeName: {nodeName: publication}},
			mocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient) {
				mockBackend.EXPECT().UnpublishVolume(coreCtx, gomock.Any(),
					gomock.Any()).Return(fmt.Errorf("some error"))
			},
			wantErr:                assert.Error,
			publicationShouldExist: true,
		},
		{
			name:          "SubordinateVolumeParentNotFound",
			volumeName:    volumeName,
			nodeName:      nodeName,
			driverContext: config.ContextCSI,
			volumes:       map[string]*storage.Volume{volumeName: volume},
			nodes:         map[string]*models.Node{nodeName: node},
			publications:  map[string]map[string]*models.VolumePublication{volumeName: {nodeName: publication}},
			mocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient) {
			},
			wantErr:                assert.Error,
			publicationShouldExist: true,
		},
		{
			name:          "NodeNotFoundWarning",
			volumeName:    volumeName,
			nodeName:      nodeName,
			driverContext: config.ContextCSI,
			volumes:       map[string]*storage.Volume{volumeName: volume},
			nodes:         map[string]*models.Node{nodeName: node},
			publications:  map[string]map[string]*models.VolumePublication{volumeName: {nodeName: publication}, "dummy": {"dummy": otherNodeAndVolPublication}},
			mocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient) {
				mockBackend.EXPECT().UnpublishVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil)
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, gomock.Any()).Return(nil)
				mockStoreClient.EXPECT().DeleteVolumePublication(coreCtx,
					gomock.Any()).Return(errors.New("failed to delete"))
			},
			wantErr:                assert.Error,
			publicationShouldExist: true,
		},
		{
			name:          "NVMeNamespaceUUIDCollection",
			volumeName:    volumeName,
			nodeName:      nodeName,
			driverContext: config.ContextCSI,
			volumes: map[string]*storage.Volume{
				volumeName: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name: volumeName,
						AccessInfo: models.VolumeAccessInfo{
							NVMeAccessInfo: models.NVMeAccessInfo{
								NVMeNamespaceUUID: "ns-uuid-1",
							},
						},
					},
				},
				otherVolumeName: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name: otherVolumeName,
						AccessInfo: models.VolumeAccessInfo{
							NVMeAccessInfo: models.NVMeAccessInfo{
								NVMeNamespaceUUID: "ns-uuid-2",
							},
						},
					},
				},
			},
			nodes: map[string]*models.Node{nodeName: node},
			publications: map[string]map[string]*models.VolumePublication{
				volumeName: {
					nodeName: publication,
				},
				otherVolumeName: {
					nodeName: otherVolPublication,
				},
			},
			mocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient) {
				mockBackend.EXPECT().UnpublishVolume(coreCtx, gomock.Any(), gomock.Any()).DoAndReturn(
					func(ctx context.Context, volConfig *storage.VolumeConfig, publishInfo *models.VolumePublishInfo) error {
						// Verify that HostNVMeNamespaceUUIDs contains the other volume's namespace UUID
						assert.Contains(t, publishInfo.HostNVMeNamespaceUUIDs, "ns-uuid-2", "Expected namespace UUID for other volume")
						assert.NotContains(t, publishInfo.HostNVMeNamespaceUUIDs, "ns-uuid-1", "Should not contain UUID of volume being unpublished")
						return nil
					})
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, gomock.Any()).Return(nil)
				mockStoreClient.EXPECT().DeleteVolumePublication(coreCtx, gomock.Any()).Return(nil)
			},
			wantErr:                assert.NoError,
			publicationShouldExist: false,
		},
	}

	for _, tr := range tt {
		t.Run(tr.name, func(t *testing.T) {
			config.CurrentDriverContext = tr.driverContext
			defer func() { config.CurrentDriverContext = "" }()
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			// Create a fake backend with UUID
			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()

			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

			// Create orchestrator with fake backend and initial values
			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend

			o.volumes = tr.volumes
			for name, n := range tr.nodes {
				o.nodes.Set(name, n)
			}
			if len(tr.publications) != 0 {
				o.volumePublications.SetMap(tr.publications)
			}
			o.subordinateVolumes["dummy"] = subordinateVol
			if tr.name == "SubordinateVolumeParentNotFound" {
				o.subordinateVolumes[tr.volumeName] = subordinateVol
			}

			tr.mocks(mockBackend, mockStoreClient)

			err := o.unpublishVolume(coreCtx, tr.volumeName, tr.nodeName)
			if !tr.wantErr(t, err, "Unexpected Result") {
				return
			}

			pub, ok := o.volumePublications.TryGet(volumeName, nodeName)
			if tr.publicationShouldExist {
				assert.True(t, ok, "expected publication to exist")
				assert.NotNil(t, pub, "expected publication to exist")
			} else {
				assert.False(t, ok, "expected publication to no longer exist")
				assert.Nil(t, pub, "expected publication to no longer exist")
			}
		})
	}

	// Tests for Public Unpublish Volume
	config.CurrentDriverContext = config.ContextDocker
	defer func() { config.CurrentDriverContext = "" }()
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	// Create orchestrator with fake backend and initial values
	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient
	o.backends[backendUUID] = mockBackend

	o.bootstrapError = errors.New("bootstrap error")
	err := o.UnpublishVolume(ctx(), volumeName, nodeName)
	assert.Error(t, err, "bootstrap error")

	o.bootstrapError = nil
	err = o.UnpublishVolume(ctx(), volumeName, nodeName)
	assert.Error(t, err, "volume not found")
}

// TestUnpublishVolumeReadOnlyClone tests the read-only clone unpublish bug fix.
// This test ensures that when unpublishing a read-only clone, the export policy rules
// for the source volume and sibling clones are preserved correctly.
func TestUnpublishVolumeReadOnlyClone(t *testing.T) {
	var (
		backendUUID   = "backend-1234"
		node1         = "node-1"
		node2         = "node-2"
		node3         = "node-3"
		sourceVolName = "source-volume"
		clone1Name    = "clone-1"
		clone2Name    = "clone-2"
		node1Obj      = &models.Node{Name: node1, Deleted: false}
		node2Obj      = &models.Node{Name: node2, Deleted: false}
		node3Obj      = &models.Node{Name: node3, Deleted: false}
	)

	tests := []struct {
		name                       string
		volumeToUnpublish          string
		nodeToUnpublish            string
		volumes                    map[string]*storage.Volume
		publications               map[string]map[string]*models.VolumePublication
		nodes                      map[string]*models.Node
		expectedNodesInPublishInfo []string // Nodes that should remain in publishInfo.Nodes
		description                string
	}{
		{
			name:              "UnpublishClone_SourceAndSiblingStillPublished",
			volumeToUnpublish: clone1Name,
			nodeToUnpublish:   node1,
			volumes: map[string]*storage.Volume{
				sourceVolName: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:         sourceVolName,
						InternalName: "source_internal",
					},
				},
				clone1Name: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:                      clone1Name,
						InternalName:              "clone1_internal",
						ReadOnlyClone:             true,
						CloneSourceVolume:         sourceVolName,
						CloneSourceVolumeInternal: "source_internal",
					},
				},
				clone2Name: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:                      clone2Name,
						InternalName:              "clone2_internal",
						ReadOnlyClone:             true,
						CloneSourceVolume:         sourceVolName,
						CloneSourceVolumeInternal: "source_internal",
					},
				},
			},
			publications: map[string]map[string]*models.VolumePublication{
				sourceVolName: {
					node2: {VolumeName: sourceVolName, NodeName: node2, ReadOnly: false},
				},
				clone1Name: {
					node1: {VolumeName: clone1Name, NodeName: node1, ReadOnly: true},
				},
				clone2Name: {
					node1: {VolumeName: clone2Name, NodeName: node1, ReadOnly: true},
				},
			},
			nodes: map[string]*models.Node{
				node1: node1Obj,
				node2: node2Obj,
			},
			expectedNodesInPublishInfo: []string{node1, node2}, // Source on node2, clone2 on node1
			description:                "When unpublishing clone1 from node1, source volume on node2 and clone2 on node1 should remain in export policy",
		},
		{
			name:              "UnpublishSource_ClonesStillPublished",
			volumeToUnpublish: sourceVolName,
			nodeToUnpublish:   node2,
			volumes: map[string]*storage.Volume{
				sourceVolName: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:         sourceVolName,
						InternalName: "source_internal",
					},
				},
				clone1Name: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:                      clone1Name,
						InternalName:              "clone1_internal",
						ReadOnlyClone:             true,
						CloneSourceVolume:         sourceVolName,
						CloneSourceVolumeInternal: "source_internal",
					},
				},
				clone2Name: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:                      clone2Name,
						InternalName:              "clone2_internal",
						ReadOnlyClone:             true,
						CloneSourceVolume:         sourceVolName,
						CloneSourceVolumeInternal: "source_internal",
					},
				},
			},
			publications: map[string]map[string]*models.VolumePublication{
				sourceVolName: {
					node2: {VolumeName: sourceVolName, NodeName: node2, ReadOnly: false},
				},
				clone1Name: {
					node1: {VolumeName: clone1Name, NodeName: node1, ReadOnly: true},
				},
				clone2Name: {
					node3: {VolumeName: clone2Name, NodeName: node3, ReadOnly: true},
				},
			},
			nodes: map[string]*models.Node{
				node1: node1Obj,
				node2: node2Obj,
				node3: node3Obj,
			},
			expectedNodesInPublishInfo: []string{node1, node3}, // clone1 on node1, clone2 on node3
			description:                "When unpublishing source from node2, clone publications on node1 and node3 should remain in export policy",
		},
		{
			name:              "UnpublishClone_SameNodeAsSource",
			volumeToUnpublish: clone1Name,
			nodeToUnpublish:   node1,
			volumes: map[string]*storage.Volume{
				sourceVolName: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:         sourceVolName,
						InternalName: "source_internal",
					},
				},
				clone1Name: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:                      clone1Name,
						InternalName:              "clone1_internal",
						ReadOnlyClone:             true,
						CloneSourceVolume:         sourceVolName,
						CloneSourceVolumeInternal: "source_internal",
					},
				},
			},
			publications: map[string]map[string]*models.VolumePublication{
				sourceVolName: {
					node1: {VolumeName: sourceVolName, NodeName: node1, ReadOnly: false},
					node2: {VolumeName: sourceVolName, NodeName: node2, ReadOnly: false},
				},
				clone1Name: {
					node1: {VolumeName: clone1Name, NodeName: node1, ReadOnly: true},
				},
			},
			nodes: map[string]*models.Node{
				node1: node1Obj,
				node2: node2Obj,
			},
			expectedNodesInPublishInfo: []string{node1, node2}, // Source still on node1 and node2
			description:                "When unpublishing clone from node1 where source is also published, source publication on node1 should remain",
		},
		{
			name:              "UnpublishClone_MultipleSiblingsOnSameNode",
			volumeToUnpublish: clone1Name,
			nodeToUnpublish:   node1,
			volumes: map[string]*storage.Volume{
				sourceVolName: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:         sourceVolName,
						InternalName: "source_internal",
					},
				},
				clone1Name: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:                      clone1Name,
						InternalName:              "clone1_internal",
						ReadOnlyClone:             true,
						CloneSourceVolume:         sourceVolName,
						CloneSourceVolumeInternal: "source_internal",
					},
				},
				clone2Name: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:                      clone2Name,
						InternalName:              "clone2_internal",
						ReadOnlyClone:             true,
						CloneSourceVolume:         sourceVolName,
						CloneSourceVolumeInternal: "source_internal",
					},
				},
			},
			publications: map[string]map[string]*models.VolumePublication{
				clone1Name: {
					node1: {VolumeName: clone1Name, NodeName: node1, ReadOnly: true},
				},
				clone2Name: {
					node1: {VolumeName: clone2Name, NodeName: node1, ReadOnly: true},
				},
			},
			nodes: map[string]*models.Node{
				node1: node1Obj,
			},
			expectedNodesInPublishInfo: []string{node1}, // clone2 still on node1
			description:                "When unpublishing clone1 from node1 where clone2 is also published, clone2 publication should remain",
		},
		{
			name:              "UnpublishClone_LastPublication",
			volumeToUnpublish: clone1Name,
			nodeToUnpublish:   node1,
			volumes: map[string]*storage.Volume{
				sourceVolName: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:         sourceVolName,
						InternalName: "source_internal",
					},
				},
				clone1Name: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:                      clone1Name,
						InternalName:              "clone1_internal",
						ReadOnlyClone:             true,
						CloneSourceVolume:         sourceVolName,
						CloneSourceVolumeInternal: "source_internal",
					},
				},
			},
			publications: map[string]map[string]*models.VolumePublication{
				clone1Name: {
					node1: {VolumeName: clone1Name, NodeName: node1, ReadOnly: true},
				},
			},
			nodes: map[string]*models.Node{
				node1: node1Obj,
			},
			expectedNodesInPublishInfo: []string{}, // No publications remain
			description:                "When unpublishing the last clone publication with no source publications, export policy should be empty",
		},
		{
			name:              "UnpublishClone_SourceOnMultipleNodes",
			volumeToUnpublish: clone1Name,
			nodeToUnpublish:   node1,
			volumes: map[string]*storage.Volume{
				sourceVolName: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:         sourceVolName,
						InternalName: "source_internal",
					},
				},
				clone1Name: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:                      clone1Name,
						InternalName:              "clone1_internal",
						ReadOnlyClone:             true,
						CloneSourceVolume:         sourceVolName,
						CloneSourceVolumeInternal: "source_internal",
					},
				},
			},
			publications: map[string]map[string]*models.VolumePublication{
				sourceVolName: {
					node1: {VolumeName: sourceVolName, NodeName: node1, ReadOnly: false},
					node2: {VolumeName: sourceVolName, NodeName: node2, ReadOnly: false},
					node3: {VolumeName: sourceVolName, NodeName: node3, ReadOnly: false},
				},
				clone1Name: {
					node1: {VolumeName: clone1Name, NodeName: node1, ReadOnly: true},
				},
			},
			nodes: map[string]*models.Node{
				node1: node1Obj,
				node2: node2Obj,
				node3: node3Obj,
			},
			expectedNodesInPublishInfo: []string{node1, node2, node3}, // All source nodes should remain
			description:                "When unpublishing clone from node1 where source is published to multiple nodes, all source publications should remain",
		},
		{
			name:              "UnpublishClone_CloneOnMultipleNodes",
			volumeToUnpublish: clone1Name,
			nodeToUnpublish:   node1,
			volumes: map[string]*storage.Volume{
				sourceVolName: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:         sourceVolName,
						InternalName: "source_internal",
					},
				},
				clone1Name: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:                      clone1Name,
						InternalName:              "clone1_internal",
						ReadOnlyClone:             true,
						CloneSourceVolume:         sourceVolName,
						CloneSourceVolumeInternal: "source_internal",
					},
				},
			},
			publications: map[string]map[string]*models.VolumePublication{
				clone1Name: {
					node1: {VolumeName: clone1Name, NodeName: node1, ReadOnly: true},
					node2: {VolumeName: clone1Name, NodeName: node2, ReadOnly: true},
				},
			},
			nodes: map[string]*models.Node{
				node1: node1Obj,
				node2: node2Obj,
			},
			expectedNodesInPublishInfo: []string{node2}, // Other clone publication should remain
			description:                "When unpublishing clone from node1 where clone is published to multiple nodes, other clone publications should remain",
		},
		{
			name:              "UnpublishSource_AllOnSameNode",
			volumeToUnpublish: sourceVolName,
			nodeToUnpublish:   node1,
			volumes: map[string]*storage.Volume{
				sourceVolName: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:         sourceVolName,
						InternalName: "source_internal",
					},
				},
				clone1Name: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:                      clone1Name,
						InternalName:              "clone1_internal",
						ReadOnlyClone:             true,
						CloneSourceVolume:         sourceVolName,
						CloneSourceVolumeInternal: "source_internal",
					},
				},
				clone2Name: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:                      clone2Name,
						InternalName:              "clone2_internal",
						ReadOnlyClone:             true,
						CloneSourceVolume:         sourceVolName,
						CloneSourceVolumeInternal: "source_internal",
					},
				},
			},
			publications: map[string]map[string]*models.VolumePublication{
				sourceVolName: {
					node1: {VolumeName: sourceVolName, NodeName: node1, ReadOnly: false},
				},
				clone1Name: {
					node1: {VolumeName: clone1Name, NodeName: node1, ReadOnly: true},
				},
				clone2Name: {
					node1: {VolumeName: clone2Name, NodeName: node1, ReadOnly: true},
				},
			},
			nodes: map[string]*models.Node{
				node1: node1Obj,
			},
			expectedNodesInPublishInfo: []string{node1}, // Both clones still on node1
			description:                "When unpublishing source from node1 where all clones are also on node1, clone publications should remain",
		},
		{
			name:              "UnpublishClone_SourceVolumeDeleted",
			volumeToUnpublish: clone1Name,
			nodeToUnpublish:   node1,
			volumes: map[string]*storage.Volume{
				// Source volume is NOT present in volumes map (it was deleted)
				clone1Name: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:                      clone1Name,
						InternalName:              "clone1_internal",
						ReadOnlyClone:             true,
						CloneSourceVolume:         sourceVolName, // References deleted source
						CloneSourceVolumeInternal: "source_internal",
					},
				},
				clone2Name: {
					BackendUUID: backendUUID,
					Config: &storage.VolumeConfig{
						Name:                      clone2Name,
						InternalName:              "clone2_internal",
						ReadOnlyClone:             true,
						CloneSourceVolume:         sourceVolName, // References deleted source
						CloneSourceVolumeInternal: "source_internal",
					},
				},
			},
			publications: map[string]map[string]*models.VolumePublication{
				clone1Name: {
					node1: {VolumeName: clone1Name, NodeName: node1, ReadOnly: true},
				},
				clone2Name: {
					node2: {VolumeName: clone2Name, NodeName: node2, ReadOnly: true},
				},
			},
			nodes: map[string]*models.Node{
				node1: node1Obj,
				node2: node2Obj,
			},
			expectedNodesInPublishInfo: []string{node2}, // Only clone2 on node2 should remain (source volume was deleted)
			description:                "When unpublishing clone from node1 and source volume has been deleted, only sibling clone publications should remain",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			config.CurrentDriverContext = config.ContextCSI
			defer func() { config.CurrentDriverContext = "" }()

			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()

			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

			// Set up expectations
			var capturedPublishInfo *models.VolumePublishInfo
			mockBackend.EXPECT().UnpublishVolume(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, volConfig *storage.VolumeConfig, pubInfo *models.VolumePublishInfo) error {
					capturedPublishInfo = pubInfo
					return nil
				},
			)
			mockStoreClient.EXPECT().UpdateVolume(gomock.Any(), gomock.Any()).Return(nil)
			mockStoreClient.EXPECT().DeleteVolumePublication(gomock.Any(), gomock.Any()).Return(nil)

			// Create orchestrator
			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend
			o.volumes = tt.volumes

			for name, node := range tt.nodes {
				o.nodes.Set(name, node)
			}

			if len(tt.publications) != 0 {
				o.volumePublications.SetMap(tt.publications)
			}

			// Execute unpublish
			err := o.unpublishVolume(coreCtx, tt.volumeToUnpublish, tt.nodeToUnpublish)
			assert.NoError(t, err, tt.description)

			// Verify the publication was removed
			pub, found := o.volumePublications.TryGet(tt.volumeToUnpublish, tt.nodeToUnpublish)
			assert.False(t, found, "Publication should be removed")
			assert.Nil(t, pub, "Publication should be nil")

			// Verify that capturedPublishInfo contains the correct nodes
			assert.NotNil(t, capturedPublishInfo, "PublishInfo should have been captured")

			actualNodeNames := make([]string, 0, len(capturedPublishInfo.Nodes))
			for _, node := range capturedPublishInfo.Nodes {
				actualNodeNames = append(actualNodeNames, node.Name)
			}

			assert.ElementsMatch(t, tt.expectedNodesInPublishInfo, actualNodeNames,
				"Expected nodes: %v, but got: %v. %s", tt.expectedNodesInPublishInfo, actualNodeNames, tt.description)
		})
	}
}

func TestBootstrapSubordinateVolumes(t *testing.T) {
	var (
		backendUUID      = "1234"
		subVolumeName    = "sub_abc"
		sourceVolumeName = "source_abc"
		sourceVolConfig  = &storage.VolumeConfig{Name: sourceVolumeName}
		sourceVolume     = &storage.Volume{Config: sourceVolConfig}
		subVolConfig     = &storage.VolumeConfig{Name: subVolumeName, ShareSourceVolume: sourceVolumeName}
		subVolume        = &storage.Volume{Config: subVolConfig}
		subvolconfigFail = &storage.VolumeConfig{Name: subVolumeName}
		subvolumeFail    = &storage.Volume{Config: subvolconfigFail}
	)

	tests := []struct {
		name               string
		sourceVolumeName   string
		subVolumeName      string
		volumes            map[string]*storage.Volume
		subordinateVolumes map[string]*storage.Volume
		wantErr            assert.ErrorAssertionFunc
	}{
		{
			name:               "BootStrapSubordinateVolumes",
			sourceVolumeName:   sourceVolumeName,
			subVolumeName:      subVolumeName,
			volumes:            map[string]*storage.Volume{sourceVolumeName: sourceVolume},
			subordinateVolumes: map[string]*storage.Volume{subVolumeName: subVolume},
			wantErr:            assert.NoError,
		},
		{
			name:               "BootStrapSubordinateVolumesNotFound",
			sourceVolumeName:   sourceVolumeName,
			subVolumeName:      subVolumeName,
			volumes:            map[string]*storage.Volume{sourceVolumeName: sourceVolume},
			subordinateVolumes: map[string]*storage.Volume{subVolumeName: subvolumeFail},
			wantErr:            assert.NoError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config.CurrentDriverContext = config.ContextCSI
			defer func() { config.CurrentDriverContext = "" }()
			mockCtrl := gomock.NewController(t)

			// Create a fake backend with UUID
			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

			// Create orchestrator with fake backend and initial values
			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend
			o.subordinateVolumes = tt.subordinateVolumes
			o.volumes = tt.volumes

			err := o.bootstrapSubordinateVolumes(ctx())
			if !tt.wantErr(t, err, "Unexpected Result") {
				return
			}
		})
	}
}

func TestAddSubordinateVolume(t *testing.T) {
	backendUUID := "1234"
	tests := []struct {
		name                  string
		sourceVolumeName      string
		subVolumeName         string
		shareSourceName       string
		ImportNotManaged      bool
		Orphaned              bool
		IsMirrorDestination   bool
		SourceVolStorageClass string
		SubVolStorageClass    string
		NFSPath               string
		backendId             string
		CloneSourceVolume     string
		ImportOriginalName    string
		State                 storage.VolumeState
		sourceVolConfig       *storage.VolumeConfig
		subVolConfig          *storage.VolumeConfig
		AddVolErr             error
		wantErr               assert.ErrorAssertionFunc
		wantVolumes           *storage.VolumeExternal
	}{
		{
			name:             "AddSubordinateVolumesNotRegularVolume",
			sourceVolumeName: "fake_vol",
			subVolumeName:    "fake_vol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fake_vol", 1, "fakeSC", config.File),
			subVolConfig:     tu.GenerateVolumeConfig("fake_vol", 1, "fakeSC", config.File),
			wantErr:          assert.Error,
		},
		{
			name:             "AddSubordinateVolumesNotAlreadySubordinate",
			sourceVolumeName: "fake_vol",
			subVolumeName:    "fake_sub_vol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fake_Source_vol", 1, "fakeSC", config.File),
			subVolConfig:     tu.GenerateVolumeConfig("fake_sub_vol", 1, "fakeSC", config.File),
			wantErr:          assert.Error,
		},
		{
			name:             "AddSubordinateVolumesSourceDoesNotExists",
			sourceVolumeName: "fake_vol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fake_Source_vol", 1, "fakeSC", config.File),
			subVolConfig:     tu.GenerateVolumeConfig("fake_sub_vol", 1, "fakeSC", config.File),
			wantErr:          assert.Error,
		},
		{
			name:             "AddSubordinateVolumesImportNotManaged",
			sourceVolumeName: "fake_vol",
			shareSourceName:  "fake_vol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fake_Source_vol", 1, "fakeSC", config.File),
			subVolConfig:     tu.GenerateVolumeConfig("fake_sub_vol", 1, "fakeSC", config.File),
			ImportNotManaged: true,
			wantErr:          assert.Error,
		},
		{
			name:             "AddSubordinateVolumesOrphaned",
			sourceVolumeName: "fake_vol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fake_Source_vol", 1, "fakeSC", config.File),
			subVolConfig:     tu.GenerateVolumeConfig("fake_sub_vol", 1, "fakeSC", config.File),
			shareSourceName:  "fake_vol",
			Orphaned:         true,
			wantErr:          assert.Error,
		},
		{
			name:             "AddSubordinateVolumesStateNotOnline",
			sourceVolumeName: "fake_vol",
			shareSourceName:  "fake_vol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fake_Source_vol", 1, "fakeSC", config.File),
			subVolConfig:     tu.GenerateVolumeConfig("fake_sub_vol", 1, "fakeSC", config.File),
			State:            storage.VolumeStateDeleting,
			wantErr:          assert.Error,
		},
		{
			name:                  "AddSubordinateVolumesSCNotSame",
			sourceVolumeName:      "fake_vol",
			shareSourceName:       "fake_vol",
			sourceVolConfig:       tu.GenerateVolumeConfig("fake_Source_vol", 1, "sourceSC", config.File),
			subVolConfig:          tu.GenerateVolumeConfig("fake_sub_vol", 1, "subSC", config.File),
			State:                 storage.VolumeStateOnline,
			SourceVolStorageClass: "sourceSC",
			SubVolStorageClass:    "subSC",
			wantErr:               assert.Error,
		},
		{
			name:                  "AddSubordinateVolumesNoBackendFound",
			sourceVolumeName:      "fake_vol",
			shareSourceName:       "fake_vol",
			sourceVolConfig:       tu.GenerateVolumeConfig("fake_Source_vol", 1, "fakeSC", config.File),
			subVolConfig:          tu.GenerateVolumeConfig("fake_sub_vol", 1, "fakeSC", config.File),
			State:                 storage.VolumeStateOnline,
			SourceVolStorageClass: "fakeSC",
			SubVolStorageClass:    "fakeSC",
			backendId:             "fakebackend",
			wantErr:               assert.Error,
		},
		{
			name:                  "AddSubordinateVolumesSourceNotNFS",
			sourceVolumeName:      "fake_vol",
			shareSourceName:       "fake_vol",
			sourceVolConfig:       tu.GenerateVolumeConfig("fake_vol", 1, "fakeSC", config.File),
			subVolConfig:          tu.GenerateVolumeConfig("fake_sub_vol", 1, "fakeSC", config.File),
			State:                 storage.VolumeStateOnline,
			SourceVolStorageClass: "fakeSC",
			SubVolStorageClass:    "fakeSC",
			backendId:             backendUUID,
			NFSPath:               "",
			wantErr:               assert.Error,
		},
		{
			name:                  "AddSubordinateVolumesSubVolSizeInvalid",
			sourceVolumeName:      "fake_vol",
			shareSourceName:       "fake_vol",
			sourceVolConfig:       tu.GenerateVolumeConfig("fake_vol", 1, "fakeSC", config.File),
			subVolConfig:          tu.GenerateVolumeConfig("fake_sub_vol", 99999999999999, "fakeSC", config.File),
			State:                 storage.VolumeStateOnline,
			NFSPath:               "fakepath",
			SourceVolStorageClass: "fakeSC",
			SubVolStorageClass:    "fakeSC",
			backendId:             backendUUID,
			wantErr:               assert.Error,
		},
		{
			name:                  "AddSubordinateVolumesSrcVolSizeInvalid",
			sourceVolumeName:      "fake_vol",
			shareSourceName:       "fake_vol",
			sourceVolConfig:       tu.GenerateVolumeConfig("fake_vol", 999999999999999, "fakeSC", config.File),
			subVolConfig:          tu.GenerateVolumeConfig("fake_sub_vol", 1, "fakeSC", config.File),
			State:                 storage.VolumeStateOnline,
			NFSPath:               "fakepath",
			SourceVolStorageClass: "fakeSC",
			SubVolStorageClass:    "fakeSC",
			backendId:             backendUUID,
			wantErr:               assert.Error,
		},
		{
			name:                  "AddSubordinateVolumesSubVolSizeLarger",
			sourceVolumeName:      "fake_vol",
			shareSourceName:       "fake_vol",
			sourceVolConfig:       tu.GenerateVolumeConfig("fake_Source_vol", 1, "fakeSC", config.File),
			subVolConfig:          tu.GenerateVolumeConfig("fake_sub_vol", 10, "fakeSC", config.File),
			State:                 storage.VolumeStateOnline,
			NFSPath:               "fakepath",
			SourceVolStorageClass: "fakeSC",
			SubVolStorageClass:    "fakeSC",
			backendId:             backendUUID,
			wantErr:               assert.Error,
		},
		{
			name:                  "AddSubordinateVolumesCloneTest",
			sourceVolumeName:      "fake_vol",
			shareSourceName:       "fake_vol",
			sourceVolConfig:       tu.GenerateVolumeConfig("fake_Source_vol", 1, "fakeSC", config.File),
			subVolConfig:          tu.GenerateVolumeConfig("fake_sub_vol", 1, "fakeSC", config.File),
			State:                 storage.VolumeStateOnline,
			NFSPath:               "fakepath",
			SourceVolStorageClass: "fakeSC",
			SubVolStorageClass:    "fakeSC",
			CloneSourceVolume:     "fakeclone",
			backendId:             backendUUID,
			wantErr:               assert.Error,
		},
		{
			name:                  "AddSubordinateVolumesMirrorTest",
			sourceVolumeName:      "fake_vol",
			shareSourceName:       "fake_vol",
			sourceVolConfig:       tu.GenerateVolumeConfig("fake_Source_vol", 1, "fakeSC", config.File),
			subVolConfig:          tu.GenerateVolumeConfig("fake_sub_vol", 1, "fakeSC", config.File),
			State:                 storage.VolumeStateOnline,
			NFSPath:               "fakepath",
			IsMirrorDestination:   true,
			SourceVolStorageClass: "fakeSC",
			SubVolStorageClass:    "fakeSC",
			CloneSourceVolume:     "",
			backendId:             backendUUID,
			wantErr:               assert.Error,
		},
		{
			name:                  "AddSubordinateVolumesImportNameTest",
			sourceVolumeName:      "fake_vol",
			shareSourceName:       "fake_vol",
			sourceVolConfig:       tu.GenerateVolumeConfig("fake_Source_vol", 1, "fakeSC", config.File),
			subVolConfig:          tu.GenerateVolumeConfig("fake_sub_vol", 1, "fakeSC", config.File),
			State:                 storage.VolumeStateOnline,
			NFSPath:               "fakepath",
			IsMirrorDestination:   false,
			ImportOriginalName:    "fakeImportName",
			SourceVolStorageClass: "fakeSC",
			SubVolStorageClass:    "fakeSC",
			CloneSourceVolume:     "",
			backendId:             backendUUID,
			wantErr:               assert.Error,
		},
		{
			name:                  "AddSubordinateVolumes",
			sourceVolumeName:      "fake_vol",
			shareSourceName:       "fake_vol",
			sourceVolConfig:       tu.GenerateVolumeConfig("fake_Source_vol", 1, "fakeSC", config.File),
			subVolConfig:          tu.GenerateVolumeConfig("fake_sub_vol", 1, "fakeSC", config.File),
			State:                 storage.VolumeStateOnline,
			NFSPath:               "fakepath",
			IsMirrorDestination:   false,
			ImportOriginalName:    "",
			SourceVolStorageClass: "fakeSC",
			SubVolStorageClass:    "fakeSC",
			CloneSourceVolume:     "",
			backendId:             backendUUID,
			AddVolErr:             nil,
			wantErr:               assert.NoError,
		},
		{
			name:                  "AddSubordinateVolumesFail",
			sourceVolumeName:      "fake_vol",
			shareSourceName:       "fake_vol",
			sourceVolConfig:       tu.GenerateVolumeConfig("fake_Source_vol", 1, "fakeSC", config.File),
			subVolConfig:          tu.GenerateVolumeConfig("fake_sub_vol", 1, "fakeSC", config.File),
			State:                 storage.VolumeStateOnline,
			NFSPath:               "fakepath",
			IsMirrorDestination:   false,
			ImportOriginalName:    "",
			SourceVolStorageClass: "fakeSC",
			SubVolStorageClass:    "fakeSC",
			CloneSourceVolume:     "",
			backendId:             backendUUID,
			wantErr:               assert.Error,
			AddVolErr:             errors.New("failed to add volume"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config.CurrentDriverContext = config.ContextCSI
			defer func() { config.CurrentDriverContext = "" }()
			mockCtrl := gomock.NewController(t)

			// Create a fake backend with UUID
			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
			mockBackend.EXPECT().GetProtocol(gomock.Any()).Return(config.File).AnyTimes()
			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			mockStoreClient.EXPECT().AddVolume(gomock.Any(), gomock.Any()).AnyTimes().Return(tt.AddVolErr).AnyTimes()

			sourceVolume := &storage.Volume{Config: tt.sourceVolConfig}
			subVolume := &storage.Volume{Config: tt.subVolConfig}
			tt.subVolConfig.ShareSourceVolume = tt.shareSourceName
			tt.sourceVolConfig.ImportNotManaged = tt.ImportNotManaged
			tt.sourceVolConfig.StorageClass = tt.SourceVolStorageClass
			tt.sourceVolConfig.AccessInfo.NfsPath = tt.NFSPath
			tt.subVolConfig.StorageClass = tt.SubVolStorageClass
			tt.subVolConfig.CloneSourceVolume = tt.CloneSourceVolume
			tt.subVolConfig.IsMirrorDestination = tt.IsMirrorDestination
			tt.subVolConfig.ImportOriginalName = tt.ImportOriginalName
			sourceVolume.Orphaned = tt.Orphaned
			sourceVolume.State = tt.State
			subVolume.State = storage.VolumeStateSubordinate
			subVolume.BackendUUID = tt.backendId
			sourceVolume.BackendUUID = tt.backendId

			volumes := map[string]*storage.Volume{tt.sourceVolumeName: sourceVolume}
			subordinateVolumes := map[string]*storage.Volume{tt.subVolumeName: subVolume}

			// Create orchestrator with fake backend and initial values
			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend
			o.subordinateVolumes = subordinateVolumes
			o.volumes = volumes

			// Add storage classes needed for autogrow policy resolution
			if tt.SourceVolStorageClass != "" {
				scConfig := &storageclass.Config{
					Name: tt.SourceVolStorageClass,
				}
				o.storageClasses[tt.SourceVolStorageClass] = storageclass.New(scConfig)
			}
			if tt.SubVolStorageClass != "" && tt.SubVolStorageClass != tt.SourceVolStorageClass {
				scConfig := &storageclass.Config{
					Name: tt.SubVolStorageClass,
				}
				o.storageClasses[tt.SubVolStorageClass] = storageclass.New(scConfig)
			}

			gotVolumes, err := o.addSubordinateVolume(coreCtx, tt.subVolConfig)
			if !tt.wantErr(t, err, "Unexpected Result") {
				return
			}

			// Only validate result for successful cases
			if err == nil {
				assert.NotNil(t, gotVolumes, "Expected volume to be created")
				assert.Equal(t, tt.subVolConfig.Name, gotVolumes.Config.Name)
				// Note: EffectiveAGPolicy is now set by resolveEffectiveAutogrowPolicy, so we don't compare it directly
			}
		})
	}
}

func TestListSubordinateVolumes(t *testing.T) {
	backendUUID := "1234"
	tests := []struct {
		name                string
		sourceVolumeName    string
		sourceVolConfigName string
		wrongSrcVolName     string
		subVolumeName       string
		bootstrapError      error
		sourceVolConfig     *storage.VolumeConfig
		subVolConfig        *storage.VolumeConfig
		SubordinateVolumes  map[string]interface{}
		wantErr             assert.ErrorAssertionFunc
	}{
		{
			name:                "ListSubordinateVolumesError",
			sourceVolumeName:    "fakeSrcVol",
			sourceVolConfigName: "fakeSrcVol",
			subVolumeName:       "fakeSubordinateVol",
			sourceVolConfig:     tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subVolConfig:        tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:      fmt.Errorf("fake error"),
			wantErr:             assert.Error,
		},
		{
			name:                "ListSubordinateVolumesNoError",
			sourceVolumeName:    "fakeSrcVol",
			sourceVolConfigName: "fakeSrcVol",
			subVolumeName:       "fakeSubordinateVol",
			sourceVolConfig:     tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subVolConfig:        tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:      nil,
			wantErr:             assert.NoError,
		},
		{
			name:                "ListSubordinateVolumesNoVolPassed",
			sourceVolumeName:    "",
			sourceVolConfigName: "",
			subVolumeName:       "fakeSubordinateVol",
			sourceVolConfig:     tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subVolConfig:        tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:      nil,
			wantErr:             assert.NoError,
		},
		{
			name:                "ListSubordinateVolumesWrongVolPassed",
			sourceVolumeName:    "fakeSrcVol",
			sourceVolConfigName: "WrongfakeSrcVol",
			wrongSrcVolName:     "fakeWrongName",
			subVolumeName:       "fakeSubordinateVol",
			sourceVolConfig:     tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subVolConfig:        tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:      nil,
			wantErr:             assert.Error,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config.CurrentDriverContext = config.ContextCSI
			defer func() { config.CurrentDriverContext = "" }()
			mockCtrl := gomock.NewController(t)

			// Create a fake backend with UUID
			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
			mockBackend.EXPECT().GetProtocol(gomock.Any()).Return(config.File).AnyTimes()
			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

			sourceVolume := &storage.Volume{Config: tt.sourceVolConfig}
			subVolume := &storage.Volume{Config: tt.subVolConfig}
			tt.sourceVolConfig.SubordinateVolumes = make(map[string]interface{})
			sourceVolume.Config.SubordinateVolumes[tt.subVolumeName] = nil
			volumes := map[string]*storage.Volume{tt.sourceVolumeName: sourceVolume}
			subordinateVolumes := map[string]*storage.Volume{tt.subVolumeName: subVolume}
			wantVolumes := make([]*storage.VolumeExternal, 0, len(volumes))

			// Create orchestrator with fake backend and initial values
			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend
			o.subordinateVolumes = subordinateVolumes
			o.volumes = volumes
			o.bootstrapError = tt.bootstrapError

			gotVolumes, err := o.ListSubordinateVolumes(ctx(), tt.sourceVolConfigName)
			if err == nil {
				wantVolumes = append(wantVolumes, subVolume.ConstructExternal())
			} else {
				wantVolumes = nil
			}
			if !tt.wantErr(t, err, "Unexpected Result") {
				return
			}
			if !reflect.DeepEqual(gotVolumes, wantVolumes) {
				t.Errorf("TridentOrchestrator.ListSubordinateVolumes() = %v, expected %v", gotVolumes, wantVolumes)
			}
		})
	}
}

func TestGetSubordinateSourceVolume(t *testing.T) {
	backendUUID := "1234"
	tests := []struct {
		name                string
		sourceVolumeName    string
		sourceVolConfigName string
		subordVolumeName    string
		bootstrapError      error
		sourceVolConfig     *storage.VolumeConfig
		subordVolConfig     *storage.VolumeConfig
		wantErr             assert.ErrorAssertionFunc
	}{
		{
			name:                "FindParentVolumeNoError",
			sourceVolumeName:    "fakeSrcVol",
			sourceVolConfigName: "fakeSrcVol",
			subordVolumeName:    "fakeSubordinateVol",
			sourceVolConfig:     tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subordVolConfig:     tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:      nil,
			wantErr:             assert.NoError,
		},
		{
			name:                "FindParentVolumeError",
			sourceVolumeName:    "fakeSrcVol",
			sourceVolConfigName: "fakeSrcVol",
			subordVolumeName:    "fakeSubordinateVol",
			sourceVolConfig:     tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subordVolConfig:     tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:      fmt.Errorf("fake error"),
			wantErr:             assert.Error,
		},
		{
			name:                "FindParentVolumeError_ParentVolumeNotFound",
			sourceVolumeName:    "fakeSrcVol1",
			sourceVolConfigName: "fakeSrcVol",
			subordVolumeName:    "fakeSubordinateVol",
			sourceVolConfig:     tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subordVolConfig:     tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:      nil,
			wantErr:             assert.Error,
		},
		{
			name:                "FindParentVolumeError_SubordinateVolumeNotFound",
			sourceVolumeName:    "fakeSrcVol1",
			sourceVolConfigName: "fakeSrcVol",
			subordVolumeName:    "fakeSubordinateVol1",
			sourceVolConfig:     tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subordVolConfig:     tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:      nil,
			wantErr:             assert.Error,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config.CurrentDriverContext = config.ContextCSI
			defer func() { config.CurrentDriverContext = "" }()
			mockCtrl := gomock.NewController(t)

			// Create a fake backend with UUID
			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
			mockBackend.EXPECT().GetProtocol(gomock.Any()).Return(config.File).AnyTimes()
			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

			sourceVolume := &storage.Volume{Config: tt.sourceVolConfig}
			subordVolume := &storage.Volume{Config: tt.subordVolConfig}
			subordVolume.Config.ShareSourceVolume = sourceVolume.Config.Name
			tt.sourceVolConfig.SubordinateVolumes = make(map[string]interface{})
			volumes := map[string]*storage.Volume{tt.sourceVolumeName: sourceVolume}
			subordinateVolumes := map[string]*storage.Volume{tt.subordVolumeName: subordVolume}
			if tt.subordVolumeName == "fakeSubordinateVol1" {
				subordinateVolumes = map[string]*storage.Volume{}
			}
			var wantVolume *storage.VolumeExternal

			// Create orchestrator with fake backend and initial values
			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend
			o.subordinateVolumes = subordinateVolumes
			o.volumes = volumes
			o.bootstrapError = tt.bootstrapError

			gotVolume, err := o.GetSubordinateSourceVolume(ctx(), tt.subordVolumeName)
			if err == nil {
				wantVolume = sourceVolume.ConstructExternal()
			} else {
				wantVolume = nil
			}
			if !tt.wantErr(t, err, "Unexpected Result") {
				return
			}
			if !reflect.DeepEqual(gotVolume, wantVolume) {
				t.Errorf("TridentOrchestrator.FindParentVolume() = %v, expected %v", gotVolume, wantVolume)
			}
		})
	}
}

func TestListVolumePublicationsForVolumeAndSubordinates(t *testing.T) {
	backendUUID := "1234"
	tests := []struct {
		name                   string
		sourceVolumeName       string
		listVolName            string
		subVolumeName          string
		subVolumeState         storage.VolumeState
		bootstrapError         error
		sourceVolConfig        *storage.VolumeConfig
		subVolConfig           *storage.VolumeConfig
		SubordinateVolumes     map[string]interface{}
		wantVolumePublications []*models.VolumePublication
	}{
		{
			name:                   "TestListVolumePublicationsForVolumeAndSubordinatesWrongVolume",
			sourceVolumeName:       "fakeSrcVol",
			listVolName:            "WrongSrcVolName",
			subVolumeName:          "fakeSubordinateVol",
			subVolumeState:         storage.VolumeStateSubordinate,
			sourceVolConfig:        tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subVolConfig:           tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			wantVolumePublications: []*models.VolumePublication{},
		},
		{
			name:                   "TestListVolumePublicationsForVolumeAndSubordinatesSubVol",
			sourceVolumeName:       "fakeSrcVol",
			listVolName:            "fakeSubordinateVol",
			subVolumeName:          "fakeSubordinateVol",
			subVolumeState:         storage.VolumeStateSubordinate,
			sourceVolConfig:        tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subVolConfig:           tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			wantVolumePublications: []*models.VolumePublication{},
		},
		{
			name:             "TestListVolumePublicationsForVolumeAndSubordinates",
			sourceVolumeName: "fakeSrcVol",
			listVolName:      "fakeSrcVol",
			subVolumeName:    "fakeSubordinateVol",
			subVolumeState:   storage.VolumeStateSubordinate,
			sourceVolConfig:  tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subVolConfig:     tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			wantVolumePublications: []*models.VolumePublication{
				{
					Name:       "foo1/bar1",
					NodeName:   "bar1",
					VolumeName: "fakeSrcVol",
					ReadOnly:   true,
					AccessMode: 1,
				},
				{
					Name:       "foo2/bar2",
					NodeName:   "bar2",
					VolumeName: "fakeSubordinateVol",
					ReadOnly:   true,
					AccessMode: 1,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config.CurrentDriverContext = config.ContextCSI
			defer func() { config.CurrentDriverContext = "" }()
			mockCtrl := gomock.NewController(t)

			// Create a fake backend with UUID
			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
			mockBackend.EXPECT().GetProtocol(gomock.Any()).Return(config.File).AnyTimes()
			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

			// create source and subordinate volumes
			sourceVolume := &storage.Volume{Config: tt.sourceVolConfig}
			subVolume := &storage.Volume{Config: tt.subVolConfig}
			subVolume.State = tt.subVolumeState
			tt.sourceVolConfig.SubordinateVolumes = make(map[string]interface{})
			sourceVolume.Config.SubordinateVolumes[tt.subVolumeName] = nil
			volumes := map[string]*storage.Volume{tt.sourceVolumeName: sourceVolume}
			subordinateVolumes := map[string]*storage.Volume{tt.subVolumeName: subVolume}

			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend
			o.subordinateVolumes = subordinateVolumes
			o.volumes = volumes

			// add the fake publications to orchestrator
			if len(tt.wantVolumePublications) > 0 {
				_ = o.volumePublications.Set(tt.wantVolumePublications[0].VolumeName,
					tt.wantVolumePublications[0].NodeName, tt.wantVolumePublications[0])
				_ = o.volumePublications.Set(tt.wantVolumePublications[1].VolumeName,
					tt.wantVolumePublications[1].NodeName, tt.wantVolumePublications[1])
			}

			gotVolumesPublications := o.listVolumePublicationsForVolumeAndSubordinates(coreCtx, tt.listVolName)

			if !reflect.DeepEqual(gotVolumesPublications, tt.wantVolumePublications) {
				t.Errorf("gotVolumesPublications = %v, expected %v", gotVolumesPublications, tt.wantVolumePublications)
			}
		})
	}
}

func TestAddVolumeWithSubordinateVolume(t *testing.T) {
	const (
		scName         = "fakeSC"
		fullVolumeName = "fakeVolume"
	)
	var wantVolume *storage.VolumeExternal
	var wantErr assert.ErrorAssertionFunc
	wantErr = assert.Error
	orchestrator := getOrchestrator(t, false)

	fullVolumeConfig := tu.GenerateVolumeConfig(
		fullVolumeName, 50, scName,
		config.File,
	)

	fullVolumeConfig.ShareSourceVolume = "fakeSourceVolume"
	Volume := &storage.Volume{Config: fullVolumeConfig}
	gotVolume, err := orchestrator.AddVolume(ctx(), fullVolumeConfig)

	if err == nil {
		wantVolume = Volume.ConstructExternal()
	} else {
		wantVolume = nil
	}
	if !wantErr(t, err, "Unexpected Result") {
		return
	}
	if !reflect.DeepEqual(gotVolume, wantVolume) {
		t.Errorf("GotVolume = %v, expected %v", gotVolume, wantVolume)
	}
	cleanup(t, orchestrator)
}

func TestAddVolumeWhenVolumeExistsAsSubordinateVolume(t *testing.T) {
	const (
		scName         = "fakeSC"
		fullVolumeName = "fakeVolume"
	)
	var wantVolume *storage.VolumeExternal
	var wantErr assert.ErrorAssertionFunc
	wantErr = assert.Error
	orchestrator := getOrchestrator(t, false)

	fullVolumeConfig := tu.GenerateVolumeConfig(
		fullVolumeName, 50, scName,
		config.File,
	)

	Volume := &storage.Volume{Config: fullVolumeConfig}
	orchestrator.subordinateVolumes[fullVolumeConfig.Name] = Volume
	gotVolume, err := orchestrator.AddVolume(ctx(), fullVolumeConfig)

	if err == nil {
		wantVolume = Volume.ConstructExternal()
	} else {
		wantVolume = nil
	}
	if !wantErr(t, err, "Unexpected Result") {
		return
	}
	if !reflect.DeepEqual(gotVolume, wantVolume) {
		t.Errorf("GotVolume = %v, expected %v", gotVolume, wantVolume)
	}
	cleanup(t, orchestrator)
}

func TestResizeSubordinateVolume(t *testing.T) {
	backendUUID := "abcd"
	tests := []struct {
		name             string
		resizeVal        string
		sourceVolumeName string
		subordVolumeName string
		bootstrapError   error
		sourceVolConfig  *storage.VolumeConfig
		subordVolConfig  *storage.VolumeConfig
		wantErr          assert.ErrorAssertionFunc
	}{
		{
			name:             "BootstrapError",
			resizeVal:        "1gi",
			sourceVolumeName: "fakeSrcVol",
			subordVolumeName: "fakeSubordinateVol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subordVolConfig:  tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:   errors.New("bootstrap error"),
			wantErr:          assert.Error,
		},
		{
			name:             "NilSubordinateVolumeError",
			resizeVal:        "1gi",
			sourceVolumeName: "fakeSrcVol",
			subordVolumeName: "fakeSubordinateVol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subordVolConfig:  tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:   nil,
			wantErr:          assert.Error,
		},
		{
			name:             "NilParentVolumeError",
			resizeVal:        "1gi",
			sourceVolumeName: "fakeSrcVol",
			subordVolumeName: "fakeSubordinateVol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subordVolConfig:  tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:   nil,
			wantErr:          assert.Error,
		},
		{
			name:             "UnsupportedResizeValue1",
			resizeVal:        "2xi",
			sourceVolumeName: "fakeSrcVol",
			subordVolumeName: "fakeSubordinateVol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subordVolConfig:  tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:   nil,
			wantErr:          assert.Error,
		},
		{
			name:             "UnsupportedResizeValue2",
			resizeVal:        "-2gi",
			sourceVolumeName: "fakeSrcVol",
			subordVolumeName: "fakeSubordinateVol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subordVolConfig:  tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:   nil,
			wantErr:          assert.Error,
		},
		{
			name:             "UnsupportedSourceSizeValue1",
			resizeVal:        "2gi",
			sourceVolumeName: "fakeSrcVol",
			subordVolumeName: "fakeSubordinateVol",
			sourceVolConfig:  &storage.VolumeConfig{Name: "fakeSrcVol", InternalName: "fakeSrcVol", Size: "1xi", Protocol: config.File, StorageClass: "fakeSC", SnapshotPolicy: "none", SnapshotDir: "none", UnixPermissions: "", VolumeMode: config.Filesystem},
			subordVolConfig:  tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:   nil,
			wantErr:          assert.Error,
		},
		{
			name:             "UnsupportedSourceSizeValue2",
			resizeVal:        "2gi",
			sourceVolumeName: "fakeSrcVol",
			subordVolumeName: "fakeSubordinateVol",
			sourceVolConfig:  &storage.VolumeConfig{Name: "fakeSrcVol", InternalName: "fakeSrcVol", Size: "-1gi", Protocol: config.File, StorageClass: "fakeSC", SnapshotPolicy: "none", SnapshotDir: "none", UnixPermissions: "", VolumeMode: config.Filesystem},
			subordVolConfig:  tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:   nil,
			wantErr:          assert.Error,
		},
		{
			name:             "SubordinateSizeGreaterError",
			resizeVal:        "3Gi",
			sourceVolumeName: "fakeSrcVol",
			subordVolumeName: "fakeSubordinateVol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			subordVolConfig:  tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:   nil,
			wantErr:          assert.Error,
		},
		{
			name:             "PersistentStoreUpdateError",
			resizeVal:        "2Gi",
			sourceVolumeName: "fakeSrcVol",
			subordVolumeName: "fakeSubordinateVol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fakeSrcVol", 2, "fakeSC", config.File),
			subordVolConfig:  tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:   nil,
			wantErr:          assert.Error,
		},
		{
			name:             "PersistentStoreUpdateSuccess",
			resizeVal:        "2Gi",
			sourceVolumeName: "fakeSrcVol",
			subordVolumeName: "fakeSubordinateVol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fakeSrcVol", 2, "fakeSC", config.File),
			subordVolConfig:  tu.GenerateVolumeConfig("fakeSubordinateVol", 1, "fakeSC", config.File),
			bootstrapError:   nil,
			wantErr:          assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sourceVolume := &storage.Volume{Config: tt.sourceVolConfig}
			subordVolume := &storage.Volume{Config: tt.subordVolConfig}
			subordVolume.Config.ShareSourceVolume = tt.sourceVolumeName
			tt.sourceVolConfig.SubordinateVolumes = make(map[string]interface{})
			volumes := map[string]*storage.Volume{tt.sourceVolumeName: sourceVolume}
			subordinateVolumes := map[string]*storage.Volume{tt.subordVolumeName: subordVolume}
			if tt.name == "NilSubordinateVolumeError" {
				subordinateVolumes = map[string]*storage.Volume{tt.subordVolumeName: nil}
			}
			if tt.name == "NilParentVolumeError" {
				volumes = map[string]*storage.Volume{tt.sourceVolumeName: nil}
			}

			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			// Create a fake backend with UUID
			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
			mockBackend.EXPECT().GetProtocol(gomock.Any()).Return(config.File).AnyTimes()
			mockBackend.EXPECT().GetDriverName().Return("baz").AnyTimes()
			mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
			mockBackend.EXPECT().Name().Return("mockBackend").AnyTimes()

			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			if tt.name == "PersistentStoreUpdateError" {
				mockStoreClient.EXPECT().UpdateVolume(coreCtx,
					gomock.Any()).Return(errors.New("persistent store update failed"))
			} else {
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, gomock.Any()).Return(nil).AnyTimes()
			}

			// Create orchestrator with fake backend and initial values
			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend
			o.subordinateVolumes = subordinateVolumes
			o.volumes = volumes
			o.bootstrapError = tt.bootstrapError

			err := o.ResizeVolume(ctx(), tt.subordVolumeName, tt.resizeVal)
			tt.wantErr(t, err, "Unexpected Result")
		})
	}
}

func TestResizeVolume(t *testing.T) {
	backendUUID := "abcd"
	volName := "fakeSrcVol"
	volConfig := tu.GenerateVolumeConfig(volName, 1, "fakeSC", config.File)
	volConfig.SubordinateVolumes = make(map[string]interface{})

	tests := []struct {
		name    string
		wantErr assert.ErrorAssertionFunc
	}{
		{
			name:    "VolumeNotFoundError",
			wantErr: assert.Error,
		},
		{
			name:    "VolumeStateIsDeletingError",
			wantErr: assert.Error,
		},
		{
			name:    "AddVolumeTransactionError",
			wantErr: assert.Error,
		},
		{
			name:    "BackendNotFoundError",
			wantErr: assert.Error,
		},
		{
			name:    "BackendResizeVolumeError",
			wantErr: assert.Error,
		},
		{
			name:    "PersistentStoreUpdateError",
			wantErr: assert.Error,
		},
		{
			name:    "DeleteVolumeTranxError",
			wantErr: assert.Error,
		},
		{
			name:    "PersistentStoreUpdateSuccess",
			wantErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vol := &storage.Volume{Config: volConfig}
			vol.Orphaned = true
			volumes := map[string]*storage.Volume{}
			if tt.name != "VolumeNotFoundError" {
				volumes[volName] = vol
			}
			if tt.name == "VolumeStateIsDeletingError" {
				vol.State = storage.VolumeStateDeleting
			}
			if tt.name != "BackendNotFoundError" {
				vol.BackendUUID = backendUUID
			}

			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			// Create a fake backend with UUID
			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
			mockBackend.EXPECT().GetProtocol(gomock.Any()).Return(config.File).AnyTimes()
			mockBackend.EXPECT().GetDriverName().Return("baz").AnyTimes()
			mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
			mockBackend.EXPECT().Name().Return("mockBackend").AnyTimes()
			if tt.name == "BackendResizeVolumeError" {
				mockBackend.EXPECT().ResizeVolume(coreCtx, gomock.Any(),
					gomock.Any()).Return(errors.New("unable to resize"))
			} else {
				mockBackend.EXPECT().ResizeVolume(coreCtx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			}

			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			mockStoreClient.EXPECT().GetVolumeTransaction(coreCtx, gomock.Any()).Return(nil, nil).AnyTimes()
			if tt.name == "DeleteVolumeTranxError" {
				mockStoreClient.EXPECT().DeleteVolumeTransaction(coreCtx,
					gomock.Any()).Return(errors.New("delete failed"))
			} else {
				mockStoreClient.EXPECT().DeleteVolumeTransaction(coreCtx, gomock.Any()).Return(nil).AnyTimes()
			}
			if tt.name == "AddVolumeTransactionError" {
				mockStoreClient.EXPECT().AddVolumeTransaction(coreCtx,
					gomock.Any()).Return(errors.New("failed to add to transaction"))
			} else {
				mockStoreClient.EXPECT().AddVolumeTransaction(coreCtx, gomock.Any()).Return(nil).AnyTimes()
			}
			if tt.name == "PersistentStoreUpdateError" {
				mockStoreClient.EXPECT().UpdateVolume(coreCtx,
					gomock.Any()).Return(errors.New("persistent store update failed"))
			} else {
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, gomock.Any()).Return(nil).AnyTimes()
			}

			// Create orchestrator with fake backend and initial values
			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend
			o.volumes = volumes

			err := o.ResizeVolume(ctx(), volName, "2gi")
			tt.wantErr(t, err, "Unexpected Result")
		})
	}
}

func TestHandleFailedTranxResizeVolume(t *testing.T) {
	backendUUID := "abcd"
	tests := []struct {
		name    string
		wantErr assert.ErrorAssertionFunc
	}{
		{
			name:    "VolumeNotPresent",
			wantErr: assert.Error,
		},
		{
			name:    "BackendNotFoundError",
			wantErr: assert.NoError,
		},
		{
			name:    "ResizeVolumeSuccess",
			wantErr: assert.NoError,
		},
		{
			name:    "ResizeVolumeFail",
			wantErr: assert.Error,
		},
	}
	vc := tu.GenerateVolumeConfig("fakeVol", 1, "fakeSC", config.File)
	svt := &storage.VolumeTransaction{Op: storage.ResizeVolume, Config: vc}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vol := &storage.Volume{Config: vc}
			if tt.name == "VolumeNotPresent" || tt.name == "ResizeVolumeSuccess" {
				vol.BackendUUID = backendUUID
			}
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			// Create a fake backend with UUID
			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			mockStoreClient.EXPECT().UpdateVolume(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			if tt.name == "VolumeNotPresent" {
				mockStoreClient.EXPECT().DeleteVolumeTransaction(gomock.Any(),
					gomock.Any()).Return(errors.New("delete failed"))
			} else {
				mockStoreClient.EXPECT().DeleteVolumeTransaction(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			}
			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend
			if tt.name == "ResizeVolumeSuccess" || tt.name == "ResizeVolumeFail" {
				o.volumes = map[string]*storage.Volume{"fakeVol": vol}
			}
			err := o.handleFailedTransaction(ctx(), svt)
			tt.wantErr(t, err, "Unexpected Result")
		})
	}
}

func TestDeleteSubordinateVolume(t *testing.T) {
	backendUUID := "abcd"
	sc := "fakeSC"
	srcVolName := "fakeSrcVol"
	subVolName := "fakeSubordinateVol"

	tests := []struct {
		name    string
		wantErr assert.ErrorAssertionFunc
	}{
		{
			name:    "VolumeNotFound",
			wantErr: assert.Error,
		},
		{
			name:    "FailedToDeleteVolumeFromPersistentStore",
			wantErr: assert.Error,
		},
		{
			name:    "SharedSourceVolumeNotFound",
			wantErr: assert.NoError,
		},
		{
			name:    "ErrorDeletingSourceVolume",
			wantErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sourceVolume := &storage.Volume{State: storage.VolumeStateDeleting, BackendUUID: backendUUID}
			sourceVolume.Config = tu.GenerateVolumeConfig(srcVolName, 1, sc, config.File)
			sourceVolume.Config.SubordinateVolumes = map[string]interface{}{subVolName: nil}

			subordVolume := &storage.Volume{Config: tu.GenerateVolumeConfig(subVolName, 1, sc, config.File)}
			if tt.name != "SharedSourceVolumeNotFound" {
				subordVolume.Config.ShareSourceVolume = srcVolName
			}

			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().RemoveVolume(coreCtx, gomock.Any()).Return(errors.New("error")).AnyTimes()

			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			if tt.name == "FailedToDeleteVolumeFromPersistentStore" {
				mockStoreClient.EXPECT().DeleteVolume(coreCtx, gomock.Any()).Return(errors.New("delete failed"))
			} else {
				mockStoreClient.EXPECT().DeleteVolume(coreCtx, gomock.Any()).Return(nil).AnyTimes()
			}

			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend
			o.volumes[srcVolName] = sourceVolume
			if tt.name != "VolumeNotFound" {
				o.subordinateVolumes[subVolName] = subordVolume
			}

			err := o.deleteSubordinateVolume(coreCtx, subVolName)
			tt.wantErr(t, err, "Unexpected result")
		})
	}

	// Calling deleteSubordinateVolume from DeleteVolume function
	t.Run("DeleteSubVolFromDeleteVol", func(t *testing.T) {
		srcVolConfig := tu.GenerateVolumeConfig(srcVolName, 1, sc, config.File)
		srcVol := &storage.Volume{Config: srcVolConfig, BackendUUID: backendUUID}
		srcVol.Config.SubordinateVolumes = map[string]interface{}{subVolName: nil}

		subVolConfig := tu.GenerateVolumeConfig(subVolName, 1, sc, config.File)
		subVol := &storage.Volume{Config: subVolConfig}
		subVol.Config.ShareSourceVolume = srcVolName

		mockCtrl := gomock.NewController(t)
		defer mockCtrl.Finish()

		mockBackend := mockstorage.NewMockBackend(mockCtrl)
		mockBackend.EXPECT().RemoveVolume(ctx(), gomock.Any()).Return(errors.New("error")).AnyTimes()
		mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
		mockBackend.EXPECT().GetDriverName().Return("baz").AnyTimes()
		mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
		mockBackend.EXPECT().Name().Return("mockBackend").AnyTimes()

		mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
		mockStoreClient.EXPECT().DeleteVolume(coreCtx, gomock.Any()).Return(errors.New("delete failed"))

		o := getOrchestrator(t, false)
		o.storeClient = mockStoreClient
		o.backends[backendUUID] = mockBackend
		o.subordinateVolumes[subVolName] = subVol
		o.volumes[srcVolName] = srcVol

		err := o.DeleteVolume(ctx(), subVolName)
		assert.Error(t, err, "delete failed")
	})
}

func TestDeleteVolume(t *testing.T) {
	backendUUID := "abcd"
	srcVolName := "fakeSrcVol"
	cloneVolName := "cloneVol"
	sc := "fakeSC"

	publicDeleteVolumeTests := []struct {
		name             string
		sourceVolumeName string
		sourceVolConfig  *storage.VolumeConfig
		wantErr          assert.ErrorAssertionFunc
	}{
		{
			name:             "FailedToAddTranx",
			sourceVolumeName: "fakeSrcVol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			wantErr:          assert.Error,
		},
		{
			name:             "FailedToDeleteTranx",
			sourceVolumeName: "fakeSrcVol",
			sourceVolConfig:  tu.GenerateVolumeConfig("fakeSrcVol", 1, "fakeSC", config.File),
			wantErr:          assert.Error,
		},
	}

	for _, tt := range publicDeleteVolumeTests {
		t.Run(tt.name, func(t *testing.T) {
			sourceVolume := &storage.Volume{Config: tt.sourceVolConfig, BackendUUID: backendUUID, Orphaned: true}
			sourceVolume.State = storage.VolumeStateDeleting

			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().RemoveVolume(coreCtx, gomock.Any()).Return(errors.New("error")).AnyTimes()
			mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
			mockBackend.EXPECT().GetDriverName().Return("baz").AnyTimes()
			mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
			mockBackend.EXPECT().Name().Return("mockBackend").AnyTimes()

			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			mockStoreClient.EXPECT().DeleteVolumeTransaction(coreCtx,
				gomock.Any()).Return(errors.New("failed to delete tranx")).AnyTimes()
			if tt.name == "FailedToAddTranx" {
				mockStoreClient.EXPECT().GetVolumeTransaction(coreCtx, gomock.Any()).Return(nil,
					errors.New("falied to get tranx"))
			} else {
				mockStoreClient.EXPECT().GetVolumeTransaction(coreCtx, gomock.Any()).Return(nil, nil)
				mockStoreClient.EXPECT().AddVolumeTransaction(coreCtx, gomock.Any()).Return(nil)
			}

			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend
			o.volumes[tt.sourceVolumeName] = sourceVolume

			err := o.DeleteVolume(ctx(), tt.sourceVolumeName)
			tt.wantErr(t, err, "Unexpected result")
		})
	}

	privateDeleteVolumeTests := []struct {
		name    string
		wantErr assert.ErrorAssertionFunc
	}{
		{
			name:    "HasSubordinateVolume",
			wantErr: assert.NoError,
		},
		{
			name:    "HasSubordinateVolumeError",
			wantErr: assert.Error,
		},
		{
			name:    "BackendNilError",
			wantErr: assert.Error,
		},
		{
			name:    "DeleteFromPersistentStoreError",
			wantErr: assert.Error,
		},
		{
			name:    "DeleteClone",
			wantErr: assert.NoError,
		},
		{
			name:    "DeleteBackendError",
			wantErr: assert.Error,
		},
	}

	for _, tt := range privateDeleteVolumeTests {
		t.Run(tt.name, func(t *testing.T) {
			sourceVolume := &storage.Volume{State: storage.VolumeStateDeleting, BackendUUID: backendUUID, Orphaned: true}
			sourceVolume.Config = tu.GenerateVolumeConfig(srcVolName, 1, sc, config.File)
			sourceVolume.Config.CloneSourceVolume = cloneVolName
			if tt.name == "HasSubordinateVolume" || tt.name == "HasSubordinateVolumeError" {
				sourceVolume.Config.SubordinateVolumes = map[string]interface{}{"dummyVol": nil}
			}
			if tt.name == "BackendNilError" {
				sourceVolume.BackendUUID = "dummyBackend"
			}

			var cloneVolume *storage.Volume
			if tt.name == "DeleteClone" {
				cloneVolume = &storage.Volume{Config: tu.GenerateVolumeConfig(cloneVolName, 1, sc, config.File)}
				cloneVolume.State = storage.VolumeStateDeleting
				cloneVolume.Config.SubordinateVolumes = map[string]interface{}{"dummyVol": nil}
			}

			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
			mockBackend.EXPECT().GetDriverName().Return("baz").AnyTimes()
			mockBackend.EXPECT().Name().Return("mockBackend").AnyTimes()
			if tt.name == "DeleteBackendError" {
				mockBackend.EXPECT().HasVolumes().Return(false)
				mockBackend.EXPECT().State().Return(storage.Deleting)
			} else {
				mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
			}
			if tt.name == "DeleteFromPersistentStoreError" {
				mockBackend.EXPECT().RemoveVolume(coreCtx, gomock.Any()).Return(errors.NotManagedError("not managed"))
			} else {
				mockBackend.EXPECT().RemoveVolume(coreCtx, gomock.Any()).Return(nil).AnyTimes()
			}

			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			mockStoreClient.EXPECT().DeleteVolumeTransaction(coreCtx,
				gomock.Any()).Return(errors.New("failed to delete tranx")).AnyTimes()
			if tt.name == "HasSubordinateVolumeError" || tt.name == "DeleteClone" {
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, gomock.Any()).Return(errors.New("error updating volume"))
			} else {
				mockStoreClient.EXPECT().UpdateVolume(coreCtx, gomock.Any()).Return(nil).AnyTimes()
			}
			if tt.name == "BackendNilError" || tt.name == "DeleteFromPersistentStoreError" {
				mockStoreClient.EXPECT().DeleteVolume(coreCtx, gomock.Any()).Return(errors.New("unable to delete"))
			} else {
				mockStoreClient.EXPECT().DeleteVolume(coreCtx, gomock.Any()).Return(nil).AnyTimes()
			}
			if tt.name == "DeleteBackendError" {
				mockStoreClient.EXPECT().DeleteBackend(coreCtx,
					gomock.Any()).Return(errors.New("delete backend failed"))
			}

			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend
			o.volumes[srcVolName] = sourceVolume
			if tt.name == "DeleteClone" {
				o.volumes[cloneVolName] = cloneVolume
			}

			err := o.deleteVolume(coreCtx, srcVolName)
			tt.wantErr(t, err, "Unexpected result")
		})
	}
}

func TestHandleFailedDeleteVolumeError(t *testing.T) {
	backendUUID := "abcd"
	srcVolName := "fakeSrcVol"
	sc := "fakeSC"
	volConfig := tu.GenerateVolumeConfig(srcVolName, 1, sc, config.File)
	tnx := &storage.VolumeTransaction{Op: storage.DeleteVolume, Config: volConfig}
	sourceVolume := &storage.Volume{Config: volConfig, BackendUUID: backendUUID}

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().GetDriverName().Return("baz").AnyTimes()
	mockBackend.EXPECT().Name().Return("mockBackend").AnyTimes()
	mockBackend.EXPECT().RemoveVolume(gomock.Any(), gomock.Any()).Return(nil)

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	mockStoreClient.EXPECT().DeleteVolume(gomock.Any(), gomock.Any()).Return(errors.New("unable to delete volume"))
	mockStoreClient.EXPECT().DeleteVolumeTransaction(gomock.Any(),
		gomock.Any()).Return(errors.New("unable to delete transaction"))

	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient
	o.backends[backendUUID] = mockBackend
	o.volumes[srcVolName] = sourceVolume

	err := o.handleFailedTransaction(ctx(), tnx)
	assert.Error(t, err, "failed to delete volume transaction")
}

func TestCreateSnapshotError(t *testing.T) {
	backendUUID := "abcd"
	// snap that already exists in o.snapshots
	sc1 := &storage.SnapshotConfig{Name: "snap1", VolumeName: "vol1"}
	id1 := sc1.ID()
	// snap of volume in deleting state
	sc2 := &storage.SnapshotConfig{Name: "snap2", VolumeName: "vol2"}
	vol2 := &storage.Volume{Config: &storage.VolumeConfig{Name: "vol2"}, State: storage.VolumeStateDeleting}
	// snap and vol used in other tests
	sc3 := &storage.SnapshotConfig{Name: "snap3", VolumeName: "vol3", Version: "1", InternalName: "snap3", VolumeInternalName: "snap3"}
	vol3 := &storage.Volume{Config: &storage.VolumeConfig{Name: "vol3", InternalName: "vol3"}, BackendUUID: backendUUID}
	snap3 := &storage.Snapshot{Config: sc3, Created: "1pm", SizeBytes: 100, State: storage.SnapshotStateCreating}

	tests := []struct {
		name       string
		snapConfig *storage.SnapshotConfig
		vol        *storage.Volume
	}{
		{
			name:       "SnapshotExists",
			snapConfig: sc1,
			vol:        vol2,
		},
		{
			name:       "VolumeNotFound",
			snapConfig: &storage.SnapshotConfig{Name: "dummy", VolumeName: "dummy"},
			vol:        vol2,
		},
		{
			name:       "VolumeInDeletingState",
			snapConfig: sc2,
			vol:        vol2,
		},
		{
			name:       "BackendNotFound",
			snapConfig: &storage.SnapshotConfig{Name: "snap3", VolumeName: "vol3"},
			vol:        &storage.Volume{Config: &storage.VolumeConfig{Name: "vol3"}, BackendUUID: "dummy"},
		},
		{
			name:       "SnapshotNotPossible",
			snapConfig: sc3,
			vol:        vol3,
		},
		{
			name:       "AddVolumeTranxError",
			snapConfig: sc3,
			vol:        vol3,
		},
		{
			name:       "MaxLimitError",
			snapConfig: sc3,
			vol:        vol3,
		},
		{
			name:       "CreateSnapshotError",
			snapConfig: sc3,
			vol:        vol3,
		},
		{
			name:       "AddSnapshotError",
			snapConfig: sc3,
			vol:        vol3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
			mockBackend.EXPECT().Name().Return("backend").AnyTimes()
			mockBackend.EXPECT().GetDriverName().Return("driver").AnyTimes()
			mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
			if tt.name == "SnapshotNotPossible" {
				mockBackend.EXPECT().CanSnapshot(coreCtx, gomock.Any(),
					gomock.Any()).Return(errors.New("cannot take snapshot"))
			} else {
				mockBackend.EXPECT().CanSnapshot(coreCtx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			}

			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			if tt.name == "AddVolumeTranxError" {
				mockStoreClient.EXPECT().GetVolumeTransaction(coreCtx, gomock.Any()).Return(nil,
					errors.New("error getting transaction"))
			} else {
				mockStoreClient.EXPECT().GetVolumeTransaction(coreCtx, gomock.Any()).Return(nil, nil).AnyTimes()
				mockStoreClient.EXPECT().AddVolumeTransaction(coreCtx, gomock.Any()).Return(nil).AnyTimes()
			}
			if tt.name == "MaxLimitError" {
				mockBackend.EXPECT().CreateSnapshot(coreCtx, gomock.Any(), gomock.Any()).Return(nil,
					errors.MaxLimitReachedError("error"))
				mockStoreClient.EXPECT().DeleteVolumeTransaction(coreCtx,
					gomock.Any()).Return(errors.New("failed to delete transaction"))
			}
			if tt.name == "CreateSnapshotError" {
				mockBackend.EXPECT().CreateSnapshot(coreCtx, gomock.Any(), gomock.Any()).Return(nil,
					errors.New("failed to create snapshot"))
				mockStoreClient.EXPECT().DeleteVolumeTransaction(coreCtx, gomock.Any()).Return(nil)
			}

			if tt.name == "AddSnapshotError" {
				mockBackend.EXPECT().CreateSnapshot(coreCtx, gomock.Any(), gomock.Any()).Return(snap3, nil)
				mockBackend.EXPECT().DeleteSnapshot(coreCtx, gomock.Any(),
					gomock.Any()).Return(errors.New("cleanup error"))
				mockStoreClient.EXPECT().AddSnapshot(coreCtx, gomock.Any()).Return(errors.New("failed to add snapshot"))
			}

			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.backends[backendUUID] = mockBackend
			o.snapshots[id1] = &storage.Snapshot{Config: sc1}
			o.volumes[tt.vol.Config.Name] = tt.vol

			_, err := o.CreateSnapshot(ctx(), tt.snapConfig)
			assert.Error(t, err, "unexpected error")
		})
	}
}

func TestRestoreSnapshot_BootstrapError(t *testing.T) {
	snapName := "snap"
	volName := "vol"

	o := getOrchestrator(t, false)
	o.bootstrapError = errors.New("failed")

	err := o.RestoreSnapshot(ctx(), volName, snapName)

	assert.Error(t, err, "RestoreSnapshot should have failed")
}

func TestRestoreSnapshot_VolumeNotFound(t *testing.T) {
	snapName := "snap"
	volName := "vol"

	o := getOrchestrator(t, false)

	err := o.RestoreSnapshot(ctx(), volName, snapName)

	assert.Error(t, err, "RestoreSnapshot should have failed")
}

func TestRestoreSnapshot_SnapshotNotFound(t *testing.T) {
	o := getOrchestrator(t, false)

	backendUUID := "abcd"
	snapName := "snap"
	volName := "vol"
	volConfig := &storage.VolumeConfig{Name: volName}

	o.volumes[volName] = &storage.Volume{Config: volConfig, BackendUUID: backendUUID}

	err := o.RestoreSnapshot(ctx(), volName, snapName)

	assert.Error(t, err, "RestoreSnapshot should have failed")
}

func TestRestoreSnapshot_BackendNotFound(t *testing.T) {
	o := getOrchestrator(t, false)

	backendUUID := "abcd"
	snapName := "snap"
	volName := "vol"
	snapID := storage.MakeSnapshotID(volName, snapName)
	snapConfig := &storage.SnapshotConfig{Name: snapName, VolumeName: volName}
	volConfig := &storage.VolumeConfig{Name: volName}

	o.snapshots[snapID] = &storage.Snapshot{Config: snapConfig}
	o.volumes[volName] = &storage.Volume{Config: volConfig, BackendUUID: backendUUID}

	err := o.RestoreSnapshot(ctx(), volName, snapName)

	assert.Error(t, err, "RestoreSnapshot should have failed")
}

func TestRestoreSnapshot_VolumeHasPublications(t *testing.T) {
	o := getOrchestrator(t, false)

	backendUUID := "abcd"
	backendName := "xyz"
	snapName := "snap"
	volName := "vol"
	nodeName := "node"
	snapID := storage.MakeSnapshotID(volName, snapName)
	snapConfig := &storage.SnapshotConfig{Name: snapName, VolumeName: volName}
	volConfig := &storage.VolumeConfig{Name: volName}
	node := &models.Node{Name: nodeName}
	publication := &models.VolumePublication{
		Name:       volName + "/" + nodeName,
		NodeName:   nodeName,
		VolumeName: volName,
		ReadOnly:   false,
		AccessMode: 1,
	}

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	mockBackend := mockstorage.NewMockBackend(mockCtrl)

	mockBackend.EXPECT().Name().Return(backendName).AnyTimes()
	mockBackend.EXPECT().GetDriverName().Return("driverName").AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()

	o.snapshots[snapID] = &storage.Snapshot{Config: snapConfig}
	o.volumes[volName] = &storage.Volume{Config: volConfig, BackendUUID: backendUUID}
	o.backends[backendUUID] = mockBackend
	o.nodes.Set(nodeName, node)
	_ = o.volumePublications.Set(volName, nodeName, publication)

	err := o.RestoreSnapshot(ctx(), volName, snapName)

	assert.Error(t, err, "RestoreSnapshot should have failed")
}

func TestRestoreSnapshot_RestoreFailed(t *testing.T) {
	o := getOrchestrator(t, false)

	backendUUID := "abcd"
	backendName := "xyz"
	snapName := "snap"
	volName := "vol"
	snapID := storage.MakeSnapshotID(volName, snapName)
	snapConfig := &storage.SnapshotConfig{Name: snapName, VolumeName: volName}
	volConfig := &storage.VolumeConfig{Name: volName}

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	mockBackend := mockstorage.NewMockBackend(mockCtrl)

	mockBackend.EXPECT().Name().Return(backendName).AnyTimes()
	mockBackend.EXPECT().GetDriverName().Return("driverName").AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().RestoreSnapshot(coreCtx, snapConfig, volConfig).Return(errors.New("failed"))

	o.snapshots[snapID] = &storage.Snapshot{Config: snapConfig}
	o.volumes[volName] = &storage.Volume{Config: volConfig, BackendUUID: backendUUID}
	o.backends[backendUUID] = mockBackend

	err := o.RestoreSnapshot(ctx(), volName, snapName)

	assert.Error(t, err, "RestoreSnapshot should have failed")
}

func TestRestoreSnapshot(t *testing.T) {
	o := getOrchestrator(t, false)

	backendUUID := "abcd"
	backendName := "xyz"
	snapName := "snap"
	volName := "vol"
	snapID := storage.MakeSnapshotID(volName, snapName)
	snapConfig := &storage.SnapshotConfig{Name: snapName, VolumeName: volName}
	volConfig := &storage.VolumeConfig{Name: volName}

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	mockBackend := mockstorage.NewMockBackend(mockCtrl)

	mockBackend.EXPECT().Name().Return(backendName).AnyTimes()
	mockBackend.EXPECT().GetDriverName().Return("driverName").AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().RestoreSnapshot(coreCtx, snapConfig, volConfig).Return(nil)

	o.snapshots[snapID] = &storage.Snapshot{Config: snapConfig}
	o.volumes[volName] = &storage.Volume{Config: volConfig, BackendUUID: backendUUID}
	o.backends[backendUUID] = mockBackend

	err := o.RestoreSnapshot(ctx(), volName, snapName)

	assert.NoError(t, err, "RestoreSnapshot should not have failed")
}

func TestImportSnapshot_SnapshotAlreadyExists(t *testing.T) {
	o := getOrchestrator(t, false)

	backendUUID := "test-backend"
	volumeName := "pvc-e9748b6b-8240-4fd8-97bc-868bf064ecd4"
	volumeInternalName := "trident_pvc_e9748b6b_8240_4fd8_97bc_868bf064ecd4"
	snapName := "snapshot-import"
	snapInternalName := "snap.2023-05-23_175116"
	snapConfig := &storage.SnapshotConfig{
		Version:            "1",
		Name:               snapName,
		VolumeName:         volumeName,
		InternalName:       snapInternalName,
		VolumeInternalName: volumeInternalName,
		ImportNotManaged:   true,
	}
	snapshot := &storage.Snapshot{
		Config:    snapConfig,
		Created:   "2023-05-15T17:04:09Z",
		SizeBytes: 1024,
	}

	// Initialize mocks.
	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)

	// Set up common mock expectations between test cases.
	mockBackend.EXPECT().GetDriverName().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().Name().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()

	// Set up test case specific mock expectations and inject mocks into core.
	o.snapshots[snapConfig.ID()] = snapshot

	// Call method under test and make assertions.
	importedSnap, err := o.ImportSnapshot(ctx(), snapConfig)
	assert.Error(t, err)
	assert.True(t, errors.IsFoundError(err))
	assert.Nil(t, importedSnap)
}

func TestImportSnapshot_SourceVolumeNotFound(t *testing.T) {
	o := getOrchestrator(t, false)

	backendUUID := "test-backend"
	volumeName := "pvc-e9748b6b-8240-4fd8-97bc-868bf064ecd4"
	volumeInternalName := "trident_pvc_e9748b6b_8240_4fd8_97bc_868bf064ecd4"
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Version:             "",
			Name:                volumeName,
			InternalName:        volumeInternalName,
			ImportOriginalName:  "import-" + volumeName,
			ImportBackendUUID:   "import-" + backendUUID,
			ImportNotManaged:    false,
			LUKSPassphraseNames: nil,
		},
		BackendUUID: backendUUID,
	}
	snapName := "snapshot-import"
	snapInternalName := "snap.2023-05-23_175116"
	snapConfig := &storage.SnapshotConfig{
		Version:            "1",
		Name:               snapName,
		VolumeName:         volumeName,
		InternalName:       snapInternalName,
		VolumeInternalName: volumeInternalName,
		ImportNotManaged:   true,
	}

	// Initialize mocks.
	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)

	// Set up common mock expectations between test cases.
	mockBackend.EXPECT().GetDriverName().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().Name().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()

	// Set up test case specific mock expectations and inject mocks into core.
	o.backends[volume.BackendUUID] = mockBackend

	// Call method under test and make assertions.
	importedSnap, err := o.ImportSnapshot(ctx(), snapConfig)
	assert.Error(t, err)
	assert.True(t, errors.IsNotFoundError(err))
	assert.Nil(t, importedSnap)
}

func TestImportSnapshot_BackendNotfound(t *testing.T) {
	o := getOrchestrator(t, false)

	// Initialize variables used in all subtests.
	backendUUID := "test-backend"
	volumeName := "pvc-e9748b6b-8240-4fd8-97bc-868bf064ecd4"
	volumeInternalName := "trident_pvc_e9748b6b_8240_4fd8_97bc_868bf064ecd4"
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Version:             "",
			Name:                volumeName,
			InternalName:        volumeInternalName,
			ImportOriginalName:  "import-" + volumeName,
			ImportBackendUUID:   "import-" + backendUUID,
			ImportNotManaged:    false,
			LUKSPassphraseNames: nil,
		},
		BackendUUID: backendUUID,
	}
	snapName := "snapshot-import"
	snapInternalName := "snap.2023-05-23_175116"
	snapConfig := &storage.SnapshotConfig{
		Version:            "1",
		Name:               snapName,
		VolumeName:         volumeName,
		InternalName:       snapInternalName,
		VolumeInternalName: volumeInternalName,
		ImportNotManaged:   true,
	}

	// Initialize mocks.
	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)

	// Set up common mock expectations between test cases.
	mockBackend.EXPECT().GetDriverName().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().Name().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()

	// Set up test case specific mock expectations and inject mocks into core.
	o.volumes[snapConfig.VolumeName] = volume

	// Call method under test and make assertions.
	importedSnap, err := o.ImportSnapshot(ctx(), snapConfig)
	assert.Error(t, err)
	assert.True(t, errors.IsNotFoundError(err))
	assert.Nil(t, importedSnap)
}

func TestImportSnapshot_SnapshotNotFound(t *testing.T) {
	o := getOrchestrator(t, false)

	// Initialize variables used in all subtests.
	backendUUID := "test-backend"
	volumeName := "pvc-e9748b6b-8240-4fd8-97bc-868bf064ecd4"
	volumeInternalName := "trident_pvc_e9748b6b_8240_4fd8_97bc_868bf064ecd4"
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Version:             "",
			Name:                volumeName,
			InternalName:        volumeInternalName,
			ImportOriginalName:  "import-" + volumeName,
			ImportBackendUUID:   "import-" + backendUUID,
			ImportNotManaged:    false,
			LUKSPassphraseNames: nil,
		},
		BackendUUID: backendUUID,
	}
	snapName := "snapshot-import"
	snapInternalName := "snap.2023-05-23_175116"
	snapConfig := &storage.SnapshotConfig{
		Version:            "1",
		Name:               snapName,
		VolumeName:         volumeName,
		InternalName:       snapInternalName,
		VolumeInternalName: volumeInternalName,
		ImportNotManaged:   true,
	}

	// Initialize mocks.
	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)

	// Set up common mock expectations between test cases.
	mockBackend.EXPECT().GetDriverName().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().Name().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()

	// Set up test case specific mock expectations and inject mocks into core.
	mockBackend.EXPECT().GetSnapshot(
		gomock.Any(), snapConfig, volume.Config,
	).Return(nil, errors.NotFoundError("not found"))

	o.backends[volume.BackendUUID] = mockBackend
	o.volumes[snapConfig.VolumeName] = volume

	// Call method under test and make assertions.
	importedSnap, err := o.ImportSnapshot(ctx(), snapConfig)
	assert.Error(t, err)
	assert.True(t, errors.IsNotFoundError(err))
	assert.Nil(t, importedSnap)
}

func TestImportSnapshot_FailToGetBackendSnapshot(t *testing.T) {
	o := getOrchestrator(t, false)

	// Initialize variables used in all subtests.
	backendUUID := "test-backend"
	volumeName := "pvc-e9748b6b-8240-4fd8-97bc-868bf064ecd4"
	volumeInternalName := "trident_pvc_e9748b6b_8240_4fd8_97bc_868bf064ecd4"
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Version:             "",
			Name:                volumeName,
			InternalName:        volumeInternalName,
			ImportOriginalName:  "import-" + volumeName,
			ImportBackendUUID:   "import-" + backendUUID,
			ImportNotManaged:    false,
			LUKSPassphraseNames: nil,
		},
		BackendUUID: backendUUID,
	}
	snapName := "snapshot-import"
	snapInternalName := "snap.2023-05-23_175116"
	snapConfig := &storage.SnapshotConfig{
		Version:            "1",
		Name:               snapName,
		VolumeName:         volumeName,
		InternalName:       snapInternalName,
		VolumeInternalName: volumeInternalName,
		ImportNotManaged:   true,
	}

	// Initialize mocks.
	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)

	// Set up common mock expectations between test cases.
	mockBackend.EXPECT().GetDriverName().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().Name().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()

	// Set up test case specific mock expectations and inject mocks into core.
	mockBackend.EXPECT().GetSnapshot(
		gomock.Any(), snapConfig, volume.Config,
	).Return(nil, errors.New("backend error"))

	o.backends[volume.BackendUUID] = mockBackend
	o.volumes[snapConfig.VolumeName] = volume

	// Call method under test and make assertions.
	importedSnap, err := o.ImportSnapshot(ctx(), snapConfig)
	assert.Error(t, err)
	assert.Nil(t, importedSnap)
}

func TestImportSnapshot_FailToAddSnapshot(t *testing.T) {
	o := getOrchestrator(t, false)

	// Initialize variables used in all subtests.
	backendUUID := "test-backend"
	volumeName := "pvc-e9748b6b-8240-4fd8-97bc-868bf064ecd4"
	volumeInternalName := "trident_pvc_e9748b6b_8240_4fd8_97bc_868bf064ecd4"
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Version:             "",
			Name:                volumeName,
			InternalName:        volumeInternalName,
			ImportOriginalName:  "import-" + volumeName,
			ImportBackendUUID:   "import-" + backendUUID,
			ImportNotManaged:    false,
			LUKSPassphraseNames: nil,
		},
		BackendUUID: backendUUID,
	}
	snapName := "snapshot-import"
	snapInternalName := "snap.2023-05-23_175116"
	snapConfig := &storage.SnapshotConfig{
		Version:            "1",
		Name:               snapName,
		VolumeName:         volumeName,
		InternalName:       snapInternalName,
		VolumeInternalName: volumeInternalName,
		ImportNotManaged:   true,
	}
	snapshot := &storage.Snapshot{
		Config:    snapConfig,
		Created:   "2023-05-15T17:04:09Z",
		SizeBytes: 1024,
	}

	// Initialize mocks.
	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockStore := mockpersistentstore.NewMockStoreClient(mockCtrl)

	// Set up common mock expectations between test cases.
	mockBackend.EXPECT().GetDriverName().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().Name().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()

	// Set up test case specific mock expectations and inject mocks into core.
	mockBackend.EXPECT().GetSnapshot(
		gomock.Any(), snapConfig, volume.Config,
	).Return(snapshot, nil)
	mockStore.EXPECT().AddSnapshot(gomock.Any(), snapshot).Return(fmt.Errorf("store error"))

	o.storeClient = mockStore
	o.backends[volume.BackendUUID] = mockBackend
	o.volumes[snapConfig.VolumeName] = volume

	// Call method under test and make assertions.
	importedSnap, err := o.ImportSnapshot(ctx(), snapConfig)
	assert.Error(t, err)
	assert.Nil(t, importedSnap)
}

func TestImportSnapshot(t *testing.T) {
	o := getOrchestrator(t, false)

	// Initialize variables used in all subtests.
	backendUUID := "test-backend"
	volumeName := "pvc-e9748b6b-8240-4fd8-97bc-868bf064ecd4"
	volumeInternalName := "trident_pvc_e9748b6b_8240_4fd8_97bc_868bf064ecd4"
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Version:             "",
			Name:                volumeName,
			InternalName:        volumeInternalName,
			ImportOriginalName:  "import-" + volumeName,
			ImportBackendUUID:   "import-" + backendUUID,
			ImportNotManaged:    false,
			LUKSPassphraseNames: nil,
		},
		BackendUUID: backendUUID,
	}
	snapName := "snapshot-import"
	snapInternalName := "snap.2023-05-23_175116"
	snapConfig := &storage.SnapshotConfig{
		Version:            "1",
		Name:               snapName,
		VolumeName:         volumeName,
		InternalName:       snapInternalName,
		VolumeInternalName: volumeInternalName,
		ImportNotManaged:   false,
	}
	snapshot := &storage.Snapshot{
		Config:    snapConfig,
		Created:   "2023-05-15T17:04:09Z",
		SizeBytes: 1024,
	}

	// Initialize mocks.
	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockStore := mockpersistentstore.NewMockStoreClient(mockCtrl)

	// Set up common mock expectations between test cases.
	mockBackend.EXPECT().GetDriverName().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().Name().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()

	// Set up test case specific mock expectations and inject mocks into core.
	mockBackend.EXPECT().GetSnapshot(
		gomock.Any(), snapConfig, volume.Config,
	).Return(snapshot, nil)
	mockStore.EXPECT().AddSnapshot(gomock.Any(), snapshot).Return(nil)

	o.storeClient = mockStore
	o.backends[volume.BackendUUID] = mockBackend
	o.volumes[snapConfig.VolumeName] = volume

	// Call method under test and make assertions.
	importedSnap, err := o.ImportSnapshot(ctx(), snapConfig)
	assert.NoError(t, err)
	assert.NotNil(t, importedSnap)
	assert.EqualValues(t, snapshot.ConstructExternal(), importedSnap)
}

func TestImportSnapshot_VolumeNotManaged(t *testing.T) {
	o := getOrchestrator(t, false)

	// Initialize variables used in all subtests.
	backendUUID := "test-backend"
	volumeName := "pvc-e9748b6b-8240-4fd8-97bc-868bf064ecd4"
	volumeInternalName := "trident_pvc_e9748b6b_8240_4fd8_97bc_868bf064ecd4"
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Version:             "",
			Name:                volumeName,
			InternalName:        volumeInternalName,
			ImportOriginalName:  "import-" + volumeName,
			ImportBackendUUID:   "import-" + backendUUID,
			ImportNotManaged:    true,
			LUKSPassphraseNames: nil,
		},
		BackendUUID: backendUUID,
	}
	snapName := "snapshot-import"
	snapInternalName := "snap.2023-05-23_175116"
	snapConfig := &storage.SnapshotConfig{
		Version:            "1",
		Name:               snapName,
		VolumeName:         volumeName,
		InternalName:       snapInternalName,
		VolumeInternalName: volumeInternalName,
		ImportNotManaged:   true,
	}
	snapshot := &storage.Snapshot{
		Config:    snapConfig,
		Created:   "2023-05-15T17:04:09Z",
		SizeBytes: 1024,
	}

	// Initialize mocks.
	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockStore := mockpersistentstore.NewMockStoreClient(mockCtrl)

	// Set up common mock expectations between test cases.
	mockBackend.EXPECT().GetDriverName().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().Name().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()

	// Set up test case specific mock expectations and inject mocks into core.
	mockBackend.EXPECT().GetSnapshot(
		gomock.Any(), snapConfig, volume.Config,
	).Return(snapshot, nil)
	mockStore.EXPECT().AddSnapshot(gomock.Any(), snapshot).Return(nil)

	o.storeClient = mockStore
	o.backends[volume.BackendUUID] = mockBackend
	o.volumes[snapConfig.VolumeName] = volume

	// Call method under test and make assertions.
	importedSnap, err := o.ImportSnapshot(ctx(), snapConfig)
	assert.NoError(t, err)
	assert.NotNil(t, importedSnap)
	assert.EqualValues(t, snapshot.ConstructExternal(), importedSnap)
}

func TestDeleteSnapshotError(t *testing.T) {
	backendUUID := "abcd"
	volName := "vol"
	snapName := "snap"
	snapID := storage.MakeSnapshotID(volName, snapName)
	snapConfig := &storage.SnapshotConfig{Name: snapName, VolumeName: volName}

	publicTests := []struct {
		name     string
		volume   *storage.Volume
		snapshot *storage.Snapshot
	}{
		{
			name:     "SnapshotNotFound",
			volume:   &storage.Volume{Config: &storage.VolumeConfig{Name: volName}},
			snapshot: &storage.Snapshot{Config: &storage.SnapshotConfig{Name: snapName, VolumeName: volName}, State: storage.SnapshotStateCreating},
		},
		{
			name:     "VolumeNotFound",
			volume:   nil,
			snapshot: &storage.Snapshot{Config: &storage.SnapshotConfig{Name: snapName, VolumeName: volName}, State: storage.SnapshotStateCreating},
		},
		{
			name:     "NilVolumeFound",
			volume:   nil,
			snapshot: &storage.Snapshot{Config: &storage.SnapshotConfig{Name: snapName, VolumeName: volName}, State: storage.SnapshotStateMissingVolume},
		},
		{
			name:     "BackendNotFound",
			volume:   &storage.Volume{Config: &storage.VolumeConfig{Name: volName}, BackendUUID: backendUUID},
			snapshot: &storage.Snapshot{Config: &storage.SnapshotConfig{Name: snapName, VolumeName: volName}, State: storage.SnapshotStateCreating},
		},
		{
			name:     "NilBackendFound",
			volume:   &storage.Volume{Config: &storage.VolumeConfig{Name: volName}, BackendUUID: backendUUID},
			snapshot: &storage.Snapshot{Config: &storage.SnapshotConfig{Name: snapName, VolumeName: volName}, State: storage.SnapshotStateMissingBackend},
		},
		{
			name:     "AddVolumeTranxFail",
			volume:   &storage.Volume{Config: &storage.VolumeConfig{Name: volName}, BackendUUID: backendUUID, Orphaned: true},
			snapshot: &storage.Snapshot{Config: &storage.SnapshotConfig{Name: snapName, VolumeName: volName}, State: storage.SnapshotStateCreating},
		},
		{
			name:     "DeleteSnapshotFail",
			volume:   &storage.Volume{Config: &storage.VolumeConfig{Name: volName}, BackendUUID: backendUUID, Orphaned: true},
			snapshot: &storage.Snapshot{Config: &storage.SnapshotConfig{Name: snapName, VolumeName: volName}, State: storage.SnapshotStateCreating},
		},
	}

	for _, tt := range publicTests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
			mockBackend.EXPECT().Name().Return("backend").AnyTimes()
			mockBackend.EXPECT().GetDriverName().Return("driver").AnyTimes()
			mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
			if tt.name == "DeleteSnapshotFail" {
				mockBackend.EXPECT().DeleteSnapshot(coreCtx, gomock.Any(),
					gomock.Any()).Return(errors.New("delete snapshot failed"))
			} else {
				mockBackend.EXPECT().DeleteSnapshot(coreCtx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			}

			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			mockStoreClient.EXPECT().DeleteVolumeTransaction(coreCtx,
				gomock.Any()).Return(errors.New("failed to delete transaction")).AnyTimes()
			if tt.name == "NilVolumeFound" || tt.name == "NilBackendFound" {
				mockStoreClient.EXPECT().DeleteSnapshot(coreCtx, gomock.Any()).Return(errors.New("delete failed"))
			}
			if tt.name == "AddVolumeTranxFail" {
				mockStoreClient.EXPECT().GetVolumeTransaction(coreCtx, gomock.Any()).Return(nil,
					errors.New("failed to get transaction"))
			} else {
				mockStoreClient.EXPECT().GetVolumeTransaction(coreCtx, gomock.Any()).Return(nil, nil).AnyTimes()
				mockStoreClient.EXPECT().AddVolumeTransaction(coreCtx, gomock.Any()).Return(nil).AnyTimes()
			}

			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			if tt.name != "BackendNotFound" {
				o.backends[backendUUID] = mockBackend
			}
			if tt.name == "NilBackendFound" {
				o.backends[backendUUID] = nil
			}
			if tt.name != "SnapshotNotFound" {
				o.snapshots[snapID] = tt.snapshot
			}
			if tt.name != "VolumeNotFound" {
				o.volumes[volName] = tt.volume
			}

			err := o.DeleteSnapshot(ctx(), volName, snapName)
			assert.Error(t, err, "Unexpected error")
		})
	}

	privateTests := []struct {
		name     string
		volume   *storage.Volume
		snapshot *storage.Snapshot
	}{
		{
			name:     "VolumeNotFound2",
			volume:   nil,
			snapshot: nil,
		},
		{
			name:     "BackendNotFound2",
			volume:   &storage.Volume{Config: &storage.VolumeConfig{Name: volName}, BackendUUID: backendUUID},
			snapshot: nil,
		},
		{
			name:     "DeleteFromPersistentStoreFail",
			volume:   &storage.Volume{Config: &storage.VolumeConfig{Name: volName}, BackendUUID: backendUUID},
			snapshot: &storage.Snapshot{Config: &storage.SnapshotConfig{Name: snapName, VolumeName: volName}, State: storage.SnapshotStateCreating},
		},
		{
			name:     "EmptyVolumeSnapshots",
			volume:   &storage.Volume{Config: &storage.VolumeConfig{Name: volName}, BackendUUID: backendUUID, State: storage.VolumeStateDeleting},
			snapshot: &storage.Snapshot{Config: &storage.SnapshotConfig{Name: snapName, VolumeName: volName}, State: storage.SnapshotStateCreating},
		},
	}

	for _, tt := range privateTests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockBackend.EXPECT().DeleteSnapshot(coreCtx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			mockBackend.EXPECT().RemoveVolume(coreCtx, gomock.Any()).Return(nil).AnyTimes()

			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			mockStoreClient.EXPECT().DeleteVolume(coreCtx, gomock.Any()).Return(errors.New("delete failed")).AnyTimes()
			if tt.name == "DeleteFromPersistentStoreFail" {
				mockStoreClient.EXPECT().DeleteSnapshot(coreCtx, gomock.Any()).Return(errors.New("delete failed"))
			} else {
				mockStoreClient.EXPECT().DeleteSnapshot(coreCtx, gomock.Any()).Return(nil).AnyTimes()
			}

			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.snapshots[snapID] = tt.snapshot
			if tt.name != "BackendNotFound2" {
				o.backends[backendUUID] = mockBackend
			}
			if tt.name != "VolumeNotFound2" {
				o.volumes[volName] = tt.volume
			}

			err := o.deleteSnapshot(coreCtx, snapConfig)
			assert.Error(t, err, "Unexpected error")
		})
	}
}

func TestHandleFailedSnapshot(t *testing.T) {
	backendUUID := "abcd"
	snapName := "snap"
	volName := "vol"
	snapID := storage.MakeSnapshotID(volName, snapName)
	snapConfig := &storage.SnapshotConfig{Name: snapName, VolumeName: volName}
	volConfig := &storage.VolumeConfig{Name: volName}
	vt := &storage.VolumeTransaction{Config: volConfig, SnapshotConfig: snapConfig}

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockBackend2 := mockstorage.NewMockBackend(mockCtrl)
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient
	o.snapshots[snapID] = &storage.Snapshot{Config: snapConfig}
	o.backends["xyz"] = mockBackend2
	o.backends[backendUUID] = mockBackend
	o.volumes[volName] = &storage.Volume{Config: volConfig, BackendUUID: backendUUID}

	// storage.AddSnapshot switch case tests
	vt.Op = storage.AddSnapshot

	mockBackend.EXPECT().DeleteSnapshot(gomock.Any(), gomock.Any(),
		gomock.Any()).Return(errors.New("failed to delete snapshot"))
	mockBackend.EXPECT().Name().Return("abc")
	err := o.handleFailedTransaction(ctx(), vt)
	assert.Error(t, err, "Delete volume error")

	delete(o.snapshots, snapID)
	// As sequence of iteration in a map is not fixed, mockBackend2.State() may or may not get called
	mockBackend2.EXPECT().State().Return(storage.Unknown).AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online)
	mockBackend.EXPECT().Name().Return("abc")
	mockBackend.EXPECT().DeleteSnapshot(gomock.Any(), gomock.Any(),
		gomock.Any()).Return(errors.New("failed to delete snapshot"))
	err = o.handleFailedTransaction(ctx(), vt)
	assert.Error(t, err, "Delete snapshot error")

	// DeleteSnapshot returns UnSupported error
	mockBackend2.EXPECT().State().Return(storage.Unknown).AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online)
	mockBackend.EXPECT().DeleteSnapshot(gomock.Any(), gomock.Any(),
		gomock.Any()).Return(errors.UnsupportedError("failed to delete snapshot"))
	mockStoreClient.EXPECT().DeleteVolumeTransaction(gomock.Any(),
		gomock.Any()).Return(errors.New("failed to delete transaction"))
	err = o.handleFailedTransaction(ctx(), vt)
	assert.Error(t, err, "Delete snapshot error")

	// DeleteSnapshot returns NotFound error
	mockBackend2.EXPECT().State().Return(storage.Unknown).AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online)
	mockBackend.EXPECT().DeleteSnapshot(gomock.Any(), gomock.Any(),
		gomock.Any()).Return(errors.NotFoundError("failed to delete snapshot"))
	mockStoreClient.EXPECT().DeleteVolumeTransaction(gomock.Any(),
		gomock.Any()).Return(errors.New("failed to delete transaction"))
	err = o.handleFailedTransaction(ctx(), vt)
	assert.Error(t, err, "Delete snapshot error")

	delete(o.backends, "xyz")
	mockBackend.EXPECT().State().Return(storage.Online)
	mockBackend.EXPECT().DeleteSnapshot(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	mockStoreClient.EXPECT().DeleteVolumeTransaction(gomock.Any(),
		gomock.Any()).Return(errors.New("failed to delete transaction"))
	err = o.handleFailedTransaction(ctx(), vt)
	assert.Error(t, err, "Delete volume transaction error")

	// storage.DeleteSnapshot switch case tests
	vt.Op = storage.DeleteSnapshot

	o.snapshots[snapID] = &storage.Snapshot{Config: snapConfig}
	mockBackend.EXPECT().DeleteSnapshot(gomock.Any(), gomock.Any(),
		gomock.Any()).Return(errors.New("failed to delete snapshot"))
	mockBackend.EXPECT().Name().Return("abc")
	mockStoreClient.EXPECT().DeleteVolumeTransaction(gomock.Any(),
		gomock.Any()).Return(errors.New("failed to delete transaction"))
	err = o.handleFailedTransaction(ctx(), vt)
	assert.Error(t, err, "Delete volume transaction error")
}

func TestDeleteMountedSnapshot(t *testing.T) {
	volName := "vol"
	snapName := "snap"
	snapInternalName := "snap-internal"
	snapshot := &storage.Snapshot{
		Config: &storage.SnapshotConfig{
			Name:         snapName,
			InternalName: snapInternalName,
			VolumeName:   volName,
		},
	}
	snapID := storage.MakeSnapshotID(volName, snapName)
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:                        volName,
			ReadOnlyClone:               true,
			CloneSourceSnapshot:         snapName,
			CloneSourceSnapshotInternal: snapInternalName,
		},
	}

	o := getOrchestrator(t, false)
	o.volumes[volName] = volume
	o.snapshots[snapID] = snapshot

	err := o.DeleteSnapshot(ctx(), volName, snapName)
	assert.Error(t, err, "An error is expected")
	assert.Equal(t, err.Error(), "unable to delete snapshot snap as it is a source for read-only clone vol")
}

// TestDeleteSnapshot_SequentialCleanupPreservesGRPCStatus is the regression for
// sequential DeleteSnapshot txn cleanup rewriting a backend gRPC status with
// errors.New. When txn delete succeeds, Unavailable must survive so CSI can
// return a retryable code to external-snapshotter.
func TestDeleteSnapshot_SequentialCleanupPreservesGRPCStatus(t *testing.T) {
	backendUUID := "backend-uuid"
	volName := "vol"
	snapName := "snap"
	snapID := storage.MakeSnapshotID(volName, snapName)
	backendErr := status.Error(codes.Unavailable, "transient backend error locating snapshot")

	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
	mockBackend.EXPECT().Name().Return("backend").AnyTimes()
	mockBackend.EXPECT().GetDriverName().Return("driver").AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().DeleteSnapshot(gomock.Any(), gomock.Any(), gomock.Any()).Return(backendErr)

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	mockStoreClient.EXPECT().GetVolumeTransaction(gomock.Any(), gomock.Any()).Return(nil, nil)
	mockStoreClient.EXPECT().AddVolumeTransaction(gomock.Any(), gomock.Any()).Return(nil)
	// Successful txn cleanup is the path that used to wrap err with errors.New.
	mockStoreClient.EXPECT().DeleteVolumeTransaction(gomock.Any(), gomock.Any()).Return(nil)

	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient
	o.backends[backendUUID] = mockBackend
	o.volumes[volName] = &storage.Volume{
		Config:      &storage.VolumeConfig{Name: volName},
		BackendUUID: backendUUID,
	}
	o.snapshots[snapID] = &storage.Snapshot{
		Config: &storage.SnapshotConfig{Name: snapName, VolumeName: volName},
		State:  storage.SnapshotStateOnline,
	}

	err := o.DeleteSnapshot(ctx(), volName, snapName)
	require.Error(t, err)

	s, ok := status.FromError(err)
	require.True(t, ok, "sequential cleanup must preserve the backend gRPC status, got %v", err)
	assert.Equal(t, codes.Unavailable, s.Code())
	assert.Contains(t, s.Message(), "transient backend error locating snapshot")
}

func TestDeleteCloneSnapshots(t *testing.T) {
	backendUUID := "backend-uuid-1"
	snapName := "snap1"
	snapInternalName := "snap1-internal"
	cloneVolName := "cloneVol"
	cloneVolInternalName := "cloneVol-internal"

	newCloneVolume := func(splitOnClone string) *storage.Volume {
		return &storage.Volume{
			Config: &storage.VolumeConfig{
				Name:                        cloneVolName,
				InternalName:                cloneVolInternalName,
				CloneSourceVolume:           "parentVol",
				CloneSourceSnapshot:         snapName,
				CloneSourceSnapshotInternal: snapInternalName,
				SplitOnClone:                splitOnClone,
			},
			BackendUUID: backendUUID,
		}
	}

	setupMocks := func(t *testing.T) (*gomock.Controller, *mockstorage.MockBackend) {
		mockCtrl := gomock.NewController(t)
		mockBackend := mockstorage.NewMockBackend(mockCtrl)
		mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
		mockBackend.EXPECT().Name().Return("testBackend").AnyTimes()
		mockBackend.EXPECT().GetDriverName().Return("ontap-san").AnyTimes()
		mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
		return mockCtrl, mockBackend
	}

	t.Run("EmptyBackendUUID", func(t *testing.T) {
		o := getOrchestrator(t, false)
		o.deleteCloneSnapshots(ctx(), "", snapName, snapInternalName)
	})

	t.Run("EmptySnapshotName", func(t *testing.T) {
		o := getOrchestrator(t, false)
		o.deleteCloneSnapshots(ctx(), backendUUID, "", snapInternalName)
	})

	t.Run("EmptyInternalSnapName", func(t *testing.T) {
		o := getOrchestrator(t, false)
		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, "")
	})

	t.Run("BackendNotFound", func(t *testing.T) {
		o := getOrchestrator(t, false)
		o.volumes[cloneVolName] = newCloneVolume("true")

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})

	t.Run("NoCloneVolumes", func(t *testing.T) {
		mockCtrl, mockBackend := setupMocks(t)
		defer mockCtrl.Finish()

		o := getOrchestrator(t, false)
		o.backends[backendUUID] = mockBackend

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})

	t.Run("CleanupSucceeds", func(t *testing.T) {
		mockCtrl, mockBackend := setupMocks(t)
		defer mockCtrl.Finish()

		mockBackend.EXPECT().DeleteSnapshot(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)

		o := getOrchestrator(t, false)
		o.backends[backendUUID] = mockBackend
		o.volumes[cloneVolName] = newCloneVolume("true")

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})

	t.Run("CleanupFailsGracefully", func(t *testing.T) {
		mockCtrl, mockBackend := setupMocks(t)
		defer mockCtrl.Finish()

		mockBackend.EXPECT().DeleteSnapshot(gomock.Any(), gomock.Any(), gomock.Any()).Return(
			errors.New("snapshot busy")).Times(1)

		o := getOrchestrator(t, false)
		o.backends[backendUUID] = mockBackend
		o.volumes[cloneVolName] = newCloneVolume("true")

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})

	t.Run("CleanupNotFoundIgnored", func(t *testing.T) {
		mockCtrl, mockBackend := setupMocks(t)
		defer mockCtrl.Finish()

		mockBackend.EXPECT().DeleteSnapshot(gomock.Any(), gomock.Any(), gomock.Any()).Return(
			errors.NotFoundError("not found")).Times(1)

		o := getOrchestrator(t, false)
		o.backends[backendUUID] = mockBackend
		o.volumes[cloneVolName] = newCloneVolume("true")

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})

	t.Run("SplitOnCloneDoesNotAffectCleanup", func(t *testing.T) {
		mockCtrl, mockBackend := setupMocks(t)
		defer mockCtrl.Finish()

		mockBackend.EXPECT().DeleteSnapshot(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)

		o := getOrchestrator(t, false)
		o.backends[backendUUID] = mockBackend
		o.volumes[cloneVolName] = newCloneVolume("false")

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})

	t.Run("ReadOnlyCloneSkipped", func(t *testing.T) {
		mockCtrl, mockBackend := setupMocks(t)
		defer mockCtrl.Finish()

		roClone := &storage.Volume{
			Config: &storage.VolumeConfig{
				Name:                        "roClone",
				InternalName:                "roClone-internal",
				CloneSourceSnapshot:         snapName,
				CloneSourceSnapshotInternal: snapInternalName,
				ReadOnlyClone:               true,
			},
			BackendUUID: backendUUID,
		}

		o := getOrchestrator(t, false)
		o.backends[backendUUID] = mockBackend
		o.volumes["roClone"] = roClone

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})

	t.Run("MultipleCloneVolumes", func(t *testing.T) {
		mockCtrl, mockBackend := setupMocks(t)
		defer mockCtrl.Finish()

		cloneVol2 := &storage.Volume{
			Config: &storage.VolumeConfig{
				Name:                        "cloneVol2",
				InternalName:                "cloneVol2-internal",
				CloneSourceVolume:           "parentVol",
				CloneSourceSnapshot:         snapName,
				CloneSourceSnapshotInternal: snapInternalName,
			},
			BackendUUID: backendUUID,
		}

		mockBackend.EXPECT().DeleteSnapshot(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(2)

		o := getOrchestrator(t, false)
		o.backends[backendUUID] = mockBackend
		o.volumes[cloneVolName] = newCloneVolume("true")
		o.volumes["cloneVol2"] = cloneVol2

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})

	t.Run("CloneWithDifferentSnapshotIgnored", func(t *testing.T) {
		mockCtrl, mockBackend := setupMocks(t)
		defer mockCtrl.Finish()

		unrelatedClone := &storage.Volume{
			Config: &storage.VolumeConfig{
				Name:                        "unrelatedClone",
				InternalName:                "unrelatedClone-internal",
				CloneSourceSnapshot:         "other-snap",
				CloneSourceSnapshotInternal: "other-snap-internal",
			},
			BackendUUID: backendUUID,
		}

		o := getOrchestrator(t, false)
		o.backends[backendUUID] = mockBackend
		o.volumes["unrelatedClone"] = unrelatedClone

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})

	t.Run("NoCleanupWhenSnapshotImportedSameName", func(t *testing.T) {
		mockCtrl, mockBackend := setupMocks(t)
		defer mockCtrl.Finish()

		// Clone's snapshot is already tracked by Trident with the same internal name;
		// cleanup should be skipped.
		cloneSnapID := storage.MakeSnapshotID(cloneVolName, snapName)

		o := getOrchestrator(t, false)
		o.backends[backendUUID] = mockBackend
		o.volumes[cloneVolName] = newCloneVolume("true")
		o.snapshots[cloneSnapID] = &storage.Snapshot{
			Config: &storage.SnapshotConfig{
				Name:               snapName,
				InternalName:       snapInternalName,
				VolumeName:         cloneVolName,
				VolumeInternalName: cloneVolInternalName,
			},
		}

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})

	t.Run("NoCleanupWhenSnapshotImportedDifferentName", func(t *testing.T) {
		mockCtrl, mockBackend := setupMocks(t)
		defer mockCtrl.Finish()

		// Imported via VolumeSnapshotContent with a different external name but the
		// same internal name. The snapshot index lookup uses internal name, so this
		// should still be detected and skipped.
		importedSnapName := "imported-snap-content"
		importedSnapID := storage.MakeSnapshotID(cloneVolName, importedSnapName)

		o := getOrchestrator(t, false)
		o.backends[backendUUID] = mockBackend
		o.volumes[cloneVolName] = newCloneVolume("true")
		o.snapshots[importedSnapID] = &storage.Snapshot{
			Config: &storage.SnapshotConfig{
				Name:               importedSnapName,
				InternalName:       snapInternalName,
				VolumeName:         cloneVolName,
				VolumeInternalName: cloneVolInternalName,
			},
		}

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})

	t.Run("CleanupWhenCloneSourceSnapshotInternalEmpty", func(t *testing.T) {
		mockCtrl, mockBackend := setupMocks(t)
		defer mockCtrl.Finish()

		// Older clone volume with no CloneSourceSnapshotInternal set;
		// matches by external CloneSourceSnapshot name.
		legacyClone := &storage.Volume{
			Config: &storage.VolumeConfig{
				Name:                        "legacyClone",
				InternalName:                "legacyClone-internal",
				CloneSourceVolume:           "parentVol",
				CloneSourceSnapshot:         snapName,
				CloneSourceSnapshotInternal: "",
			},
			BackendUUID: backendUUID,
		}

		mockBackend.EXPECT().DeleteSnapshot(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)

		o := getOrchestrator(t, false)
		o.backends[backendUUID] = mockBackend
		o.volumes["legacyClone"] = legacyClone

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})

	t.Run("NoCleanupWhenLegacyCloneHasTrackedSnapshot", func(t *testing.T) {
		mockCtrl, mockBackend := setupMocks(t)
		defer mockCtrl.Finish()

		// Legacy clone with empty CloneSourceSnapshotInternal, but Trident already
		// tracks an imported snapshot on the clone with the source's internal name.
		legacyClone := &storage.Volume{
			Config: &storage.VolumeConfig{
				Name:                        "legacyClone",
				InternalName:                "legacyClone-internal",
				CloneSourceVolume:           "parentVol",
				CloneSourceSnapshot:         snapName,
				CloneSourceSnapshotInternal: "",
			},
			BackendUUID: backendUUID,
		}
		importedSnapID := storage.MakeSnapshotID("legacyClone", "imported-snap")

		o := getOrchestrator(t, false)
		o.backends[backendUUID] = mockBackend
		o.volumes["legacyClone"] = legacyClone
		o.snapshots[importedSnapID] = &storage.Snapshot{
			Config: &storage.SnapshotConfig{
				Name:               "imported-snap",
				InternalName:       snapInternalName,
				VolumeName:         "legacyClone",
				VolumeInternalName: "legacyClone-internal",
			},
		}

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})

	t.Run("CloneMatchesByInternalNameOnly", func(t *testing.T) {
		mockCtrl, mockBackend := setupMocks(t)
		defer mockCtrl.Finish()

		// Clone whose external CloneSourceSnapshot differs but internal name matches.
		internalMatchClone := &storage.Volume{
			Config: &storage.VolumeConfig{
				Name:                        "internalMatchClone",
				InternalName:                "internalMatchClone-internal",
				CloneSourceVolume:           "parentVol",
				CloneSourceSnapshot:         "different-external-name",
				CloneSourceSnapshotInternal: snapInternalName,
			},
			BackendUUID: backendUUID,
		}

		mockBackend.EXPECT().DeleteSnapshot(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)

		o := getOrchestrator(t, false)
		o.backends[backendUUID] = mockBackend
		o.volumes["internalMatchClone"] = internalMatchClone

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})

	t.Run("SnapshotIndexUsesInternalName", func(t *testing.T) {
		mockCtrl, mockBackend := setupMocks(t)
		defer mockCtrl.Finish()

		// An imported snapshot on the clone with a different external name but
		// the same internal name. The snapshot index key is
		// "cloneVol/snap1-internal", so this clone should be skipped.
		importedID := storage.MakeSnapshotID(cloneVolName, "vsc-content-12345")

		o := getOrchestrator(t, false)
		o.backends[backendUUID] = mockBackend
		o.volumes[cloneVolName] = newCloneVolume("true")
		o.snapshots[importedID] = &storage.Snapshot{
			Config: &storage.SnapshotConfig{
				Name:               "vsc-content-12345",
				InternalName:       snapInternalName,
				VolumeName:         cloneVolName,
				VolumeInternalName: cloneVolInternalName,
			},
		}

		o.deleteCloneSnapshots(ctx(), backendUUID, snapName, snapInternalName)
	})
}

func TestListLogWorkflows(t *testing.T) {
	o := getOrchestrator(t, false)

	flows, err := o.ListLoggingWorkflows(ctx())
	expected := []string{
		"backend=create,delete,get,list,update", "controller_server=get_capabilities,publish,unpublish",
		"core=bootstrap,init,node_reconcile,version", "cr=reconcile", "crd_controller=create", "grpc=trace",
		"k8s_client=trace_api,trace_factory", "node=create,delete,get,get_capabilities,get_info,get_response,list,update",
		"node_server=publish,stage,unpublish,unstage", "object_store=create,delete,get,list", "plugin=activate,create,deactivate,get,list",
		"snapshot=clone_from,create,delete,get,list,update", "storage_class=create,delete,get,list,update",
		"storage_client=create", "trident_rest=logger",
		"volume=clone,create,delete,get,get_capabilities,get_path,get_stats,import,list,mount,resize,unmount,update,upgrade",
	}
	assert.Equal(t, expected, flows)
	assert.NoError(t, err)
}

func TestListLogLayers(t *testing.T) {
	o := getOrchestrator(t, false)

	layers, err := o.ListLogLayers(ctx())
	expected := []string{
		"all", "autogrow", "azure-netapp-files", "core", "cosi_frontend", "crd_frontend", "csi_frontend", "docker_frontend",
		"fake", "ontap-nas", "ontap-nas-economy", "ontap-nas-flexgroup", "ontap-san", "ontap-san-economy",
		"persistent_store", "rest_frontend", "solidfire-san",
	}
	assert.Equal(t, expected, layers)
	assert.NoError(t, err)
}

func TestSetGetLogLevel(t *testing.T) {
	o := getOrchestrator(t, false)

	level, _ := o.GetLogLevel(ctx())
	defer func(level string) { _ = o.SetLogLevel(ctx(), level) }(level)

	err := o.SetLogLevel(ctx(), "trace")
	assert.NoError(t, err)

	level, err = o.GetLogLevel(ctx())
	assert.Equal(t, "trace", level)
	assert.NoError(t, err)

	err = o.SetLogLevel(ctx(), "foo")
	assert.Error(t, err)
}

func TestSetGetLogWorkflows(t *testing.T) {
	o := getOrchestrator(t, false)

	flows, err := o.GetSelectedLoggingWorkflows(ctx())
	assert.Equal(t, "", flows)
	assert.NoError(t, err)

	err = o.SetLoggingWorkflows(ctx(), "core=init:trident_rest=logger")
	assert.NoError(t, err)

	flows, err = o.GetSelectedLoggingWorkflows(ctx())
	assert.Equal(t, "core=init:trident_rest=logger", flows)
	assert.NoError(t, err)

	err = o.SetLoggingWorkflows(ctx(), "foo=bar")
	assert.Error(t, err)
}

func TestSetGetLogLayers(t *testing.T) {
	o := getOrchestrator(t, false)

	layers, err := o.GetSelectedLogLayers(ctx())
	assert.Equal(t, "", layers)
	assert.NoError(t, err)

	err = o.SetLogLayers(ctx(), "core,csi_frontend")
	assert.NoError(t, err)

	layers, err = o.GetSelectedLogLayers(ctx())
	assert.Equal(t, "core,csi_frontend", layers)
	assert.NoError(t, err)

	err = o.SetLogLayers(ctx(), "foo")
	assert.Error(t, err)
}

func TestUpdateBackendByBackendUUID(t *testing.T) {
	bName := "fake-backend"
	bConfig := map[string]interface{}{
		"version":           1,
		"storageDriverName": "fake",
		"backendName":       bName,
		"protocol":          config.File,
		"autoExportPolicy":  true,
	}

	tests := []struct {
		name             string
		bootstrapErr     error
		backendName      string
		newBackendConfig map[string]interface{}
		contextValue     string
		callingConfigRef string
		mocks            func(mockStoreClient *mockpersistentstore.MockStoreClient)
		wantErr          assert.ErrorAssertionFunc
	}{
		{
			name:             "BootstrapError",
			bootstrapErr:     errors.New("bootstrap error"),
			backendName:      bName,
			newBackendConfig: bConfig,
			mocks:            func(mockStoreClient *mockpersistentstore.MockStoreClient) {},
			wantErr:          assert.Error,
		},
		{
			name:             "BackendNotFound",
			backendName:      bName,
			newBackendConfig: bConfig,
			mocks:            func(mockStoreClient *mockpersistentstore.MockStoreClient) {},
			wantErr:          assert.Error,
		},
		{
			name:             "BackendCRError",
			backendName:      bName,
			newBackendConfig: bConfig,
			mocks:            func(mockStoreClient *mockpersistentstore.MockStoreClient) {},
			wantErr:          assert.Error,
		},
		{
			name:             "InvalidCallingConfig",
			backendName:      bName,
			newBackendConfig: bConfig,
			callingConfigRef: "test",
			mocks:            func(mockStoreClient *mockpersistentstore.MockStoreClient) {},
			wantErr:          assert.Error,
		},
		{
			name:        "BadCredentials",
			backendName: bName,
			newBackendConfig: map[string]interface{}{
				"version": 1, "storageDriverName": "fake", "backendName": bName,
				"username": "", "protocol": config.File,
			},
			contextValue:     logging.ContextSourceCRD,
			callingConfigRef: "test",
			mocks:            func(mockStoreClient *mockpersistentstore.MockStoreClient) {},
			wantErr:          assert.Error,
		},
		{
			name:        "UpdateStoragePrefixError",
			backendName: bName,
			newBackendConfig: map[string]interface{}{
				"version": 1, "storageDriverName": "fake", "backendName": bName,
				"storagePrefix": "new", "protocol": config.File,
			},
			mocks:   func(mockStoreClient *mockpersistentstore.MockStoreClient) {},
			wantErr: assert.Error,
		},
		{
			name:        "BackendRenameWithExistingNameError",
			backendName: bName,
			newBackendConfig: map[string]interface{}{
				"version": 1, "storageDriverName": "fake",
				"backendName": "new", "protocol": config.File,
			},
			mocks:   func(mockStoreClient *mockpersistentstore.MockStoreClient) {},
			wantErr: assert.Error,
		},
		{
			name:        "BackendRenameError",
			backendName: bName,
			newBackendConfig: map[string]interface{}{
				"version": 1, "storageDriverName": "fake",
				"backendName": "new", "protocol": config.File,
			},
			mocks: func(mockStoreClient *mockpersistentstore.MockStoreClient) {
				mockStoreClient.EXPECT().ReplaceBackendAndUpdateVolumes(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(errors.New("rename error"))
			},
			wantErr: assert.Error,
		},
		{
			name:        "InvalidUpdateError",
			backendName: bName,
			newBackendConfig: map[string]interface{}{
				"version": 1, "storageDriverName": "fake",
				"backendName": bName, "protocol": config.Block,
			},
			mocks:   func(mockStoreClient *mockpersistentstore.MockStoreClient) {},
			wantErr: assert.Error,
		},
		{
			name:             "DefaultUpdateError",
			backendName:      bName,
			newBackendConfig: bConfig,
			mocks: func(mockStoreClient *mockpersistentstore.MockStoreClient) {
				mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), gomock.Any()).
					Return(errors.New("error updating backend"))
			},
			wantErr: assert.Error,
		},
		{
			name:        "UpdateVolumeAccessError",
			backendName: bName,
			newBackendConfig: map[string]interface{}{
				"version": 1, "storageDriverName": "fake",
				"backendName": bName, "volumeAccess": "1.1.1.1", "protocol": config.File,
			},
			mocks:   func(mockStoreClient *mockpersistentstore.MockStoreClient) {},
			wantErr: assert.Error,
		},
		{
			name:             "NonMaterialUpdateSkipsOrphanScan",
			backendName:      bName,
			newBackendConfig: bConfig,
			mocks: func(mockStoreClient *mockpersistentstore.MockStoreClient) {
				mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), gomock.Any()).Return(nil)
			},
			wantErr: assert.NoError,
		},
		{
			name:        "SVMChangeTriggersOrphanScan",
			backendName: bName,
			newBackendConfig: map[string]interface{}{
				"version":           1,
				"storageDriverName": "fake",
				"backendName":       bName,
				"protocol":          config.File,
				"autoExportPolicy":  true,
				"svm":               "updated-svm",
			},
			mocks: func(mockStoreClient *mockpersistentstore.MockStoreClient) {
				mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), gomock.Any()).Return(nil).Times(1)
				mockStoreClient.EXPECT().UpdateVolume(gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, vol *storage.Volume) error {
						assert.True(t, vol.Orphaned)
						return nil
					}).Times(1)
			},
			wantErr: assert.NoError,
		},
		{
			name:             "BackendUpdateSuccess",
			backendName:      bName,
			newBackendConfig: bConfig,
			mocks: func(mockStoreClient *mockpersistentstore.MockStoreClient) {
				mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), gomock.Any()).Return(nil)
			},
			wantErr: assert.NoError,
		},
		{
			name:        "UpdateAutoExportPolicyToFalse",
			backendName: bName,
			newBackendConfig: map[string]interface{}{
				"version":           1,
				"storageDriverName": "fake",
				"backendName":       bName,
				"protocol":          config.File,
				"autoExportPolicy":  false,
			},
			mocks: func(mockStoreClient *mockpersistentstore.MockStoreClient) {
				mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), gomock.Any()).Return(nil)
			},
			wantErr: assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var oldBackend storage.Backend
			var oldBackendExt *storage.BackendExternal
			var configJSON []byte
			var backendUUID string
			var err error

			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			mockStoreClient.EXPECT().AddBackend(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

			configJSON, err = json.Marshal(bConfig)
			if err != nil {
				t.Fatal("failed to unmarshal", err)
			}

			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			if tt.name != "BackendNotFound" {
				if oldBackendExt, err = o.AddBackend(ctx(), string(configJSON), ""); err != nil {
					t.Fatal("unable to create mock backend: ", err)
				}
				backendUUID = oldBackendExt.BackendUUID
				if tt.name == "NonMaterialUpdateSkipsOrphanScan" || tt.name == "SVMChangeTriggersOrphanScan" {
					o.volumes["vol1"] = &storage.Volume{
						Config:      &storage.VolumeConfig{InternalName: "vol1"},
						BackendUUID: backendUUID, Orphaned: false,
					}
				}
			}

			o.bootstrapError = tt.bootstrapErr
			if tt.name == "BackendCRError" {
				// Use case where Backend ConfigRef is non-empty
				oldBackend, _ = o.getBackendByBackendUUID(backendUUID)
				oldBackend.SetConfigRef("test")
			}

			configJSON, err = json.Marshal(tt.newBackendConfig)
			if err != nil {
				t.Fatal("failed to unmarshal newBackendConfig", err)
			}

			if tt.name == "BackendRenameWithExistingNameError" || tt.name == "UpdateVolumeAccessWithExistingNameError" {
				// Adding backend with the same name as newBackendConfig to get this error
				if _, err = o.AddBackend(ctx(), string(configJSON), ""); err != nil {
					t.Fatal("unable to create mock backend: ", err)
				}
			}

			tt.mocks(mockStoreClient)
			c := context.WithValue(ctx(), logging.ContextKeyRequestSource, tt.contextValue)

			_, err = o.UpdateBackendByBackendUUID(c, bName, string(configJSON), backendUUID, tt.callingConfigRef)
			tt.wantErr(t, err, "Unexpected result")
		})
	}
}

func TestUpdateBackendByBackendUUID_UnnamedConfig(t *testing.T) {
	bName := "fake-backend"
	namedConfig := map[string]interface{}{
		"version": 1, "storageDriverName": "fake", "backendName": bName, "protocol": config.File,
	}
	unnamedConfig := map[string]interface{}{
		"version": 1, "storageDriverName": "fake", "protocol": config.File,
	}

	tests := []struct {
		name                   string
		enableDataLIFRefresh   bool
		mocks                  func(mockStoreClient *mockpersistentstore.MockStoreClient)
		expectOriginalNameKept bool
	}{
		{
			name:                 "DataLIFRefreshEnabledDriverCannotRefreshRenames",
			enableDataLIFRefresh: true,
			mocks: func(mockStoreClient *mockpersistentstore.MockStoreClient) {
				mockStoreClient.EXPECT().ReplaceBackendAndUpdateVolumes(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(nil).Times(1)
			},
			expectOriginalNameKept: false,
		},
		{
			name:                 "DataLIFRefreshDisabledRenames",
			enableDataLIFRefresh: false,
			mocks: func(mockStoreClient *mockpersistentstore.MockStoreClient) {
				mockStoreClient.EXPECT().ReplaceBackendAndUpdateVolumes(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(nil).Times(1)
			},
			expectOriginalNameKept: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := config.EnableDataLIFRefresh
			config.EnableDataLIFRefresh = tt.enableDataLIFRefresh
			defer func() { config.EnableDataLIFRefresh = original }()

			mockCtrl := gomock.NewController(t)
			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			mockStoreClient.EXPECT().AddBackend(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient

			configJSON, err := json.Marshal(namedConfig)
			require.NoError(t, err)
			oldBackendExt, err := o.AddBackend(ctx(), string(configJSON), "")
			require.NoError(t, err)

			tt.mocks(mockStoreClient)

			configJSON, err = json.Marshal(unnamedConfig)
			require.NoError(t, err)
			result, err := o.UpdateBackendByBackendUUID(ctx(), bName, string(configJSON), oldBackendExt.BackendUUID, "")
			require.NoError(t, err)

			if tt.expectOriginalNameKept {
				assert.Equal(t, bName, result.Name)
			} else {
				assert.NotEqual(t, bName, result.Name)
			}
		})
	}
}

// TestUpdateBackendByBackendUUID_SnapshotDeleteState pins that a backend update hands the original driver's
// snapshot delete state to the replacement driver, and does not when the update moves the backend to another SVM.
func TestUpdateBackendByBackendUUID_SnapshotDeleteState(t *testing.T) {
	const bName = "fake-backend"
	origConfig := map[string]interface{}{
		"version": 1, "storageDriverName": "fake", "backendName": bName, "protocol": config.File,
	}

	tests := []struct {
		name      string
		newConfig map[string]interface{}
		carried   bool
	}{
		{
			name:      "UnchangedConfigCarriesState",
			newConfig: origConfig,
			carried:   true,
		},
		{
			name: "SVMChangeDoesNotCarryState",
			newConfig: map[string]interface{}{
				"version": 1, "storageDriverName": "fake", "backendName": bName, "protocol": config.File,
				"svm": "updated-svm",
			},
			carried: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			mockStoreClient.EXPECT().AddBackend(gomock.Any(), gomock.Any()).Return(nil).Times(1)
			mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), gomock.Any()).Return(nil).Times(1)

			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient

			configJSON, err := json.Marshal(origConfig)
			require.NoError(t, err, "the original backend config must marshal")
			origBackendExt, err := o.AddBackend(ctx(), string(configJSON), "")
			require.NoError(t, err, "adding the original backend must succeed")

			origBackend, err := o.getBackendByBackendUUID(origBackendExt.BackendUUID)
			require.NoError(t, err, "the original backend must be registered")
			origDriver, ok := origBackend.Driver().(*fakedriver.StorageDriver)
			require.True(t, ok, "the original backend must use the fake driver")
			state := &sync.Map{}
			origDriver.SetSnapshotDeleteState(state)

			configJSON, err = json.Marshal(tt.newConfig)
			require.NoError(t, err, "the updated backend config must marshal")
			_, err = o.UpdateBackendByBackendUUID(ctx(), bName, string(configJSON), origBackendExt.BackendUUID, "")
			require.NoError(t, err, "the backend update must succeed")

			newBackend, err := o.getBackendByBackendUUID(origBackendExt.BackendUUID)
			require.NoError(t, err, "the updated backend must keep its UUID")
			newDriver, ok := newBackend.Driver().(*fakedriver.StorageDriver)
			require.True(t, ok, "the updated backend must use the fake driver")
			require.NotSame(t, origDriver, newDriver, "the update must replace the driver")

			if tt.carried {
				assert.Same(t, state, newDriver.SnapshotDeleteState(),
					"the replacement driver must share the original driver's snapshot delete state")
			} else {
				assert.Nil(t, newDriver.SnapshotDeleteState(),
					"an SVM change must not hand the original snapshot delete state to the replacement driver")
			}
		})
	}
}

func TestReconcileVolumePublications_AddsPublicationForLegacyVolume(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	// Set up fake values for testing against.
	ctx := context.TODO()
	legacyVolumeName := "foo"
	standardVolumeName := "bar"
	nodeName := "baz"
	attachedLegacyVolumes := []*models.VolumePublicationExternal{
		{
			Name:       models.GenerateVolumePublishName(legacyVolumeName, nodeName),
			NodeName:   nodeName,
			VolumeName: legacyVolumeName,
			ReadOnly:   true,
			AccessMode: 2,
		},
		{
			Name:       models.GenerateVolumePublishName(standardVolumeName, nodeName),
			NodeName:   nodeName,
			VolumeName: standardVolumeName,
		},
	}
	legacyVolume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name: legacyVolumeName,
			AccessInfo: models.VolumeAccessInfo{
				ReadOnly:   true,
				AccessMode: 2,
			},
			SubordinateVolumes: nil,
		},
	}
	standardVolume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name: standardVolumeName,
			AccessInfo: models.VolumeAccessInfo{
				ReadOnly:   false,
				AccessMode: 6,
			},
			SubordinateVolumes: nil,
		},
	}
	standardPublication := &models.VolumePublication{
		Name:       models.GenerateVolumePublishName(standardVolumeName, nodeName),
		NodeName:   nodeName,
		VolumeName: standardVolumeName,
		ReadOnly:   false,
		AccessMode: 6,
	}
	storeVersion := &config.PersistentStateVersion{
		PersistentStoreVersion: string(persistentstore.CRDV1Store),
		OrchestratorAPIVersion: config.OrchestratorAPIVersion,
		PublicationsSynced:     false,
	}

	// Set up caches and inject mocks to test if a publication is created or the legacy volume.
	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient
	o.volumes[legacyVolumeName] = legacyVolume
	o.volumes[standardVolumeName] = standardVolume
	err := o.volumePublications.Set(standardVolumeName, nodeName, standardPublication)
	assert.NoError(t, err)

	// Set up expected mock calls.
	// Only 1 legacy volume should exist.
	mockStoreClient.EXPECT().AddVolumePublication(ctx, gomock.Any()).Return(nil).Times(1)
	mockStoreClient.EXPECT().GetVersion(ctx).Return(storeVersion, nil).Times(1)
	storeVersion.PublicationsSynced = true
	mockStoreClient.EXPECT().SetVersion(ctx, storeVersion).Return(nil).Times(1)
	err = o.ReconcileVolumePublications(ctx, attachedLegacyVolumes)
	assert.NoError(t, err)

	// Get the publications from the cache.
	cachedPublications := o.volumePublications.Map()
	assert.NotEmpty(t, cachedPublications)

	// Get the legacy volumes publication and ensure it contains the expected values.
	existingStandardPublication, ok := cachedPublications[standardVolumeName][nodeName]
	assert.True(t, ok)
	assert.Equal(t, standardPublication.AccessMode, existingStandardPublication.AccessMode)
	assert.Equal(t, standardPublication.ReadOnly, existingStandardPublication.ReadOnly)

	freshPublication, ok := cachedPublications[legacyVolumeName][nodeName]
	assert.True(t, ok)
	assert.Equal(t, legacyVolume.Config.AccessInfo.AccessMode, freshPublication.AccessMode)
	assert.Equal(t, legacyVolume.Config.AccessInfo.ReadOnly, freshPublication.ReadOnly)

	// Expect this to be true.
	assert.True(t, o.volumePublicationsSynced)
}

// TestReconcileVolumePublications_VerifyNewFields tests that ReconcileVolumePublications
// correctly sets StorageClass, BackendUUID, and Pool fields from attachedLegacyVolume
func TestReconcileVolumePublications_VerifyNewFields(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	ctx := context.TODO()
	volumeName := "legacy-volume"
	nodeName := "test-node"
	storageClassName := "premium-storage"
	backendUUID := "backend-uuid-789"
	poolName := "pool-abc"

	// Create attached legacy volume with all new fields populated
	attachedLegacyVolumes := []*models.VolumePublicationExternal{
		{
			Name:         models.GenerateVolumePublishName(volumeName, nodeName),
			NodeName:     nodeName,
			VolumeName:   volumeName,
			ReadOnly:     true,
			AccessMode:   2,
			StorageClass: storageClassName,
			BackendUUID:  backendUUID,
			Pool:         poolName,
		},
	}

	// Create volume
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         volumeName,
			StorageClass: storageClassName,
			AccessInfo: models.VolumeAccessInfo{
				ReadOnly:   true,
				AccessMode: 2,
			},
		},
		BackendUUID: backendUUID,
		Pool:        poolName,
	}

	storeVersion := &config.PersistentStateVersion{
		PersistentStoreVersion: string(persistentstore.CRDV1Store),
		OrchestratorAPIVersion: config.OrchestratorAPIVersion,
		PublicationsSynced:     false,
	}

	// Setup orchestrator
	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient
	o.volumes[volumeName] = volume

	// Expect AddVolumePublication to be called
	var capturedPublication *models.VolumePublication
	mockStoreClient.EXPECT().AddVolumePublication(ctx, gomock.Any()).
		DoAndReturn(func(_ context.Context, pub *models.VolumePublication) error {
			capturedPublication = pub
			return nil
		}).Times(1)
	mockStoreClient.EXPECT().GetVersion(ctx).Return(storeVersion, nil).Times(1)
	storeVersion.PublicationsSynced = true
	mockStoreClient.EXPECT().SetVersion(ctx, storeVersion).Return(nil).Times(1)

	// Execute ReconcileVolumePublications
	err := o.ReconcileVolumePublications(ctx, attachedLegacyVolumes)
	assert.NoError(t, err)

	// Verify the captured publication has all the new fields set correctly
	assert.NotNil(t, capturedPublication, "VolumePublication should have been created")
	assert.Equal(t, storageClassName, capturedPublication.StorageClass, "StorageClass should match attachedLegacyVolume")
	assert.Equal(t, backendUUID, capturedPublication.BackendUUID, "BackendUUID should match attachedLegacyVolume")
	assert.Equal(t, poolName, capturedPublication.Pool, "Pool should match attachedLegacyVolume")

	// Verify existing fields are also correct
	assert.Equal(t, volumeName, capturedPublication.VolumeName)
	assert.Equal(t, nodeName, capturedPublication.NodeName)
	assert.Equal(t, true, capturedPublication.ReadOnly)
	assert.Equal(t, int32(2), capturedPublication.AccessMode)
}

// TestReconcileVolumePublications_VerifyNewFields_EmptyValues tests with empty new fields
func TestReconcileVolumePublications_VerifyNewFields_EmptyValues(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	ctx := context.TODO()
	volumeName := "legacy-volume-2"
	nodeName := "test-node-2"

	// Create attached legacy volume with empty new fields
	attachedLegacyVolumes := []*models.VolumePublicationExternal{
		{
			Name:         models.GenerateVolumePublishName(volumeName, nodeName),
			NodeName:     nodeName,
			VolumeName:   volumeName,
			ReadOnly:     false,
			AccessMode:   1,
			StorageClass: "", // Empty
			BackendUUID:  "", // Empty
			Pool:         "", // Empty
		},
	}

	// Create volume
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         volumeName,
			StorageClass: "",
			AccessInfo: models.VolumeAccessInfo{
				ReadOnly:   false,
				AccessMode: 1,
			},
		},
		BackendUUID: "",
		Pool:        "",
	}

	storeVersion := &config.PersistentStateVersion{
		PersistentStoreVersion: string(persistentstore.CRDV1Store),
		OrchestratorAPIVersion: config.OrchestratorAPIVersion,
		PublicationsSynced:     false,
	}

	// Setup orchestrator
	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient
	o.volumes[volumeName] = volume

	// Expect AddVolumePublication to be called
	var capturedPublication *models.VolumePublication
	mockStoreClient.EXPECT().AddVolumePublication(ctx, gomock.Any()).
		DoAndReturn(func(_ context.Context, pub *models.VolumePublication) error {
			capturedPublication = pub
			return nil
		}).Times(1)
	mockStoreClient.EXPECT().GetVersion(ctx).Return(storeVersion, nil).Times(1)
	storeVersion.PublicationsSynced = true
	mockStoreClient.EXPECT().SetVersion(ctx, storeVersion).Return(nil).Times(1)

	// Execute ReconcileVolumePublications
	err := o.ReconcileVolumePublications(ctx, attachedLegacyVolumes)
	assert.NoError(t, err)

	// Verify the captured publication has empty values for new fields
	assert.NotNil(t, capturedPublication, "VolumePublication should have been created")
	assert.Equal(t, "", capturedPublication.StorageClass, "StorageClass should be empty")
	assert.Equal(t, "", capturedPublication.BackendUUID, "BackendUUID should be empty")
	assert.Equal(t, "", capturedPublication.Pool, "Pool should be empty")
}

func TestReconcileVolumePublications_SupportsMultiAttachedLegacyVolumes(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	// Set up fake values for testing against.
	ctx := context.TODO()
	volumeName := "foo"
	nodeNameOne := "bar"
	nodeNameTwo := "baz"
	attachedLegacyVolumeOne := &models.VolumePublicationExternal{
		Name:       models.GenerateVolumePublishName(volumeName, nodeNameOne),
		NodeName:   nodeNameOne,
		VolumeName: volumeName,
		ReadOnly:   false,
		AccessMode: 5,
	}
	attachedLegacyVolumeTwo := &models.VolumePublicationExternal{
		Name:       models.GenerateVolumePublishName(volumeName, nodeNameTwo),
		NodeName:   nodeNameTwo,
		VolumeName: volumeName,
		ReadOnly:   false,
		AccessMode: 5,
	}
	attachedLegacyVolumeThree := &models.VolumePublicationExternal{
		Name:       models.GenerateVolumePublishName(volumeName, nodeNameTwo),
		NodeName:   "buz",
		VolumeName: volumeName,
		ReadOnly:   false,
		AccessMode: 5,
	}

	// Simulate multi-attached volumes. 1 of these has a publication, 2 lack one.
	attachedLegacyVolumes := []*models.VolumePublicationExternal{
		attachedLegacyVolumeOne,
		attachedLegacyVolumeTwo,
		attachedLegacyVolumeThree,
	}
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name: volumeName,
			AccessInfo: models.VolumeAccessInfo{
				ReadOnly:   false,
				AccessMode: 5,
			},
		},
	}

	// Suppose the volume supports RWX, but Trident lacks a publication record for the publication on node two.
	// AccessMode - https://github.com/container-storage-interface/spec/blob/release-1.5/lib/go/csi/csi.pb.go#L152
	publication := &models.VolumePublication{
		Name:       models.GenerateVolumePublishName(volumeName, nodeNameTwo),
		NodeName:   nodeNameTwo,
		VolumeName: volumeName,
		ReadOnly:   false,
		AccessMode: 5,
	}
	storeVersion := &config.PersistentStateVersion{
		PersistentStoreVersion: string(persistentstore.CRDV1Store),
		OrchestratorAPIVersion: config.OrchestratorAPIVersion,
		PublicationsSynced:     false,
	}

	// Set up caches and inject mocks to test if a publication is created or the legacy volume.
	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient
	o.volumes[volumeName] = volume
	err := o.volumePublications.Set(publication.VolumeName, publication.NodeName, publication)
	assert.NoError(t, err)

	// Set up expected mock calls.
	mockStoreClient.EXPECT().AddVolumePublication(ctx, gomock.Any()).Return(nil).AnyTimes()
	mockStoreClient.EXPECT().GetVersion(ctx).Return(storeVersion, nil).Times(1)
	storeVersion.PublicationsSynced = true
	mockStoreClient.EXPECT().SetVersion(ctx, storeVersion).Return(nil).Times(1)
	err = o.ReconcileVolumePublications(ctx, attachedLegacyVolumes)
	assert.NoError(t, err)

	// Get the publications from the cache.
	cachedPublications := o.volumePublications.Map()
	assert.NotEmpty(t, cachedPublications)

	// This is multi-attached volume, so all publications can have the same access info.
	for volName, nodesToPublications := range cachedPublications {
		assert.Equal(t, volName, volume.Config.Name)
		for _, publication := range nodesToPublications {
			assert.NotNil(t, publication)
			assert.Equal(t, publication.ReadOnly, volume.Config.AccessInfo.ReadOnly)
			assert.Equal(t, publication.AccessMode, volume.Config.AccessInfo.AccessMode)
		}
	}

	// Expect this to be true.
	assert.True(t, o.volumePublicationsSynced)
}

func TestReconcileVolumePublications_FailsToAddMissingVolumePublications(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	// Set up fake values for testing against.
	ctx := context.TODO()
	volumeName := "foo"
	nodeNameOne := "bar"
	nodeNameTwo := "baz"
	attachedLegacyVolumeOne := &models.VolumePublicationExternal{
		Name:       models.GenerateVolumePublishName(volumeName, nodeNameOne),
		NodeName:   nodeNameOne,
		VolumeName: volumeName,
	}
	attachedLegacyVolumeTwo := &models.VolumePublicationExternal{
		Name:       models.GenerateVolumePublishName(volumeName, nodeNameTwo),
		NodeName:   nodeNameTwo,
		VolumeName: volumeName,
	}
	attachedLegacyVolumeWithNoTridentVolume := &models.VolumePublicationExternal{
		Name:       models.GenerateVolumePublishName("buz", nodeNameTwo),
		NodeName:   nodeNameTwo,
		VolumeName: "buz",
	}

	attachedLegacyVolumes := []*models.VolumePublicationExternal{
		attachedLegacyVolumeOne,
		attachedLegacyVolumeTwo,
		attachedLegacyVolumeWithNoTridentVolume,
	}
	volume := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name: volumeName,
			AccessInfo: models.VolumeAccessInfo{
				ReadOnly:   false,
				AccessMode: 5,
			},
		},
	}
	publication := &models.VolumePublication{
		Name:       models.GenerateVolumePublishName(volumeName, nodeNameTwo),
		NodeName:   nodeNameTwo,
		VolumeName: volumeName,
		ReadOnly:   false,
		AccessMode: 5,
	}

	// Set up caches and inject mocks to test if a publication is created or the legacy volume.
	o := getOrchestrator(t, false)
	// Reset this to false to ensure reconcile fails to update it.
	o.volumePublicationsSynced = false
	o.storeClient = mockStoreClient
	o.volumes[volumeName] = volume
	err := o.volumePublications.Set(publication.VolumeName, publication.NodeName, publication)
	assert.NoError(t, err)

	// Set up expected mock calls.
	mockStoreClient.EXPECT().AddVolumePublication(ctx,
		gomock.Any()).Return(fmt.Errorf("store error")).Times(len(attachedLegacyVolumes) - 1)
	err = o.ReconcileVolumePublications(ctx, attachedLegacyVolumes)
	assert.Error(t, err)

	// Get the publications from the cache.
	cachedPublications := o.volumePublications.Map()
	assert.NotEmpty(t, cachedPublications)

	// The legacy attached volume shouldn't have been added to the cache if there was a store error.
	_, ok := cachedPublications[attachedLegacyVolumeOne.Name][attachedLegacyVolumeOne.NodeName]
	assert.False(t, ok)
	assert.False(t, o.volumePublicationsSynced)
}

func TestReconcileVolumePublications_FailsWithBootstrapError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	// Set up fake values for testing against.
	ctx := context.TODO()
	attachedLegacyVolumes := []*models.VolumePublicationExternal{}

	// Set up caches and inject mocks to test if a publication is created or the legacy volume.
	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient
	o.bootstrapError = errors.NotReadyError()
	o.volumePublicationsSynced = false

	// Set up expected mock calls.
	mockStoreClient.EXPECT().AddVolumePublication(ctx, gomock.Any()).Return(nil).Times(0)
	err := o.ReconcileVolumePublications(ctx, attachedLegacyVolumes)
	assert.Error(t, err)
	assert.False(t, o.volumePublicationsSynced)
}

func TestReconcileVolumePublications_WhenNoLegacyAttachedVolumesExist(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	// Set up fake values for testing against.
	ctx := context.TODO()
	attachedLegacyVolumes := []*models.VolumePublicationExternal{}
	storeVersion := &config.PersistentStateVersion{
		PersistentStoreVersion: string(persistentstore.CRDV1Store),
		OrchestratorAPIVersion: config.OrchestratorAPIVersion,
		PublicationsSynced:     false,
	}

	// Set up caches and inject mocks to test if a publication is created or the legacy volume.
	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient

	// Set up expected mock calls.
	mockStoreClient.EXPECT().AddVolumePublication(ctx, gomock.Any()).Return(nil).Times(0)
	mockStoreClient.EXPECT().GetVersion(ctx).Return(storeVersion, nil).Times(1)
	storeVersion.PublicationsSynced = true
	mockStoreClient.EXPECT().SetVersion(ctx, storeVersion).Return(nil).Times(1)
	err := o.ReconcileVolumePublications(ctx, attachedLegacyVolumes)
	assert.NoError(t, err)
	assert.True(t, o.volumePublicationsSynced)
}

func TestUpdatePublicationSyncStatus(t *testing.T) {
	storeErr := errors.New("store error")
	storeVersion := &config.PersistentStateVersion{
		PersistentStoreVersion: string(persistentstore.CRDV1Store),
		OrchestratorAPIVersion: config.OrchestratorAPIVersion,
		PublicationsSynced:     false,
	}
	tests := map[string]struct {
		mocks      func(s *mockpersistentstore.MockStoreClient)
		shouldFail bool
	}{
		"when store client can't get the version": {
			func(s *mockpersistentstore.MockStoreClient) {
				s.EXPECT().GetVersion(gomock.Any()).Return(storeVersion, storeErr).Times(1)
			},
			true,
		},
		"when store client can't set the version": {
			func(s *mockpersistentstore.MockStoreClient) {
				s.EXPECT().GetVersion(gomock.Any()).Return(storeVersion, nil).Times(1)
				storeVersion.PublicationsSynced = true
				s.EXPECT().SetVersion(gomock.Any(), storeVersion).Return(storeErr).Times(1)
			},
			true,
		},
		"when store client does can get and set the version": {
			func(s *mockpersistentstore.MockStoreClient) {
				s.EXPECT().GetVersion(gomock.Any()).Return(storeVersion, nil).Times(1)
				storeVersion.PublicationsSynced = true
				s.EXPECT().SetVersion(gomock.Any(), storeVersion).Return(nil).Times(1)
			},
			false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			defer func(c *config.PersistentStateVersion) {
				storeVersion = c
			}(storeVersion)

			mockCtrl := gomock.NewController(t)
			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			test.mocks(mockStoreClient)

			// Set up caches and inject mocks to test if a publication is created or the legacy volume.
			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient

			err := o.setPublicationsSynced(context.Background(), test.shouldFail)
			assert.Equal(t, o.volumePublicationsSynced, test.shouldFail)
			if test.shouldFail {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestPublishedNodesForBackend(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	o := getOrchestrator(t, false)

	// orchestrator has nodeA and nodeB, backend has published to nodeA
	o.nodes.Set("nodeA", &models.Node{Name: "nodeA"})
	o.nodes.Set("nodeB", &models.Node{Name: "nodeB"})
	o.volumePublications.Set("vol1", "nodeA", &models.VolumePublication{
		NodeName:   "nodeA",
		VolumeName: "vol1",
	})
	o.volumePublications.Set("vol3", "nodeB", &models.VolumePublication{
		NodeName:   "nodeB",
		VolumeName: "vol3",
	})
	mockBackend.EXPECT().Volumes().Return(makeSyncMap(map[string]*storage.Volume{
		"vol1": {Config: &storage.VolumeConfig{Name: "vol1", ExportPolicy: "pol1"}},
		"vol2": {Config: &storage.VolumeConfig{Name: "vol2", ExportPolicy: "pol2"}},
	}))
	expectedNodes := []*models.Node{o.nodes.Get("nodeA")}

	actualNodes := o.publishedNodesForBackend(mockBackend)
	assert.Equal(t, expectedNodes, actualNodes)
}

func TestVolumePublicationsForBackend(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	o := getOrchestrator(t, false)

	// orchestrator has nodeA and nodeB, backend has published to nodeA
	o.nodes.Set("nodeA", &models.Node{Name: "nodeA"})
	o.nodes.Set("nodeB", &models.Node{Name: "nodeB"})
	o.volumePublications.Set("vol1", "nodeA", &models.VolumePublication{
		NodeName:   "nodeA",
		VolumeName: "vol1",
	})
	o.volumePublications.Set("vol3", "nodeB", &models.VolumePublication{
		NodeName:   "nodeB",
		VolumeName: "vol3",
	})
	mockBackend.EXPECT().Volumes().Return(makeSyncMap(map[string]*storage.Volume{
		"vol1": {Config: &storage.VolumeConfig{Name: "vol1", ExportPolicy: "pol1"}},
		"vol2": {Config: &storage.VolumeConfig{Name: "vol2", ExportPolicy: "pol2"}},
	}))

	expectedVolToPubs := map[string][]*models.VolumePublication{
		"vol1": {
			{
				NodeName:   "nodeA",
				VolumeName: "vol1",
			},
		},
		"vol2": {},
	}

	actualVolToPubs := o.volumePublicationsForBackend(mockBackend)
	assert.Equal(t, expectedVolToPubs, actualVolToPubs)
}

func TestReconcileBackendState(t *testing.T) {
	// Set fake values
	backendUUID := "1234"
	backendName := "Fake Backend"
	testReason := "Test Reason"
	mockUpdateError := fmt.Errorf("returning error on UpdateBackend")

	fakeConfig, _ := fakedriver.NewFakeStorageDriverConfigJSONWithDebugTraceFlags(
		backendName, "", nil, "fakeBackend_",
	)

	tests := []struct {
		name           string
		setupMocks     func(*mockstorage.MockBackend, *mockpersistentstore.MockStoreClient, *roaring.Bitmap)
		bootstrapError error
		expectError    bool
		errorMessage   string
	}{
		{
			name: "unsupported driver",
			setupMocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient, changeMap *roaring.Bitmap) {
				mockBackend.EXPECT().CanGetState().Return(false)
			},
			expectError: false,
		},
		{
			name: "bootstrap error",
			setupMocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient, changeMap *roaring.Bitmap) {
				mockBackend.EXPECT().CanGetState().Return(true)
			},
			bootstrapError: fmt.Errorf("returning bootstrap error"),
			expectError:    true,
			errorMessage:   "should return bootstrap error",
		},
		{
			name: "changeMap nil",
			setupMocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient, changeMap *roaring.Bitmap) {
				mockBackend.EXPECT().CanGetState().Return(true)
				mockBackend.EXPECT().GetBackendState(ctx()).Return("", nil)
				mockBackend.EXPECT().UpdateBackendState(gomock.Any(), "").AnyTimes()
			},
			expectError: false,
		},
		{
			name: "changeMap contains reasonChange, nil reason, error on storeclient.UpdateBackend",
			setupMocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient, changeMap *roaring.Bitmap) {
				changeMap.Add(storage.BackendStateReasonChange)
				mockBackend.EXPECT().CanGetState().Return(true)
				mockBackend.EXPECT().GetBackendState(ctx()).Return("", changeMap)
				mockBackend.EXPECT().UpdateBackendState(gomock.Any(), "").AnyTimes()
				mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), gomock.Any()).Return(mockUpdateError)
			},
			expectError:  true,
			errorMessage: "should be error",
		},
		{
			name: "changeMap contains reasonChange, non-nil reason",
			setupMocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient, changeMap *roaring.Bitmap) {
				changeMap.Add(storage.BackendStateReasonChange)
				mockBackend.EXPECT().CanGetState().Return(true)
				mockBackend.EXPECT().GetBackendState(ctx()).Return(testReason, changeMap)
				mockBackend.EXPECT().UpdateBackendState(gomock.Any(), testReason).AnyTimes()
				mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), gomock.Any()).Return(nil)
			},
			expectError: false,
		},
		{
			name: "changeMap contains BackendStateReasonChange and BackendStatePoolsChange",
			setupMocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient, changeMap *roaring.Bitmap) {
				changeMap.Add(storage.BackendStateReasonChange)
				changeMap.Add(storage.BackendStatePoolsChange)
				mockBackend.EXPECT().CanGetState().Return(true)
				mockBackend.EXPECT().GetBackendState(ctx()).Return("", changeMap)
				mockBackend.EXPECT().UpdateBackendState(gomock.Any(), "").AnyTimes()
				mockBackend.EXPECT().ConfigRef().Return("")
				mockBackend.EXPECT().MarshalDriverConfig().Return([]byte(fakeConfig), nil)
				mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), gomock.Any()).Return(nil).Times(2)
			},
			expectError: false,
		},
		{
			name: "changeMap contains BackendStateReasonChange, BackendStatePoolsChange and BackendStateAPIVersionChange",
			setupMocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient, changeMap *roaring.Bitmap) {
				changeMap.Add(storage.BackendStateReasonChange)
				changeMap.Add(storage.BackendStatePoolsChange)
				changeMap.Add(storage.BackendStateAPIVersionChange)
				mockBackend.EXPECT().CanGetState().Return(true)
				mockBackend.EXPECT().GetBackendState(ctx()).Return("", changeMap)
				mockBackend.EXPECT().UpdateBackendState(gomock.Any(), "").AnyTimes()
				mockBackend.EXPECT().ConfigRef().Return("")
				mockBackend.EXPECT().MarshalDriverConfig().Return([]byte(fakeConfig), nil)
				mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), gomock.Any()).Return(nil).Times(2)
			},
			expectError: false,
		},
		{
			name: "configRef that is passed doesn't match the one that is stored in the backend",
			setupMocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient, changeMap *roaring.Bitmap) {
				changeMap.Add(storage.BackendStateReasonChange)
				changeMap.Add(storage.BackendStatePoolsChange)
				mockBackend.EXPECT().CanGetState().Return(true)
				mockBackend.EXPECT().GetBackendState(ctx()).Return("", changeMap)
				mockBackend.EXPECT().UpdateBackendState(gomock.Any(), "").AnyTimes()
				mockBackend.EXPECT().ConfigRef().Return("123456789")
				mockBackend.EXPECT().MarshalDriverConfig().Return([]byte(fakeConfig), nil)
				mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), gomock.Any()).Return(nil).Times(1)
			},
			expectError:  true,
			errorMessage: "should be error",
		},
		{
			name: "changeMap contains BackendStateDataAccessChange, backend CR is updated",
			setupMocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient, changeMap *roaring.Bitmap) {
				changeMap.Add(storage.BackendStateDataAccessChange)
				mockBackend.EXPECT().CanGetState().Return(true)
				mockBackend.EXPECT().GetBackendState(ctx()).Return("", changeMap)
				mockBackend.EXPECT().UpdateBackendState(gomock.Any(), "").AnyTimes()
				mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), mockBackend).Return(nil).Times(1)
			},
			expectError: false,
		},
		{
			name: "changeMap contains BackendStateDataAccessChange and BackendStateReasonChange, backend CR is updated once",
			setupMocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient, changeMap *roaring.Bitmap) {
				changeMap.Add(storage.BackendStateDataAccessChange)
				changeMap.Add(storage.BackendStateReasonChange)
				mockBackend.EXPECT().CanGetState().Return(true)
				mockBackend.EXPECT().GetBackendState(ctx()).Return("", changeMap)
				mockBackend.EXPECT().UpdateBackendState(gomock.Any(), "").AnyTimes()
				mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), mockBackend).Return(nil).Times(1)
			},
			expectError: false,
		},
		{
			name: "changeMap contains BackendStateDataAccessChange, error on storeclient.UpdateBackend",
			setupMocks: func(mockBackend *mockstorage.MockBackend, mockStoreClient *mockpersistentstore.MockStoreClient, changeMap *roaring.Bitmap) {
				changeMap.Add(storage.BackendStateDataAccessChange)
				mockBackend.EXPECT().CanGetState().Return(true)
				mockBackend.EXPECT().GetBackendState(ctx()).Return("", changeMap)
				mockBackend.EXPECT().UpdateBackendState(gomock.Any(), "").AnyTimes()
				mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), mockBackend).Return(mockUpdateError)
			},
			expectError:  true,
			errorMessage: "should be error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			changeMap := roaring.New()

			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient
			o.bootstrapError = tt.bootstrapError

			// Set up common expectations
			mockStoreClient.EXPECT().AddBackend(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()
			mockBackend.EXPECT().GetDriverName().Return("fake").AnyTimes()
			mockBackend.EXPECT().Name().Return(backendName).AnyTimes()
			mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()

			// Set up test-specific expectations
			tt.setupMocks(mockBackend, mockStoreClient, changeMap)

			// Add fake backend if no bootstrap error
			if tt.bootstrapError == nil {
				if _, err := o.AddBackend(ctx(), fakeConfig, ""); err != nil {
					t.Errorf("Unable to add backend %s: %v", backendName, err)
				}
			}

			// Execute
			err := o.reconcileBackendState(ctx(), mockBackend)

			// Assert
			if tt.expectError {
				assert.Error(t, err, tt.errorMessage)
			} else {
				assert.NoError(t, err, "should be no error")
			}
		})
	}
}

// confirmingBackend counts the data LIF publish confirmations the core sends to a backend.
type confirmingBackend struct {
	storage.Backend
	confirmed int
}

func (b *confirmingBackend) ConfirmDataLIFsPublished() { b.confirmed++ }

func (b *confirmingBackend) SmartCopy() interface{} { return b }

func TestReconcileBackendStateConfirmsDataLIFPublish(t *testing.T) {
	tests := []struct {
		name            string
		storeErr        error
		expectConfirmed int
	}{
		{name: "PersistSucceeds", expectConfirmed: 1},
		{name: "PersistFails", storeErr: fmt.Errorf("returning error on UpdateBackend")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockBackend := mockstorage.NewMockBackend(mockCtrl)
			mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
			backend := &confirmingBackend{Backend: mockBackend}

			o := getOrchestrator(t, false)
			o.storeClient = mockStoreClient

			changeMap := roaring.New()
			changeMap.Add(storage.BackendStateDataAccessChange)
			mockBackend.EXPECT().Name().Return("backend1").AnyTimes()
			mockBackend.EXPECT().CanGetState().Return(true)
			mockBackend.EXPECT().GetBackendState(gomock.Any()).Return("", changeMap)
			mockBackend.EXPECT().UpdateBackendState(gomock.Any(), "")
			mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), backend).Return(tt.storeErr)

			err := o.reconcileBackendState(ctx(), backend)

			assert.Equal(t, tt.storeErr, err)
			assert.Equal(t, tt.expectConfirmed, backend.confirmed)
		})
	}
}

// TestPeriodicallyReconcileBackendState is majorly for code coverage, as all other called functions have respective
// unit tests and no need to test once again here.
func TestPeriodicallyReconcileBackendState(t *testing.T) {
	// Set fake values
	backendUUID := "1234"

	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient

	// Test 1: poll interval 0, would not create the loop
	o.PeriodicallyReconcileBackendState(0)
	assert.Nil(t, o.stopReconcileBackendLoop, "reconcile backend loop should not have started")

	// Test 2: with one backend added and interval 0.1s
	mockBackend.EXPECT().CanGetState().Return(true).MinTimes(1)
	mockBackend.EXPECT().Name().Return(backendUUID).MinTimes(1)
	o.bootstrapError = fmt.Errorf("test error")
	o.backends[backendUUID] = mockBackend
	go o.PeriodicallyReconcileBackendState(100 * time.Millisecond)

	// Wait for loop to run at least once.
	time.Sleep(1 * time.Second)

	// stop orchestrator
	o.Stop()
}

func TestUpdateMirror_BootstrapError(t *testing.T) {
	pvcVolumeName := "vol"
	snapshotName := "snapshot-123"

	o := getOrchestrator(t, false)
	o.bootstrapError = errors.New("failed")

	err := o.UpdateMirror(ctx(), pvcVolumeName, snapshotName)
	assert.Error(t, err, "UpdateMirror should have failed")
}

func TestUpdateMirror_VolumeNotFound(t *testing.T) {
	pvcVolumeName := "vol"
	snapshotName := "snapshot-123"

	o := getOrchestrator(t, false)

	err := o.UpdateMirror(ctx(), pvcVolumeName, snapshotName)
	assert.Error(t, err, "UpdateMirror should have failed")
}

func TestUpdateMirror_BackendNotFound(t *testing.T) {
	pvcVolumeName := "vol"
	snapshotName := ""

	o := getOrchestrator(t, false)
	vol := &storage.Volume{
		Config:      &storage.VolumeConfig{Name: pvcVolumeName},
		BackendUUID: "12345",
	}
	o.volumes[pvcVolumeName] = vol

	err := o.UpdateMirror(ctx(), pvcVolumeName, snapshotName)
	assert.Error(t, err, "UpdateMirror should have failed")
}

func TestUpdateMirror_BackendCannotMirror(t *testing.T) {
	pvcVolumeName := "vol"
	snapshotName := ""
	backendUUID := "12345"

	o := getOrchestrator(t, false)
	vol := &storage.Volume{
		Config:      &storage.VolumeConfig{Name: pvcVolumeName},
		BackendUUID: backendUUID,
	}
	o.volumes[pvcVolumeName] = vol

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	mockBackend := mockstorage.NewMockBackend(mockCtrl)

	o.backends[backendUUID] = mockBackend

	mockBackend.EXPECT().GetDriverName().AnyTimes()
	mockBackend.EXPECT().State()
	mockBackend.EXPECT().Name()
	mockBackend.EXPECT().BackendUUID().Times(2)
	mockBackend.EXPECT().CanMirror().Return(false)

	err := o.UpdateMirror(ctx(), pvcVolumeName, snapshotName)
	assert.Error(t, err, "UpdateMirror should have failed")
}

func TestUpdateMirror_UpdateSucceeded(t *testing.T) {
	pvcVolumeName := "vol"
	snapshotName := ""
	backendUUID := "12345"
	internalName := "pvc_123"

	o := getOrchestrator(t, false)
	vol := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         pvcVolumeName,
			InternalName: internalName,
		},
		BackendUUID: backendUUID,
	}
	o.volumes[pvcVolumeName] = vol

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	mockBackend := mockstorage.NewMockBackend(mockCtrl)

	o.backends[backendUUID] = mockBackend

	mockBackend.EXPECT().GetDriverName().Times(2)
	mockBackend.EXPECT().State()
	mockBackend.EXPECT().Name()
	mockBackend.EXPECT().BackendUUID().Times(2)
	mockBackend.EXPECT().CanMirror().Return(true)
	mockBackend.EXPECT().UpdateMirror(gomock.Any(), internalName, snapshotName)

	err := o.UpdateMirror(ctx(), pvcVolumeName, snapshotName)
	assert.NoError(t, err, "UpdateMirror should have succeeded")
}

func TestCheckMirrorTransferState_BootstrapError(t *testing.T) {
	pvcVolumeName := "vol"

	o := getOrchestrator(t, false)
	o.bootstrapError = errors.New("failed")

	_, err := o.CheckMirrorTransferState(ctx(), pvcVolumeName)
	assert.Error(t, err, "CheckMirrorTransferState should have failed")
}

func TestCheckMirrorTransferState_VolumeNotFound(t *testing.T) {
	pvcVolumeName := "vol"

	o := getOrchestrator(t, false)

	_, err := o.CheckMirrorTransferState(ctx(), pvcVolumeName)
	assert.Error(t, err, "CheckMirrorTransferState should have failed")
}

func TestCheckMirrorTransferState_BackendNotFound(t *testing.T) {
	pvcVolumeName := "vol"

	o := getOrchestrator(t, false)
	vol := &storage.Volume{
		Config:      &storage.VolumeConfig{Name: pvcVolumeName},
		BackendUUID: "12345",
	}
	o.volumes[pvcVolumeName] = vol

	_, err := o.CheckMirrorTransferState(ctx(), pvcVolumeName)
	assert.Error(t, err, "CheckMirrorTransferState should have failed")
}

func TestCheckMirrorTransferState_BackendCannotMirror(t *testing.T) {
	pvcVolumeName := "vol"
	backendUUID := "12345"

	o := getOrchestrator(t, false)
	vol := &storage.Volume{
		Config:      &storage.VolumeConfig{Name: pvcVolumeName},
		BackendUUID: backendUUID,
	}
	o.volumes[pvcVolumeName] = vol

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	mockBackend := mockstorage.NewMockBackend(mockCtrl)

	o.backends[backendUUID] = mockBackend

	mockBackend.EXPECT().GetDriverName().AnyTimes()
	mockBackend.EXPECT().State()
	mockBackend.EXPECT().Name()
	mockBackend.EXPECT().BackendUUID().Times(2)
	mockBackend.EXPECT().CanMirror().Return(false)

	_, err := o.CheckMirrorTransferState(ctx(), pvcVolumeName)
	assert.Error(t, err, "CheckMirrorTransferState should have failed")
}

func TestCheckMirrorTransferState_CheckSucceeded(t *testing.T) {
	pvcVolumeName := "vol"
	backendUUID := "12345"
	internalName := "pvc_123"

	o := getOrchestrator(t, false)
	vol := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         pvcVolumeName,
			InternalName: internalName,
		},
		BackendUUID: backendUUID,
	}
	o.volumes[pvcVolumeName] = vol

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	mockBackend := mockstorage.NewMockBackend(mockCtrl)

	o.backends[backendUUID] = mockBackend

	mockBackend.EXPECT().GetDriverName().AnyTimes()
	mockBackend.EXPECT().State()
	mockBackend.EXPECT().Name()
	mockBackend.EXPECT().BackendUUID().Times(2)
	mockBackend.EXPECT().CanMirror().Return(true)
	mockBackend.EXPECT().CheckMirrorTransferState(gomock.Any(), internalName)

	_, err := o.CheckMirrorTransferState(ctx(), pvcVolumeName)
	assert.NoError(t, err, "CheckMirrorTransferState should have succeeded")
}

func TestGetMirrorTransferTime_BootstrapError(t *testing.T) {
	pvcVolumeName := "vol"

	o := getOrchestrator(t, false)
	o.bootstrapError = errors.New("failed")

	_, err := o.GetMirrorTransferTime(ctx(), pvcVolumeName)
	assert.Error(t, err, "GetMirrorTransferTime should have failed")
}

func TestGetMirrorTransferTime_VolumeNotFound(t *testing.T) {
	pvcVolumeName := "vol"

	o := getOrchestrator(t, false)

	_, err := o.GetMirrorTransferTime(ctx(), pvcVolumeName)
	assert.Error(t, err, "GetMirrorTransferTime should have failed")
}

func TestGetMirrorTransferTime_BackendNotFound(t *testing.T) {
	pvcVolumeName := "vol"

	o := getOrchestrator(t, false)
	vol := &storage.Volume{
		Config:      &storage.VolumeConfig{Name: pvcVolumeName},
		BackendUUID: "12345",
	}
	o.volumes[pvcVolumeName] = vol

	_, err := o.GetMirrorTransferTime(ctx(), pvcVolumeName)
	assert.Error(t, err, "GetMirrorTransferTime should have failed")
}

func TestGetMirrorTransferTime_BackendCannotMirror(t *testing.T) {
	pvcVolumeName := "vol"
	backendUUID := "12345"

	o := getOrchestrator(t, false)
	vol := &storage.Volume{
		Config:      &storage.VolumeConfig{Name: pvcVolumeName},
		BackendUUID: backendUUID,
	}
	o.volumes[pvcVolumeName] = vol

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	mockBackend := mockstorage.NewMockBackend(mockCtrl)

	o.backends[backendUUID] = mockBackend

	mockBackend.EXPECT().GetDriverName().AnyTimes()
	mockBackend.EXPECT().State()
	mockBackend.EXPECT().Name()
	mockBackend.EXPECT().BackendUUID().Times(2)
	mockBackend.EXPECT().CanMirror().Return(false)

	_, err := o.GetMirrorTransferTime(ctx(), pvcVolumeName)
	assert.Error(t, err, "GetMirrorTransferTime should have failed")
}

func TestGetMirrorTransferTime_CheckSucceeded(t *testing.T) {
	pvcVolumeName := "vol"
	backendUUID := "12345"
	internalName := "pvc_123"

	o := getOrchestrator(t, false)
	vol := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:         pvcVolumeName,
			InternalName: internalName,
		},
		BackendUUID: backendUUID,
	}
	o.volumes[pvcVolumeName] = vol

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	mockBackend := mockstorage.NewMockBackend(mockCtrl)

	o.backends[backendUUID] = mockBackend

	mockBackend.EXPECT().GetDriverName().AnyTimes()
	mockBackend.EXPECT().State()
	mockBackend.EXPECT().Name()
	mockBackend.EXPECT().BackendUUID().Times(2)
	mockBackend.EXPECT().CanMirror().Return(true)
	mockBackend.EXPECT().GetMirrorTransferTime(gomock.Any(), internalName)

	_, err := o.GetMirrorTransferTime(ctx(), pvcVolumeName)
	assert.NoError(t, err, "GetMirrorTransferTime should have succeeded")
}

func TestUpdateBackendState(t *testing.T) {
	// Setting up for the test cases.
	backendUUID := "1234"
	ctx := context.Background()
	mockCtrl := gomock.NewController(t)
	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	fakeStorageDriver := fakedriver.NewFakeStorageDriverWithDebugTraceFlags(nil)
	o := getOrchestrator(t, false)
	o.storeClient = mockStoreClient
	o.bootstrapError = nil
	o.backends[backendUUID] = mockBackend

	mockBackend.EXPECT().Name().Return("something").AnyTimes()
	mockBackend.EXPECT().Driver().Return(fakeStorageDriver).AnyTimes()
	mockBackend.EXPECT().GetDriverName().Return("ontap").AnyTimes()
	mockBackend.EXPECT().SetState(gomock.Any()).AnyTimes()
	mockBackend.EXPECT().SetUserState(gomock.Any()).AnyTimes()
	mockBackend.EXPECT().ConstructExternal(gomock.Any()).AnyTimes()
	mockBackend.EXPECT().Terminate(gomock.Any()).AnyTimes()
	mockStoreClient.EXPECT().UpdateBackend(gomock.Any(), gomock.Any()).AnyTimes()

	// Test 1 - where backendName is correct, but it returns a backendUUID which is not mapped in backends map.
	mockBackend.EXPECT().BackendUUID().Return("7890").Times(2)
	mockBackend.EXPECT().State().Return(storage.Online).Times(1)
	_, err := o.UpdateBackendState(ctx, "something", "", "suspended")
	assert.Error(t, err, "should return an error as backendUUID is not mapped in backends map")

	// From here on we need the following for every test cases.
	mockBackend.EXPECT().BackendUUID().Return(backendUUID).AnyTimes()

	// Test 2 - where we provide wrong backend name.
	mockBackend.EXPECT().State().Return(storage.Online).Times(1)
	_, err = o.UpdateBackendState(ctx, "fake", "", "suspended")
	assert.Error(t, err, "should return error backend not found")

	// Test 3 - where we provide states to both userBackendState and backendState.
	_, err = o.UpdateBackendState(ctx, "something", "suspended", "online")
	assert.Error(t, err, "should return error as we are trying to update both userBackendState and backendState")

	// Test 4 - where we don't provide any state.
	_, err = o.UpdateBackendState(ctx, "something", "", "")
	assert.Error(t, err, "should return error as we are not providing any state")

	// Test 5 - where we provide wrong backendState.
	mockBackend.EXPECT().State().Return(storage.Online).Times(1)
	_, err = o.UpdateBackendState(ctx, "something", "fake", "")
	assert.Error(t, err, "should return error, we are providing wrong backendState")

	// Test 6 - where we provide correct backendState.
	mockBackend.EXPECT().State().Return(storage.Failed).Times(1)
	_, err = o.UpdateBackendState(ctx, "something", "failed", "")
	assert.NoError(t, err, "should not return any error")

	// Test 7 - where we provide wrong userBackendState
	mockBackend.EXPECT().State().Return(storage.Online).Times(1)
	_, err = o.UpdateBackendState(ctx, "something", "", "fake")
	assert.Error(t, err, "should return error, we are providing wrong userBackendState")

	// Test 8 - we are trying to suspend a backend when backend itself is neither online,offline nor failed.
	mockBackend.EXPECT().State().Return(storage.Deleting).Times(5)
	mockBackend.EXPECT().UserState().Return(storage.UserNormal).Times(1)
	_, err = o.UpdateBackendState(ctx, "something", "", "suspended")
	assert.Error(t, err, "should return error, we are trying to suspend a backend which is neither online,offline or failed.")

	// Test 9 - set backend to userSuspended when state is online.
	mockBackend.EXPECT().State().Return(storage.Online).Times(2)
	mockBackend.EXPECT().UserState().Return(storage.UserNormal).Times(1)
	_, err = o.UpdateBackendState(ctx, "something", "", "suspended")
	assert.NoError(t, err, "should be no error")

	// Test 10 - set backend to userSuspended when state is offline.
	mockBackend.EXPECT().State().Return(storage.Offline).Times(3)
	mockBackend.EXPECT().UserState().Return(storage.UserNormal).Times(1)
	_, err = o.UpdateBackendState(ctx, "something", "", "Suspended")
	assert.NoError(t, err, "should be no error")

	// Test 11 - set backend to userSuspended when state is failed.
	mockBackend.EXPECT().State().Return(storage.Failed).Times(4)
	mockBackend.EXPECT().UserState().Return(storage.UserNormal).Times(1)
	_, err = o.UpdateBackendState(ctx, "something", "", "SUSpended")
	assert.NoError(t, err, "should be no error")

	// Test 12 - set backend to userNormal when it is in userSuspended and state is online.
	mockBackend.EXPECT().State().Return(storage.Online).Times(1)
	mockBackend.EXPECT().UserState().Return(storage.UserSuspended).Times(1)
	_, err = o.UpdateBackendState(ctx, "something", "", "nOrmal")
	assert.NoError(t, err, "should be no error")

	// Test 13 - idempotent check.
	mockBackend.EXPECT().State().Return(storage.Online).Times(1)
	mockBackend.EXPECT().UserState().Return(storage.UserSuspended).Times(1)
	_, err = o.UpdateBackendState(ctx, "something", "", "suspended")
	assert.NoError(t, err, "should be no error")

	// Test 14 - bootstrap error
	o.bootstrapError = fmt.Errorf("bootstrap error")
	_, err = o.UpdateBackendState(ctx, "something", "", "suspended")
	assert.Error(t, err, "should return error, bootstrap error")
	o.bootstrapError = nil

	// Test 15 - when commonConfig.userState in tbc is set
	fakeStorageDriver.Config.UserState = "suspended"
	mockBackend.EXPECT().State().Return(storage.Online).Times(1)
	mockBackend.EXPECT().ConfigRef().Return("1234").Times(1)
	_, err = o.UpdateBackendState(ctx, "something", "", "suspended")
	assert.Errorf(t, err, "should return error, userBackendState is set in commonConfig, so modifying via cli is not allowed")

	// Test 16 - when commonConfig.userState in tbe is set, and there's no tbc linked to this tbe yet.
	fakeStorageDriver.Config.UserState = "suspended"
	mockBackend.EXPECT().ConfigRef().Return("").Times(1)
	mockBackend.EXPECT().State().Return(storage.Online).Times(1)
	mockBackend.EXPECT().UserState().Return(storage.UserSuspended).Times(1)
	_, err = o.UpdateBackendState(ctx, "something", "", "suspended")
	assert.NoError(t, err, "update to userState via tridentctl should be allowed when there's no tbc linked to this tbe yet")
}

func TestBootstrapAutogrowPolicies(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	o := &TridentOrchestrator{
		storeClient:      mockStoreClient,
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
	}

	tests := []struct {
		name          string
		context       config.DriverContext
		mockPolicies  []*storage.AutogrowPolicyPersistent
		mockError     error
		expectedCount int
		expectError   bool
	}{
		{
			name:    "Bootstrap in CSI mode with policies",
			context: config.ContextCSI,
			mockPolicies: []*storage.AutogrowPolicyPersistent{
				{
					Name:          "policy1",
					UsedThreshold: "80%",
					GrowthAmount:  "20%",
					MaxSize:       "1000Gi",
					State:         storage.AutogrowPolicyStateSuccess,
				},
				{
					Name:          "policy2",
					UsedThreshold: "90%",
					GrowthAmount:  "10%",
					MaxSize:       "",
					State:         storage.AutogrowPolicyStateFailed,
				},
			},
			mockError:     nil,
			expectedCount: 2,
			expectError:   false,
		},
		{
			name:          "Bootstrap in Docker mode",
			context:       config.ContextDocker,
			mockPolicies:  []*storage.AutogrowPolicyPersistent{},
			mockError:     nil,
			expectedCount: 0,
			expectError:   false,
		},
		{
			name:          "Bootstrap with store error",
			context:       config.ContextCSI,
			mockPolicies:  nil,
			mockError:     fmt.Errorf("store error"),
			expectedCount: 0,
			expectError:   true,
		},
		{
			name:          "Bootstrap with empty policy list",
			context:       config.ContextCSI,
			mockPolicies:  []*storage.AutogrowPolicyPersistent{},
			mockError:     nil,
			expectedCount: 0,
			expectError:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set context
			origContext := config.CurrentDriverContext
			config.CurrentDriverContext = tt.context
			defer func() { config.CurrentDriverContext = origContext }()

			// Clear policies
			o.autogrowPolicies = make(map[string]*storage.AutogrowPolicy)

			// Setup mock - now always called regardless of context
			mockStoreClient.EXPECT().
				GetAutogrowPolicies(gomock.Any()).
				Return(tt.mockPolicies, tt.mockError).
				Times(1)

			// Call bootstrap
			err := o.bootstrapAutogrowPolicies(ctx())

			// Verify
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Len(t, o.autogrowPolicies, tt.expectedCount)
			}
		})
	}
}

func TestAddAutogrowPolicy(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockBackend.EXPECT().GetDriverName().Return("fake").AnyTimes()
	mockBackend.EXPECT().BackendUUID().Return("test-backend-uuid").AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().Name().Return("fake-backend").AnyTimes()

	o := &TridentOrchestrator{
		backends:         map[string]storage.Backend{"test-backend-uuid": mockBackend},
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		storageClasses:   make(map[string]*storageclass.StorageClass),
		volumes:          make(map[string]*storage.Volume),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	tests := []struct {
		name             string
		config           *storage.AutogrowPolicyConfig
		existingPolicies map[string]*storage.AutogrowPolicy
		expectError      bool
		errorContains    string
	}{
		{
			name: "Add new policy successfully",
			config: &storage.AutogrowPolicyConfig{
				Name:          "test-policy",
				UsedThreshold: "80%",
				GrowthAmount:  "20%",
				MaxSize:       "1000Gi",
				State:         storage.AutogrowPolicyStateSuccess,
			},
			existingPolicies: map[string]*storage.AutogrowPolicy{},
			expectError:      false,
		},
		{
			name: "Add policy that already exists",
			config: &storage.AutogrowPolicyConfig{
				Name:          "existing-policy",
				UsedThreshold: "80%",
				GrowthAmount:  "20%",
				MaxSize:       "1000Gi",
				State:         storage.AutogrowPolicyStateSuccess,
			},
			existingPolicies: map[string]*storage.AutogrowPolicy{
				"existing-policy": storage.NewAutogrowPolicy("existing-policy", "75%", "25%", "500Gi", storage.AutogrowPolicyStateSuccess),
			},
			expectError:   true,
			errorContains: "already exists",
		},
		{
			name: "Add policy in Failed state",
			config: &storage.AutogrowPolicyConfig{
				Name:          "failed-policy",
				UsedThreshold: "90%",
				GrowthAmount:  "10%",
				MaxSize:       "2000Gi",
				State:         storage.AutogrowPolicyStateFailed,
			},
			existingPolicies: map[string]*storage.AutogrowPolicy{},
			expectError:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o.autogrowPolicies = tt.existingPolicies

			result, err := o.AddAutogrowPolicy(ctx(), tt.config)

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorContains != "" {
					assert.Contains(t, err.Error(), tt.errorContains)
				}
				assert.Nil(t, result)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, result)
				assert.Equal(t, tt.config.Name, result.Name)
				assert.Contains(t, o.autogrowPolicies, tt.config.Name)
			}
		})
	}
}

func TestAddAutogrowPolicy_BootstrapError(t *testing.T) {
	o := &TridentOrchestrator{
		bootstrapError: fmt.Errorf("bootstrap error"),
	}

	config := &storage.AutogrowPolicyConfig{
		Name:          "test-policy",
		UsedThreshold: "80%",
	}

	result, err := o.AddAutogrowPolicy(ctx(), config)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Equal(t, o.bootstrapError, err)
}

func TestUpdateAutogrowPolicy(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		volumes:          make(map[string]*storage.Volume),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	tests := []struct {
		name          string
		config        *storage.AutogrowPolicyConfig
		setupPolicy   *storage.AutogrowPolicy
		expectError   bool
		errorContains string
	}{
		{
			name: "Update existing policy",
			config: &storage.AutogrowPolicyConfig{
				Name:          "test-policy",
				UsedThreshold: "85%",
				GrowthAmount:  "15%",
				MaxSize:       "2000Gi",
				State:         storage.AutogrowPolicyStateSuccess,
			},
			setupPolicy: storage.NewAutogrowPolicy("test-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess),
			expectError: false,
		},
		{
			name: "Update non-existent policy",
			config: &storage.AutogrowPolicyConfig{
				Name:          "nonexistent",
				UsedThreshold: "80%",
				GrowthAmount:  "20%",
				MaxSize:       "1000Gi",
				State:         storage.AutogrowPolicyStateSuccess,
			},
			setupPolicy:   nil,
			expectError:   true,
			errorContains: "not found",
		},
		{
			name: "Update policy state from Success to Failed",
			config: &storage.AutogrowPolicyConfig{
				Name:          "state-change-policy",
				UsedThreshold: "80%",
				GrowthAmount:  "20%",
				MaxSize:       "1000Gi",
				State:         storage.AutogrowPolicyStateFailed,
			},
			setupPolicy: storage.NewAutogrowPolicy("state-change-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess),
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o.autogrowPolicies = make(map[string]*storage.AutogrowPolicy)
			if tt.setupPolicy != nil {
				o.autogrowPolicies[tt.setupPolicy.Name()] = tt.setupPolicy
			}

			result, err := o.UpdateAutogrowPolicy(ctx(), tt.config)

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorContains != "" {
					assert.Contains(t, err.Error(), tt.errorContains)
				}
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, result)
				assert.Equal(t, tt.config.UsedThreshold, result.UsedThreshold)
			}
		})
	}
}

func TestDeleteAutogrowPolicy(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	tests := []struct {
		name                 string
		policyName           string
		setupPolicy          *storage.AutogrowPolicy
		addVolumes           []string
		expectError          bool
		errorContains        string
		expectPolicyDeleted  bool
		expectPolicyInMemory bool
		expectedPolicyState  string
		expectedVolumeCount  int
	}{
		{
			name:                 "Delete policy with no volumes (hard delete)",
			policyName:           "empty-policy",
			setupPolicy:          storage.NewAutogrowPolicy("empty-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess),
			addVolumes:           []string{},
			expectError:          false,
			expectPolicyDeleted:  true,
			expectPolicyInMemory: false,
		},
		{
			name:                 "Delete policy with volumes (soft delete)",
			policyName:           "in-use-policy",
			setupPolicy:          storage.NewAutogrowPolicy("in-use-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess),
			addVolumes:           []string{"vol1", "vol2"},
			expectError:          false,
			expectPolicyDeleted:  false,
			expectPolicyInMemory: true,
			expectedPolicyState:  string(storage.AutogrowPolicyStateDeleting),
			expectedVolumeCount:  2,
		},
		{
			name:          "Delete non-existent policy",
			policyName:    "nonexistent",
			setupPolicy:   nil,
			addVolumes:    []string{},
			expectError:   true,
			errorContains: "not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o.autogrowPolicies = make(map[string]*storage.AutogrowPolicy)
			if tt.setupPolicy != nil {
				o.autogrowPolicies[tt.setupPolicy.Name()] = tt.setupPolicy
				for _, vol := range tt.addVolumes {
					tt.setupPolicy.AddVolume(vol)
				}
			}

			err := o.DeleteAutogrowPolicy(ctx(), tt.policyName)

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorContains != "" {
					assert.Contains(t, err.Error(), tt.errorContains)
				}
			} else {
				assert.NoError(t, err)
			}

			// Check policy state in memory
			if tt.expectPolicyInMemory {
				assert.Contains(t, o.autogrowPolicies, tt.policyName)
				policy := o.autogrowPolicies[tt.policyName]
				assert.Equal(t, tt.expectedPolicyState, string(policy.State()))
				assert.Equal(t, tt.expectedVolumeCount, len(policy.GetVolumes()))
			} else if tt.expectPolicyDeleted {
				assert.NotContains(t, o.autogrowPolicies, tt.policyName)
			}
		})
	}
}

// TestDeleteAutogrowPolicy_SoftDeleteWithSingleVolume tests soft delete behavior with one volume
func TestDeleteAutogrowPolicy_SoftDeleteWithSingleVolume(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	// Setup policy with one volume
	policy := storage.NewAutogrowPolicy("soft-delete-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess)
	policy.AddVolume("vol1")
	o.autogrowPolicies["soft-delete-policy"] = policy

	// Delete should succeed and set state to Deleting
	err := o.DeleteAutogrowPolicy(ctx(), "soft-delete-policy")
	assert.NoError(t, err)

	// Policy should still exist in memory
	assert.Contains(t, o.autogrowPolicies, "soft-delete-policy")
	retrievedPolicy := o.autogrowPolicies["soft-delete-policy"]
	assert.Equal(t, storage.AutogrowPolicyStateDeleting, retrievedPolicy.State())
	assert.Equal(t, 1, len(retrievedPolicy.GetVolumes()))

	// Verify GetAutogrowPolicy returns the soft-deleted policy
	externalPolicy, err := o.GetAutogrowPolicy(ctx(), "soft-delete-policy")
	assert.NoError(t, err)
	assert.Equal(t, storage.AutogrowPolicyStateDeleting, externalPolicy.State)
	assert.Equal(t, 1, externalPolicy.VolumeCount)
}

// TestDeleteAutogrowPolicy_SoftDeleteWithMultipleVolumes tests soft delete with multiple volumes
func TestDeleteAutogrowPolicy_SoftDeleteWithMultipleVolumes(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	// Setup policy with multiple volumes
	policy := storage.NewAutogrowPolicy("multi-vol-policy", "85%", "15%", "2000Gi", storage.AutogrowPolicyStateSuccess)
	policy.AddVolume("vol1")
	policy.AddVolume("vol2")
	policy.AddVolume("vol3")
	o.autogrowPolicies["multi-vol-policy"] = policy

	// Delete should succeed and set state to Deleting
	err := o.DeleteAutogrowPolicy(ctx(), "multi-vol-policy")
	assert.NoError(t, err)

	// Policy should still exist with all volumes
	assert.Contains(t, o.autogrowPolicies, "multi-vol-policy")
	retrievedPolicy := o.autogrowPolicies["multi-vol-policy"]
	assert.Equal(t, storage.AutogrowPolicyStateDeleting, retrievedPolicy.State())
	assert.Equal(t, 3, len(retrievedPolicy.GetVolumes()))
	assert.Contains(t, retrievedPolicy.GetVolumes(), "vol1")
	assert.Contains(t, retrievedPolicy.GetVolumes(), "vol2")
	assert.Contains(t, retrievedPolicy.GetVolumes(), "vol3")
}

// TestDeleteAutogrowPolicy_AlreadySoftDeleted tests deleting an already soft-deleted policy
func TestDeleteAutogrowPolicy_AlreadySoftDeleted(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	// Setup policy already in Deleting state with volumes
	policy := storage.NewAutogrowPolicy("already-deleting", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateDeleting)
	policy.AddVolume("vol1")
	o.autogrowPolicies["already-deleting"] = policy

	// Delete should succeed again (idempotent)
	err := o.DeleteAutogrowPolicy(ctx(), "already-deleting")
	assert.NoError(t, err)

	// Policy should still exist in Deleting state
	assert.Contains(t, o.autogrowPolicies, "already-deleting")
	retrievedPolicy := o.autogrowPolicies["already-deleting"]
	assert.Equal(t, storage.AutogrowPolicyStateDeleting, retrievedPolicy.State())
}

// TestDeleteAutogrowPolicy_HardDeleteAfterNoVolumes tests that policy is hard deleted when no volumes
func TestDeleteAutogrowPolicy_HardDeleteAfterNoVolumes(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	// Setup policy in Deleting state but with no volumes (edge case)
	policy := storage.NewAutogrowPolicy("no-volumes-deleting", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateDeleting)
	o.autogrowPolicies["no-volumes-deleting"] = policy

	// Delete should hard delete since no volumes
	err := o.DeleteAutogrowPolicy(ctx(), "no-volumes-deleting")
	assert.NoError(t, err)

	// Policy should be removed from memory
	assert.NotContains(t, o.autogrowPolicies, "no-volumes-deleting")
}

func TestGetAutogrowPolicy(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	policy := storage.NewAutogrowPolicy("test-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess)
	o.autogrowPolicies["test-policy"] = policy

	tests := []struct {
		name        string
		policyName  string
		expectError bool
	}{
		{
			name:        "Get existing policy",
			policyName:  "test-policy",
			expectError: false,
		},
		{
			name:        "Get non-existent policy",
			policyName:  "nonexistent",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := o.GetAutogrowPolicy(ctx(), tt.policyName)

			if tt.expectError {
				assert.Error(t, err)
				assert.Nil(t, result)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, result)
				assert.Equal(t, tt.policyName, result.Name)
			}
		})
	}
}

func TestListAutogrowPolicies(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	tests := []struct {
		name          string
		setupPolicies map[string]*storage.AutogrowPolicy
		expectedCount int
	}{
		{
			name: "List multiple policies",
			setupPolicies: map[string]*storage.AutogrowPolicy{
				"policy1": storage.NewAutogrowPolicy("policy1", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess),
				"policy2": storage.NewAutogrowPolicy("policy2", "90%", "10%", "2000Gi", storage.AutogrowPolicyStateSuccess),
				"policy3": storage.NewAutogrowPolicy("policy3", "85%", "15%", "", storage.AutogrowPolicyStateFailed),
			},
			expectedCount: 3,
		},
		{
			name:          "List empty policies",
			setupPolicies: map[string]*storage.AutogrowPolicy{},
			expectedCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o.autogrowPolicies = tt.setupPolicies

			result, err := o.ListAutogrowPolicies(ctx())

			assert.NoError(t, err)
			assert.Len(t, result, tt.expectedCount)
		})
	}
}

func TestResolveEffectiveAutogrowPolicy(t *testing.T) {
	o := &TridentOrchestrator{
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		storageClasses:   make(map[string]*storageclass.StorageClass),
		mutex:            &sync.Mutex{},
	}

	// Setup test data
	policy := storage.NewAutogrowPolicy("gold-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess)
	o.autogrowPolicies["gold-policy"] = policy

	failedPolicy := storage.NewAutogrowPolicy("failed-policy", "90%", "10%", "2000Gi", storage.AutogrowPolicyStateFailed)
	o.autogrowPolicies["failed-policy"] = failedPolicy

	scConfig := &storageclass.Config{
		Name:           "test-sc",
		AutogrowPolicy: "gold-policy",
	}
	sc := storageclass.New(scConfig)
	o.storageClasses["test-sc"] = sc

	tests := []struct {
		name               string
		volumeConfig       *storage.VolumeConfig
		expectedPolicyName string
		expectedReason     models.AutogrowPolicyReason
		expectError        bool
	}{
		{
			name: "Volume-level autogrow policy takes priority",
			volumeConfig: &storage.VolumeConfig{
				Name:                    "vol1",
				StorageClass:            "test-sc",
				RequestedAutogrowPolicy: "gold-policy",
			},
			expectedPolicyName: "gold-policy",
			expectedReason:     models.AutogrowPolicyReasonActive,
			expectError:        false,
		},
		{
			name: "Volume-level none disables autogrow",
			volumeConfig: &storage.VolumeConfig{
				Name:                    "vol2",
				StorageClass:            "test-sc",
				RequestedAutogrowPolicy: "none",
			},
			expectedPolicyName: "",
			expectedReason:     models.AutogrowPolicyReasonDisabled,
			expectError:        false,
		},
		{
			name: "StorageClass used when volume-level empty",
			volumeConfig: &storage.VolumeConfig{
				Name:                    "vol3",
				StorageClass:            "test-sc",
				RequestedAutogrowPolicy: "",
			},
			expectedPolicyName: "gold-policy",
			expectedReason:     models.AutogrowPolicyReasonActive,
			expectError:        false,
		},
		{
			name: "No policy configured",
			volumeConfig: &storage.VolumeConfig{
				Name:                    "vol4",
				StorageClass:            "",
				RequestedAutogrowPolicy: "",
			},
			expectedPolicyName: "",
			expectedReason:     models.AutogrowPolicyReasonNotConfigured,
			expectError:        false,
		},
		{
			name: "Policy not found",
			volumeConfig: &storage.VolumeConfig{
				Name:                    "vol5",
				StorageClass:            "",
				RequestedAutogrowPolicy: "nonexistent-policy",
			},
			expectedPolicyName: "",
			expectedReason:     models.AutogrowPolicyReasonNotFound,
			expectError:        true,
		},
		{
			name: "Policy not usable (Failed state)",
			volumeConfig: &storage.VolumeConfig{
				Name:                    "vol6",
				StorageClass:            "",
				RequestedAutogrowPolicy: "failed-policy",
			},
			expectedPolicyName: "",
			expectedReason:     models.AutogrowPolicyReasonUnusable,
			expectError:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := o.resolveEffectiveAutogrowPolicy(ctx(), tt.volumeConfig)

			assert.Equal(t, tt.expectedPolicyName, result.PolicyName)
			assert.Equal(t, tt.expectedReason, result.Reason)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestUpdateVolumeAutogrowPolicy(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	o := &TridentOrchestrator{
		storeClient:        mockStoreClient,
		backends:           make(map[string]storage.Backend),
		autogrowPolicies:   make(map[string]*storage.AutogrowPolicy),
		storageClasses:     make(map[string]*storageclass.StorageClass),
		volumes:            make(map[string]*storage.Volume),
		volumePublications: cache.NewVolumePublicationCache(),
		nodes:              *cache.NewNodeCache(),
		mutex:              &sync.Mutex{},
		bootstrapped:       true,
		bootstrapError:     nil,
	}

	// Setup test data
	goldPolicy := storage.NewAutogrowPolicy("gold-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess)
	silverPolicy := storage.NewAutogrowPolicy("silver-policy", "90%", "10%", "2000Gi", storage.AutogrowPolicyStateSuccess)
	o.autogrowPolicies["gold-policy"] = goldPolicy
	o.autogrowPolicies["silver-policy"] = silverPolicy

	volumeConfig := &storage.VolumeConfig{
		Name:                    "test-volume",
		Size:                    "100Gi",
		StorageClass:            "test-sc",
		RequestedAutogrowPolicy: "gold-policy",
	}
	volume := storage.NewVolume(volumeConfig, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	volume.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "gold-policy",
		Reason:     models.AutogrowPolicyReasonActive,
	}
	o.volumes["test-volume"] = volume
	goldPolicy.AddVolume("test-volume")

	tests := []struct {
		name              string
		volumeName        string
		newAnnotation     string
		expectError       bool
		expectedNewPolicy string
	}{
		{
			name:              "Change from gold to silver",
			volumeName:        "test-volume",
			newAnnotation:     "silver-policy",
			expectError:       false,
			expectedNewPolicy: "silver-policy",
		},
		{
			name:              "Change to none",
			volumeName:        "test-volume",
			newAnnotation:     "none",
			expectError:       false,
			expectedNewPolicy: "",
		},
		{
			name:              "Change to nonexistent policy",
			volumeName:        "test-volume",
			newAnnotation:     "nonexistent",
			expectError:       true,
			expectedNewPolicy: "",
		},
		{
			name:          "Volume not found",
			volumeName:    "nonexistent-volume",
			newAnnotation: "gold-policy",
			expectError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset state
			volume.Config.RequestedAutogrowPolicy = "gold-policy"
			volume.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
				PolicyName: "gold-policy",
				Reason:     models.AutogrowPolicyReasonActive,
			}
			goldPolicy.ClearVolumes()
			silverPolicy.ClearVolumes()
			goldPolicy.AddVolume("test-volume")

			// Mock store client
			if tt.volumeName == "test-volume" {
				mockStoreClient.EXPECT().
					UpdateVolume(gomock.Any(), gomock.Any()).
					Return(nil).
					Times(1)
			}

			err := o.UpdateVolumeAutogrowPolicy(ctx(), tt.volumeName, tt.newAnnotation)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				if tt.volumeName == "test-volume" {
					assert.Equal(t, tt.expectedNewPolicy, volume.EffectiveAGPolicy.PolicyName)
				}
			}
		})
	}
}

func TestAssociateVolumeWithAutogrowPolicyInternal(t *testing.T) {
	o := &TridentOrchestrator{
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		mutex:            &sync.Mutex{},
	}

	policy := storage.NewAutogrowPolicy("test-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess)
	o.autogrowPolicies["test-policy"] = policy

	tests := []struct {
		name        string
		volumeName  string
		policyName  string
		expectAssoc bool
	}{
		{
			name:        "Associate volume with policy",
			volumeName:  "vol1",
			policyName:  "test-policy",
			expectAssoc: true,
		},
		{
			name:        "Empty policy name - no association",
			volumeName:  "vol2",
			policyName:  "",
			expectAssoc: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy.ClearVolumes()

			o.associateVolumeWithAutogrowPolicyInternal(ctx(), tt.volumeName, tt.policyName)

			if tt.expectAssoc {
				assert.True(t, policy.HasVolume(tt.volumeName))
			} else {
				assert.False(t, policy.HasVolume(tt.volumeName))
			}
		})
	}
}

func TestAssociateVolumeWithAutogrowPolicyInternal_PolicyNotFound(t *testing.T) {
	o := &TridentOrchestrator{
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		mutex:            &sync.Mutex{},
	}

	// No policy exists, should handle gracefully (not panic)
	o.associateVolumeWithAutogrowPolicyInternal(ctx(), "vol1", "nonexistent-policy")

	// Should not panic - graceful degradation
	assert.Len(t, o.autogrowPolicies, 0)
}

func TestDisassociateVolumeFromAutogrowPolicyInternal(t *testing.T) {
	o := &TridentOrchestrator{
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		mutex:            &sync.Mutex{},
	}

	policy := storage.NewAutogrowPolicy("test-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess)
	policy.AddVolume("vol1")
	o.autogrowPolicies["test-policy"] = policy

	tests := []struct {
		name           string
		volumeName     string
		policyName     string
		expectDisassoc bool
	}{
		{
			name:           "Disassociate volume from policy",
			volumeName:     "vol1",
			policyName:     "test-policy",
			expectDisassoc: true,
		},
		{
			name:           "Empty policy name - no operation",
			volumeName:     "vol2",
			policyName:     "",
			expectDisassoc: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initialCount := policy.VolumeCount()

			o.disassociateVolumeFromAutogrowPolicyInternal(ctx(), tt.volumeName, tt.policyName)

			if tt.expectDisassoc {
				assert.False(t, policy.HasVolume(tt.volumeName))
				assert.Less(t, policy.VolumeCount(), initialCount)
			}
		})
	}
}

func TestUpdateStorageClassAutogrowPolicyInternal(t *testing.T) {
	o := &TridentOrchestrator{
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		storageClasses:   make(map[string]*storageclass.StorageClass),
		volumes:          make(map[string]*storage.Volume),
		mutex:            &sync.Mutex{},
	}

	// Setup policies
	goldPolicy := storage.NewAutogrowPolicy("gold-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess)
	silverPolicy := storage.NewAutogrowPolicy("silver-policy", "90%", "10%", "2000Gi", storage.AutogrowPolicyStateSuccess)
	failedPolicy := storage.NewAutogrowPolicy("failed-policy", "70%", "30%", "500Gi", storage.AutogrowPolicyStateFailed)
	o.autogrowPolicies["gold-policy"] = goldPolicy
	o.autogrowPolicies["silver-policy"] = silverPolicy
	o.autogrowPolicies["failed-policy"] = failedPolicy

	// Setup storage class
	scConfig := &storageclass.Config{
		Name:           "test-sc",
		AutogrowPolicy: "gold-policy",
	}
	sc := storageclass.New(scConfig)
	o.storageClasses["test-sc"] = sc

	// Setup volumes
	vol1Config := &storage.VolumeConfig{
		Name:                    "vol1",
		Size:                    "100Gi",
		StorageClass:            "test-sc",
		RequestedAutogrowPolicy: "", // Uses StorageClass
	}
	vol1 := storage.NewVolume(vol1Config, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol1.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "gold-policy",
		Reason:     models.AutogrowPolicyReasonActive,
	}
	o.volumes["vol1"] = vol1
	goldPolicy.AddVolume("vol1")

	// Vol2 has volume-level autogrow policy - should NOT be affected by SC change
	vol2Config := &storage.VolumeConfig{
		Name:                    "vol2",
		Size:                    "200Gi",
		StorageClass:            "test-sc",
		RequestedAutogrowPolicy: "silver-policy", // Volume-level autogrow policy
	}
	vol2 := storage.NewVolume(vol2Config, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol2.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "silver-policy",
		Reason:     models.AutogrowPolicyReasonActive,
	}
	o.volumes["vol2"] = vol2
	silverPolicy.AddVolume("vol2")

	// Vol3 uses different SC - should NOT be affected
	vol3Config := &storage.VolumeConfig{
		Name:                    "vol3",
		Size:                    "300Gi",
		StorageClass:            "other-sc",
		RequestedAutogrowPolicy: "",
	}
	vol3 := storage.NewVolume(vol3Config, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol3.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "",
		Reason:     models.AutogrowPolicyReasonNotConfigured,
	}
	o.volumes["vol3"] = vol3

	tests := []struct {
		name                  string
		scName                string
		newAGPolicyAnnotation string
		expectedVol1Policy    string
		expectedVol2Policy    string
		expectedVol3Policy    string
		vol1ShouldBeInGold    bool
		vol1ShouldBeInSilver  bool
		vol2ShouldBeInSilver  bool
		setupSCParameter      string
	}{
		{
			name:                  "Change StorageClass from gold to silver",
			scName:                "test-sc",
			newAGPolicyAnnotation: "silver-policy",
			setupSCParameter:      "silver-policy",
			expectedVol1Policy:    "silver-policy",
			expectedVol2Policy:    "silver-policy", // unchanged (has volume-level autogrow policy)
			expectedVol3Policy:    "",              // unchanged (different SC)
			vol1ShouldBeInGold:    false,
			vol1ShouldBeInSilver:  true,
			vol2ShouldBeInSilver:  true,
		},
		{
			name:                  "Change StorageClass to none",
			scName:                "test-sc",
			newAGPolicyAnnotation: "none",
			setupSCParameter:      "none",
			expectedVol1Policy:    "",
			expectedVol2Policy:    "silver-policy", // unchanged (has volume-level autogrow policy)
			expectedVol3Policy:    "",
			vol1ShouldBeInGold:    false,
			vol1ShouldBeInSilver:  false,
			vol2ShouldBeInSilver:  true,
		},
		{
			name:                  "Change StorageClass to nonexistent policy",
			scName:                "test-sc",
			newAGPolicyAnnotation: "nonexistent-policy",
			setupSCParameter:      "nonexistent-policy",
			expectedVol1Policy:    "",
			expectedVol2Policy:    "silver-policy",
			expectedVol3Policy:    "",
			vol1ShouldBeInGold:    false,
			vol1ShouldBeInSilver:  false,
			vol2ShouldBeInSilver:  true,
		},
		{
			name:                  "Change StorageClass to failed policy",
			scName:                "test-sc",
			newAGPolicyAnnotation: "failed-policy",
			setupSCParameter:      "failed-policy",
			expectedVol1Policy:    "",
			expectedVol2Policy:    "silver-policy",
			expectedVol3Policy:    "",
			vol1ShouldBeInGold:    false,
			vol1ShouldBeInSilver:  false,
			vol2ShouldBeInSilver:  true,
		},
		{
			name:                  "No change - same policy",
			scName:                "test-sc",
			newAGPolicyAnnotation: "gold-policy",
			setupSCParameter:      "gold-policy",
			expectedVol1Policy:    "gold-policy",
			expectedVol2Policy:    "silver-policy",
			expectedVol3Policy:    "",
			vol1ShouldBeInGold:    true,
			vol1ShouldBeInSilver:  false,
			vol2ShouldBeInSilver:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset state
			vol1.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
				PolicyName: "gold-policy",
				Reason:     models.AutogrowPolicyReasonActive,
			}
			vol2.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
				PolicyName: "silver-policy",
				Reason:     models.AutogrowPolicyReasonActive,
			}
			vol3.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
				PolicyName: "",
				Reason:     models.AutogrowPolicyReasonNotConfigured,
			}
			goldPolicy.ClearVolumes()
			silverPolicy.ClearVolumes()
			goldPolicy.AddVolume("vol1")
			silverPolicy.AddVolume("vol2")

			// Update StorageClass by recreating the storage class
			scConfig.AutogrowPolicy = tt.setupSCParameter
			sc = storageclass.New(scConfig)
			o.storageClasses["test-sc"] = sc

			// Call the function
			err := o.upsertStorageClassAutogrowPolicyInternal(ctx(), tt.scName)

			// For nonexistent and failed policies, we expect an error
			if tt.newAGPolicyAnnotation == "nonexistent-policy" {
				assert.Error(t, err)
				assert.True(t, errors.IsAutogrowPolicyNotFoundError(err))
			} else if tt.newAGPolicyAnnotation == "failed-policy" {
				assert.Error(t, err)
				assert.True(t, errors.IsAutogrowPolicyNotUsableError(err))
			}

			// Verify volume effective policies
			assert.Equal(t, tt.expectedVol1Policy, vol1.EffectiveAGPolicy.PolicyName, "vol1 policy mismatch")
			assert.Equal(t, tt.expectedVol2Policy, vol2.EffectiveAGPolicy.PolicyName, "vol2 policy mismatch")
			assert.Equal(t, tt.expectedVol3Policy, vol3.EffectiveAGPolicy.PolicyName, "vol3 policy mismatch")

			// Verify associations
			assert.Equal(t, tt.vol1ShouldBeInGold, goldPolicy.HasVolume("vol1"), "vol1 gold association mismatch")
			assert.Equal(t, tt.vol1ShouldBeInSilver, silverPolicy.HasVolume("vol1"), "vol1 silver association mismatch")
			assert.Equal(t, tt.vol2ShouldBeInSilver, silverPolicy.HasVolume("vol2"), "vol2 silver association mismatch")
		})
	}
}

func TestReevaluateVolumesForPolicy(t *testing.T) {
	o := &TridentOrchestrator{
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		storageClasses:   make(map[string]*storageclass.StorageClass),
		volumes:          make(map[string]*storage.Volume),
		mutex:            &sync.Mutex{},
	}

	// Setup policies
	goldPolicy := storage.NewAutogrowPolicy("gold-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess)
	silverPolicy := storage.NewAutogrowPolicy("silver-policy", "90%", "10%", "2000Gi", storage.AutogrowPolicyStateSuccess)
	o.autogrowPolicies["gold-policy"] = goldPolicy
	o.autogrowPolicies["silver-policy"] = silverPolicy

	// Setup storage class with gold-policy
	scConfig := &storageclass.Config{
		Name:           "test-sc",
		AutogrowPolicy: "gold-policy",
	}
	sc := storageclass.New(scConfig)
	o.storageClasses["test-sc"] = sc

	// Vol1: Uses gold-policy via volume-level autogrow policy, currently has no policy (was unusable)
	vol1Config := &storage.VolumeConfig{
		Name:                    "vol1",
		Size:                    "100Gi",
		StorageClass:            "test-sc",
		RequestedAutogrowPolicy: "gold-policy",
	}
	vol1 := storage.NewVolume(vol1Config, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol1.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "",
		Reason:     models.AutogrowPolicyReasonUnusable,
	}
	o.volumes["vol1"] = vol1

	// Vol2: Uses gold-policy via SC, currently has no policy
	vol2Config := &storage.VolumeConfig{
		Name:                    "vol2",
		Size:                    "200Gi",
		StorageClass:            "test-sc",
		RequestedAutogrowPolicy: "", // Uses SC
	}
	vol2 := storage.NewVolume(vol2Config, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol2.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "",
		Reason:     models.AutogrowPolicyReasonUnusable,
	}
	o.volumes["vol2"] = vol2

	// Vol3: Explicitly uses silver-policy - should NOT change to gold
	vol3Config := &storage.VolumeConfig{
		Name:                    "vol3",
		Size:                    "300Gi",
		StorageClass:            "test-sc",
		RequestedAutogrowPolicy: "silver-policy",
	}
	vol3 := storage.NewVolume(vol3Config, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol3.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "silver-policy",
		Reason:     models.AutogrowPolicyReasonActive,
	}
	o.volumes["vol3"] = vol3
	silverPolicy.AddVolume("vol3")

	// Vol4: Explicitly disabled with "none" - should NOT get gold policy
	vol4Config := &storage.VolumeConfig{
		Name:                    "vol4",
		Size:                    "400Gi",
		StorageClass:            "test-sc",
		RequestedAutogrowPolicy: "none",
	}
	vol4 := storage.NewVolume(vol4Config, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol4.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "",
		Reason:     models.AutogrowPolicyReasonDisabled,
	}
	o.volumes["vol4"] = vol4

	// Vol5: Already using gold-policy - should remain unchanged
	vol5Config := &storage.VolumeConfig{
		Name:                    "vol5",
		Size:                    "500Gi",
		StorageClass:            "test-sc",
		RequestedAutogrowPolicy: "gold-policy",
	}
	vol5 := storage.NewVolume(vol5Config, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol5.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "gold-policy",
		Reason:     models.AutogrowPolicyReasonActive,
	}
	o.volumes["vol5"] = vol5
	goldPolicy.AddVolume("vol5")

	// Vol6: Uses different policy via volume-level autogrow policy (case insensitive check)
	vol6Config := &storage.VolumeConfig{
		Name:                    "vol6",
		Size:                    "600Gi",
		StorageClass:            "test-sc",
		RequestedAutogrowPolicy: "GOLD-POLICY", // Different case
	}
	vol6 := storage.NewVolume(vol6Config, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol6.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "",
		Reason:     models.AutogrowPolicyReasonUnusable,
	}
	o.volumes["vol6"] = vol6

	tests := []struct {
		name                        string
		policyName                  string
		expectedVol1InGold          bool
		expectedVol2InGold          bool
		expectedVol3InSilver        bool
		expectedVol4InGold          bool
		expectedVol5InGold          bool
		expectedVol6InGold          bool
		expectedVol1EffectivePolicy string
		expectedVol2EffectivePolicy string
		expectedVol3EffectivePolicy string
		expectedVol4EffectivePolicy string
		expectedVol5EffectivePolicy string
		expectedVol6EffectivePolicy string
	}{
		{
			name:                        "Reevaluate for gold-policy",
			policyName:                  "gold-policy",
			expectedVol1InGold:          true,
			expectedVol2InGold:          true,
			expectedVol3InSilver:        true, // stays in silver
			expectedVol4InGold:          false,
			expectedVol5InGold:          true,
			expectedVol6InGold:          true, // case-insensitive match
			expectedVol1EffectivePolicy: "gold-policy",
			expectedVol2EffectivePolicy: "gold-policy",
			expectedVol3EffectivePolicy: "silver-policy",
			expectedVol4EffectivePolicy: "",
			expectedVol5EffectivePolicy: "gold-policy",
			expectedVol6EffectivePolicy: "gold-policy",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Call the function
			o.reevaluateVolumesForPolicy(ctx(), tt.policyName)

			// Verify associations
			assert.Equal(t, tt.expectedVol1InGold, goldPolicy.HasVolume("vol1"), "vol1 gold association")
			assert.Equal(t, tt.expectedVol2InGold, goldPolicy.HasVolume("vol2"), "vol2 gold association")
			assert.Equal(t, tt.expectedVol3InSilver, silverPolicy.HasVolume("vol3"), "vol3 silver association")
			assert.Equal(t, tt.expectedVol4InGold, goldPolicy.HasVolume("vol4"), "vol4 gold association")
			assert.Equal(t, tt.expectedVol5InGold, goldPolicy.HasVolume("vol5"), "vol5 gold association")
			assert.Equal(t, tt.expectedVol6InGold, goldPolicy.HasVolume("vol6"), "vol6 gold association")

			// Verify effective policies
			assert.Equal(t, tt.expectedVol1EffectivePolicy, vol1.EffectiveAGPolicy.PolicyName, "vol1 effective policy")
			assert.Equal(t, tt.expectedVol2EffectivePolicy, vol2.EffectiveAGPolicy.PolicyName, "vol2 effective policy")
			assert.Equal(t, tt.expectedVol3EffectivePolicy, vol3.EffectiveAGPolicy.PolicyName, "vol3 effective policy")
			assert.Equal(t, tt.expectedVol4EffectivePolicy, vol4.EffectiveAGPolicy.PolicyName, "vol4 effective policy")
			assert.Equal(t, tt.expectedVol5EffectivePolicy, vol5.EffectiveAGPolicy.PolicyName, "vol5 effective policy")
			assert.Equal(t, tt.expectedVol6EffectivePolicy, vol6.EffectiveAGPolicy.PolicyName, "vol6 effective policy")
		})
	}
}

func TestInvalidateVolumesForPolicy(t *testing.T) {
	o := &TridentOrchestrator{
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		volumes:          make(map[string]*storage.Volume),
		mutex:            &sync.Mutex{},
	}

	// Setup policy
	goldPolicy := storage.NewAutogrowPolicy("gold-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess)
	o.autogrowPolicies["gold-policy"] = goldPolicy

	// Setup volumes
	vol1Config := &storage.VolumeConfig{
		Name: "vol1",
		Size: "100Gi",
	}
	vol1 := storage.NewVolume(vol1Config, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol1.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "gold-policy",
		Reason:     models.AutogrowPolicyReasonActive,
	}
	o.volumes["vol1"] = vol1
	goldPolicy.AddVolume("vol1")

	vol2Config := &storage.VolumeConfig{
		Name: "vol2",
		Size: "200Gi",
	}
	vol2 := storage.NewVolume(vol2Config, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol2.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "gold-policy",
		Reason:     models.AutogrowPolicyReasonActive,
	}
	o.volumes["vol2"] = vol2
	goldPolicy.AddVolume("vol2")

	vol3Config := &storage.VolumeConfig{
		Name: "vol3",
		Size: "300Gi",
	}
	vol3 := storage.NewVolume(vol3Config, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol3.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "gold-policy",
		Reason:     models.AutogrowPolicyReasonActive,
	}
	o.volumes["vol3"] = vol3
	goldPolicy.AddVolume("vol3")

	tests := []struct {
		name                  string
		policyName            string
		associatedVolumes     []string
		volumesInOrchestrator []string
	}{
		{
			name:                  "Invalidate all volumes",
			policyName:            "gold-policy",
			associatedVolumes:     []string{"vol1", "vol2", "vol3"},
			volumesInOrchestrator: []string{"vol1", "vol2", "vol3"},
		},
		{
			name:                  "Invalidate with some volumes missing from orchestrator",
			policyName:            "gold-policy",
			associatedVolumes:     []string{"vol1", "vol2", "nonexistent-vol"},
			volumesInOrchestrator: []string{"vol1", "vol2"},
		},
		{
			name:                  "Invalidate with empty volume list",
			policyName:            "gold-policy",
			associatedVolumes:     []string{},
			volumesInOrchestrator: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset state
			vol1.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
				PolicyName: "gold-policy",
				Reason:     models.AutogrowPolicyReasonActive,
			}
			vol2.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
				PolicyName: "gold-policy",
				Reason:     models.AutogrowPolicyReasonActive,
			}
			vol3.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
				PolicyName: "gold-policy",
				Reason:     models.AutogrowPolicyReasonActive,
			}
			goldPolicy.ClearVolumes()
			for _, vol := range tt.associatedVolumes {
				goldPolicy.AddVolume(vol)
			}

			// Call the function
			o.invalidateVolumesForPolicy(ctx(), tt.policyName, tt.associatedVolumes)

			// Verify all volumes in orchestrator are invalidated
			for _, volName := range tt.volumesInOrchestrator {
				vol := o.volumes[volName]
				assert.Equal(t, "", vol.EffectiveAGPolicy.PolicyName, "%s should have empty policy", volName)
				assert.Equal(t, models.AutogrowPolicyReasonUnusable, vol.EffectiveAGPolicy.Reason, "%s should have Unusable reason", volName)
				assert.False(t, goldPolicy.HasVolume(volName), "%s should not be in gold policy", volName)
			}
		})
	}
}

func TestAddAutogrowPolicy_WithVolumeReevaluation(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockBackend := mockstorage.NewMockBackend(mockCtrl)
	mockBackend.EXPECT().GetDriverName().Return("fake").AnyTimes()
	mockBackend.EXPECT().BackendUUID().Return("test-backend-uuid").AnyTimes()
	mockBackend.EXPECT().State().Return(storage.Online).AnyTimes()
	mockBackend.EXPECT().Name().Return("fake-backend").AnyTimes()

	o := &TridentOrchestrator{
		backends:         map[string]storage.Backend{"test-backend-uuid": mockBackend},
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		storageClasses:   make(map[string]*storageclass.StorageClass),
		volumes:          make(map[string]*storage.Volume),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	// Setup storage class
	scConfig := &storageclass.Config{
		Name:           "test-sc",
		AutogrowPolicy: "gold-policy",
	}
	sc := storageclass.New(scConfig)
	o.storageClasses["test-sc"] = sc

	// Setup volume that references gold-policy but it doesn't exist yet
	volConfig := &storage.VolumeConfig{
		Name:                    "test-volume",
		Size:                    "100Gi",
		StorageClass:            "test-sc",
		RequestedAutogrowPolicy: "gold-policy",
	}
	vol := storage.NewVolume(volConfig, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "",
		Reason:     models.AutogrowPolicyReasonNotFound,
	}
	o.volumes["test-volume"] = vol

	tests := []struct {
		name                        string
		config                      *storage.AutogrowPolicyConfig
		expectedVolumeAssociated    bool
		expectedEffectivePolicyName string
		expectedEffectiveReason     models.AutogrowPolicyReason
	}{
		{
			name: "Add policy in Success state - volumes re-evaluated and associated",
			config: &storage.AutogrowPolicyConfig{
				Name:          "gold-policy",
				UsedThreshold: "80%",
				GrowthAmount:  "20%",
				MaxSize:       "1000Gi",
				State:         storage.AutogrowPolicyStateSuccess,
			},
			expectedVolumeAssociated:    true,
			expectedEffectivePolicyName: "gold-policy",
			expectedEffectiveReason:     models.AutogrowPolicyReasonActive,
		},
		{
			name: "Add policy in Failed state - volumes re-evaluated but not associated",
			config: &storage.AutogrowPolicyConfig{
				Name:          "failed-policy",
				UsedThreshold: "90%",
				GrowthAmount:  "10%",
				MaxSize:       "2000Gi",
				State:         storage.AutogrowPolicyStateFailed,
			},
			expectedVolumeAssociated:    false,
			expectedEffectivePolicyName: "",
			expectedEffectiveReason:     models.AutogrowPolicyReasonUnusable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Clear policies for fresh test
			o.autogrowPolicies = make(map[string]*storage.AutogrowPolicy)

			// Reset volume state
			vol.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
				PolicyName: "",
				Reason:     models.AutogrowPolicyReasonNotFound,
			}
			vol.Config.RequestedAutogrowPolicy = tt.config.Name

			result, err := o.AddAutogrowPolicy(ctx(), tt.config)

			assert.NoError(t, err)
			assert.NotNil(t, result)
			assert.Equal(t, tt.config.Name, result.Name)
			assert.Contains(t, o.autogrowPolicies, tt.config.Name)

			policy := o.autogrowPolicies[tt.config.Name]
			if tt.expectedVolumeAssociated {
				assert.True(t, policy.HasVolume("test-volume"))
			} else {
				assert.False(t, policy.HasVolume("test-volume"))
			}
			// Always check effective policy state (updated with our changes)
			assert.Equal(t, tt.expectedEffectivePolicyName, vol.EffectiveAGPolicy.PolicyName)
			assert.Equal(t, tt.expectedEffectiveReason, vol.EffectiveAGPolicy.Reason)
		})
	}
}

func TestUpdateAutogrowPolicy_StateTransitions(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		storageClasses:   make(map[string]*storageclass.StorageClass),
		volumes:          make(map[string]*storage.Volume),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	// Setup storage class
	scConfig := &storageclass.Config{
		Name:           "test-sc",
		AutogrowPolicy: "test-policy",
	}
	sc := storageclass.New(scConfig)
	o.storageClasses["test-sc"] = sc

	// Setup volume
	volConfig := &storage.VolumeConfig{
		Name:                    "test-volume",
		Size:                    "100Gi",
		StorageClass:            "test-sc",
		RequestedAutogrowPolicy: "",
	}
	vol := storage.NewVolume(volConfig, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "test-policy",
		Reason:     models.AutogrowPolicyReasonActive,
	}
	o.volumes["test-volume"] = vol

	tests := []struct {
		name                        string
		initialState                storage.AutogrowPolicyState
		newState                    storage.AutogrowPolicyState
		initialVolumeAssociated     bool
		expectedVolumeAssociated    bool
		expectedEffectivePolicyName string
		expectedEffectiveReason     models.AutogrowPolicyReason
	}{
		{
			name:                        "Success to Failed - invalidate volumes",
			initialState:                storage.AutogrowPolicyStateSuccess,
			newState:                    storage.AutogrowPolicyStateFailed,
			initialVolumeAssociated:     true,
			expectedVolumeAssociated:    false,
			expectedEffectivePolicyName: "",
			expectedEffectiveReason:     models.AutogrowPolicyReasonUnusable,
		},
		{
			name:                        "Failed to Success - reevaluate volumes",
			initialState:                storage.AutogrowPolicyStateFailed,
			newState:                    storage.AutogrowPolicyStateSuccess,
			initialVolumeAssociated:     false,
			expectedVolumeAssociated:    true,
			expectedEffectivePolicyName: "test-policy",
			expectedEffectiveReason:     models.AutogrowPolicyReasonActive,
		},
		{
			name:                        "Success to Deleting - invalidate volumes",
			initialState:                storage.AutogrowPolicyStateSuccess,
			newState:                    storage.AutogrowPolicyStateDeleting,
			initialVolumeAssociated:     true,
			expectedVolumeAssociated:    false,
			expectedEffectivePolicyName: "",
			expectedEffectiveReason:     models.AutogrowPolicyReasonUnusable,
		},
		{
			name:                        "No state change - no re-evaluation",
			initialState:                storage.AutogrowPolicyStateSuccess,
			newState:                    storage.AutogrowPolicyStateSuccess,
			initialVolumeAssociated:     true,
			expectedVolumeAssociated:    true,
			expectedEffectivePolicyName: "test-policy",
			expectedEffectiveReason:     models.AutogrowPolicyReasonActive,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup initial policy
			policy := storage.NewAutogrowPolicy("test-policy", "80%", "20%", "1000Gi", tt.initialState)
			o.autogrowPolicies["test-policy"] = policy

			// Setup initial volume state
			if tt.initialVolumeAssociated {
				policy.AddVolume("test-volume")
				vol.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
					PolicyName: "test-policy",
					Reason:     models.AutogrowPolicyReasonActive,
				}
			} else {
				policy.ClearVolumes()
				vol.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
					PolicyName: "",
					Reason:     models.AutogrowPolicyReasonUnusable,
				}
			}

			// Update policy with new state
			config := &storage.AutogrowPolicyConfig{
				Name:          "test-policy",
				UsedThreshold: "85%",
				GrowthAmount:  "15%",
				MaxSize:       "2000Gi",
				State:         tt.newState,
			}

			result, err := o.UpdateAutogrowPolicy(ctx(), config)

			assert.NoError(t, err)
			assert.NotNil(t, result)
			assert.Equal(t, tt.newState, policy.State())

			// Verify volume association
			assert.Equal(t, tt.expectedVolumeAssociated, policy.HasVolume("test-volume"))
			assert.Equal(t, tt.expectedEffectivePolicyName, vol.EffectiveAGPolicy.PolicyName)
			assert.Equal(t, tt.expectedEffectiveReason, vol.EffectiveAGPolicy.Reason)
		})
	}
}

func TestUpdateAutogrowPolicy_BootstrapError(t *testing.T) {
	o := &TridentOrchestrator{
		bootstrapError: fmt.Errorf("bootstrap error"),
	}

	config := &storage.AutogrowPolicyConfig{
		Name:          "test-policy",
		UsedThreshold: "80%",
	}

	result, err := o.UpdateAutogrowPolicy(ctx(), config)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Equal(t, o.bootstrapError, err)
}

func TestDeleteAutogrowPolicy_BootstrapError(t *testing.T) {
	o := &TridentOrchestrator{
		bootstrapError: fmt.Errorf("bootstrap error"),
	}

	err := o.DeleteAutogrowPolicy(ctx(), "test-policy")
	assert.Error(t, err)
	assert.Equal(t, o.bootstrapError, err)
}

func TestGetAutogrowPolicy_BootstrapError(t *testing.T) {
	o := &TridentOrchestrator{
		bootstrapError: fmt.Errorf("bootstrap error"),
	}

	result, err := o.GetAutogrowPolicy(ctx(), "test-policy")
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Equal(t, o.bootstrapError, err)
}

func TestListAutogrowPolicies_BootstrapError(t *testing.T) {
	o := &TridentOrchestrator{
		bootstrapError: fmt.Errorf("bootstrap error"),
	}

	result, err := o.ListAutogrowPolicies(ctx())
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Equal(t, o.bootstrapError, err)
}

func TestUpdateVolumeAutogrowPolicy_BootstrapError(t *testing.T) {
	o := &TridentOrchestrator{
		bootstrapError: fmt.Errorf("bootstrap error"),
	}

	err := o.UpdateVolumeAutogrowPolicy(ctx(), "test-volume", "gold-policy")
	assert.Error(t, err)
	assert.Equal(t, o.bootstrapError, err)
}

func TestUpdateVolumeAutogrowPolicy_PersistenceError(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	o := &TridentOrchestrator{
		storeClient:        mockStoreClient,
		backends:           make(map[string]storage.Backend),
		autogrowPolicies:   make(map[string]*storage.AutogrowPolicy),
		storageClasses:     make(map[string]*storageclass.StorageClass),
		volumes:            make(map[string]*storage.Volume),
		volumePublications: cache.NewVolumePublicationCache(),
		nodes:              *cache.NewNodeCache(),
		mutex:              &sync.Mutex{},
		bootstrapped:       true,
		bootstrapError:     nil,
	}

	// Setup policy
	goldPolicy := storage.NewAutogrowPolicy("gold-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess)
	o.autogrowPolicies["gold-policy"] = goldPolicy

	// Setup volume
	volConfig := &storage.VolumeConfig{
		Name:                    "test-volume",
		Size:                    "100Gi",
		StorageClass:            "test-sc",
		RequestedAutogrowPolicy: "",
	}
	vol := storage.NewVolume(volConfig, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "",
		Reason:     models.AutogrowPolicyReasonNotConfigured,
	}
	o.volumes["test-volume"] = vol

	// Mock store client to return error
	mockStoreClient.EXPECT().
		UpdateVolume(gomock.Any(), gomock.Any()).
		Return(fmt.Errorf("persistence error")).
		Times(1)

	err := o.UpdateVolumeAutogrowPolicy(ctx(), "test-volume", "gold-policy")

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "persistence error")
}

func TestGetAutogrowPolicy_ContextCancellation(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	// Create cancelled context
	cancelledCtx, cancel := context.WithCancel(ctx())
	cancel()

	result, err := o.GetAutogrowPolicy(cancelledCtx, "test-policy")
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Equal(t, context.Canceled, err)
}

func TestListAutogrowPolicies_ContextCancellation(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	// Create cancelled context
	cancelledCtx, cancel := context.WithCancel(ctx())
	cancel()

	result, err := o.ListAutogrowPolicies(cancelledCtx)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Equal(t, context.Canceled, err)
}

func TestAddAutogrowPolicy_ContextCancellation(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	config := &storage.AutogrowPolicyConfig{
		Name:          "test-policy",
		UsedThreshold: "80%",
		GrowthAmount:  "20%",
		MaxSize:       "1000Gi",
		State:         storage.AutogrowPolicyStateSuccess,
	}

	// Create cancelled context
	cancelledCtx, cancel := context.WithCancel(ctx())
	cancel()

	result, err := o.AddAutogrowPolicy(cancelledCtx, config)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Equal(t, context.Canceled, err)
}

func TestUpdateAutogrowPolicy_ContextCancellation(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	config := &storage.AutogrowPolicyConfig{
		Name:          "test-policy",
		UsedThreshold: "80%",
		GrowthAmount:  "20%",
		MaxSize:       "1000Gi",
		State:         storage.AutogrowPolicyStateSuccess,
	}

	// Create cancelled context
	cancelledCtx, cancel := context.WithCancel(ctx())
	cancel()

	result, err := o.UpdateAutogrowPolicy(cancelledCtx, config)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Equal(t, context.Canceled, err)
}

func TestDeleteAutogrowPolicy_ContextCancellation(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	// Create cancelled context
	cancelledCtx, cancel := context.WithCancel(ctx())
	cancel()

	err := o.DeleteAutogrowPolicy(cancelledCtx, "test-policy")
	assert.Error(t, err)
	assert.Equal(t, context.Canceled, err)
}

func TestUpdateVolumeAutogrowPolicy_ContextCancellation(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		volumes:          make(map[string]*storage.Volume),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	// Create cancelled context
	cancelledCtx, cancel := context.WithCancel(ctx())
	cancel()

	err := o.UpdateVolumeAutogrowPolicy(cancelledCtx, "test-volume", "gold-policy")
	assert.Error(t, err)
	assert.Equal(t, context.Canceled, err)
}

func TestDisassociateVolumeFromAutogrowPolicyInternal_PolicyNotFound(t *testing.T) {
	o := &TridentOrchestrator{
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		mutex:            &sync.Mutex{},
	}

	// No policy exists, should handle gracefully
	o.disassociateVolumeFromAutogrowPolicyInternal(ctx(), "vol1", "nonexistent-policy")

	// Should not panic or error
	assert.Len(t, o.autogrowPolicies, 0)
}

func TestResolveEffectiveAutogrowPolicy_CaseInsensitiveNone(t *testing.T) {
	o := &TridentOrchestrator{
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		storageClasses:   make(map[string]*storageclass.StorageClass),
		mutex:            &sync.Mutex{},
	}

	tests := []struct {
		name                 string
		volumeAutogrowPolicy string
		scAutogrowPolicy     string
		expectedPolicyName   string
		expectedReason       models.AutogrowPolicyReason
		expectError          bool
	}{
		{
			name:                 "Volume-level none (lowercase)",
			volumeAutogrowPolicy: "none",
			scAutogrowPolicy:     "",
			expectedPolicyName:   "",
			expectedReason:       models.AutogrowPolicyReasonDisabled,
			expectError:          false,
		},
		{
			name:                 "Volume-level NONE (uppercase)",
			volumeAutogrowPolicy: "NONE",
			scAutogrowPolicy:     "",
			expectedPolicyName:   "",
			expectedReason:       models.AutogrowPolicyReasonDisabled,
			expectError:          false,
		},
		{
			name:                 "Volume-level NoNe (mixed case)",
			volumeAutogrowPolicy: "NoNe",
			scAutogrowPolicy:     "",
			expectedPolicyName:   "",
			expectedReason:       models.AutogrowPolicyReasonDisabled,
			expectError:          false,
		},
		{
			name:                 "StorageClass none",
			volumeAutogrowPolicy: "",
			scAutogrowPolicy:     "none",
			expectedPolicyName:   "",
			expectedReason:       models.AutogrowPolicyReasonDisabled,
			expectError:          false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup storage class
			scConfig := &storageclass.Config{
				Name:           "test-sc",
				AutogrowPolicy: tt.scAutogrowPolicy,
			}
			sc := storageclass.New(scConfig)
			o.storageClasses["test-sc"] = sc

			volumeConfig := &storage.VolumeConfig{
				Name:                    "test-volume",
				StorageClass:            "test-sc",
				RequestedAutogrowPolicy: tt.volumeAutogrowPolicy,
			}

			result, err := o.resolveEffectiveAutogrowPolicy(ctx(), volumeConfig)

			assert.Equal(t, tt.expectedPolicyName, result.PolicyName)
			assert.Equal(t, tt.expectedReason, result.Reason)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestResolveEffectiveAutogrowPolicy_StorageClassNotFound(t *testing.T) {
	o := &TridentOrchestrator{
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		storageClasses:   make(map[string]*storageclass.StorageClass),
		mutex:            &sync.Mutex{},
	}

	volumeConfig := &storage.VolumeConfig{
		Name:                    "test-volume",
		StorageClass:            "nonexistent-sc",
		RequestedAutogrowPolicy: "",
	}

	result, err := o.resolveEffectiveAutogrowPolicy(ctx(), volumeConfig)

	// Should return not configured when SC doesn't exist
	assert.Equal(t, "", result.PolicyName)
	assert.Equal(t, models.AutogrowPolicyReasonNotConfigured, result.Reason)
	assert.NoError(t, err)
}

func TestUpdateVolumeAutogrowPolicy_NoAssociationChange(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	o := &TridentOrchestrator{
		storeClient:        mockStoreClient,
		backends:           make(map[string]storage.Backend),
		autogrowPolicies:   make(map[string]*storage.AutogrowPolicy),
		storageClasses:     make(map[string]*storageclass.StorageClass),
		volumes:            make(map[string]*storage.Volume),
		volumePublications: cache.NewVolumePublicationCache(),
		nodes:              *cache.NewNodeCache(),
		mutex:              &sync.Mutex{},
		bootstrapped:       true,
		bootstrapError:     nil,
	}

	// Setup policy
	goldPolicy := storage.NewAutogrowPolicy("gold-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess)
	o.autogrowPolicies["gold-policy"] = goldPolicy

	// Setup volume already using gold-policy
	volConfig := &storage.VolumeConfig{
		Name:                    "test-volume",
		Size:                    "100Gi",
		StorageClass:            "test-sc",
		RequestedAutogrowPolicy: "gold-policy",
	}
	vol := storage.NewVolume(volConfig, "backend-uuid", "pool1", false, storage.VolumeStateOnline)
	vol.EffectiveAGPolicy = models.EffectiveAutogrowPolicyInfo{
		PolicyName: "gold-policy",
		Reason:     models.AutogrowPolicyReasonActive,
	}
	o.volumes["test-volume"] = vol
	goldPolicy.AddVolume("test-volume")

	// Mock store client
	mockStoreClient.EXPECT().
		UpdateVolume(gomock.Any(), gomock.Any()).
		Return(nil).
		Times(1)

	// Update to same policy - no association change
	err := o.UpdateVolumeAutogrowPolicy(ctx(), "test-volume", "gold-policy")

	assert.NoError(t, err)
	assert.True(t, goldPolicy.HasVolume("test-volume"))
	assert.Equal(t, "gold-policy", vol.EffectiveAGPolicy.PolicyName)
}

// TestUpdateVolumeAutogrowPolicy_MutexUnlockedOnContextCancellation verifies the mutex is unlocked
// when the context is cancelled before processing begins.
func TestUpdateVolumeAutogrowPolicy_MutexUnlockedOnContextCancellation(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		volumes:          make(map[string]*storage.Volume),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	// Create cancelled context
	cancelledCtx, cancel := context.WithCancel(ctx())
	cancel()

	// Call the function - should return context.Canceled
	err := o.UpdateVolumeAutogrowPolicy(cancelledCtx, "test-volume", "gold-policy")
	assert.Error(t, err)
	assert.Equal(t, context.Canceled, err)

	// Verify mutex is unlocked by trying to acquire it (should succeed immediately)
	mutexAcquired := make(chan bool, 1)
	go func() {
		o.mutex.Lock()
		mutexAcquired <- true
		o.mutex.Unlock()
	}()

	select {
	case <-mutexAcquired:
		// Success - mutex was unlocked
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Mutex was not unlocked after context cancellation")
	}
}

// TestUpdateVolumeAutogrowPolicy_MutexUnlockedOnVolumeNotFound verifies the mutex is unlocked
// when the volume is not found.
func TestUpdateVolumeAutogrowPolicy_MutexUnlockedOnVolumeNotFound(t *testing.T) {
	o := &TridentOrchestrator{
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		volumes:          make(map[string]*storage.Volume), // Empty - no volumes
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	// Call with non-existent volume
	err := o.UpdateVolumeAutogrowPolicy(ctx(), "nonexistent-volume", "gold-policy")
	assert.Error(t, err)
	assert.True(t, errors.IsNotFoundError(err))

	// Verify mutex is unlocked by trying to acquire it (should succeed immediately)
	mutexAcquired := make(chan bool, 1)
	go func() {
		o.mutex.Lock()
		mutexAcquired <- true
		o.mutex.Unlock()
	}()

	select {
	case <-mutexAcquired:
		// Success - mutex was unlocked
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Mutex was not unlocked after volume not found error")
	}
}

// TestUpdateVolumeAutogrowPolicy_MutexUnlockedOnPersistenceFailure verifies the mutex is unlocked
// when persistence to the store fails.
func TestUpdateVolumeAutogrowPolicy_MutexUnlockedOnPersistenceFailure(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	o := &TridentOrchestrator{
		storeClient:      mockStoreClient,
		backends:         make(map[string]storage.Backend),
		autogrowPolicies: make(map[string]*storage.AutogrowPolicy),
		storageClasses:   make(map[string]*storageclass.StorageClass),
		volumes:          make(map[string]*storage.Volume),
		nodes:            *cache.NewNodeCache(),
		mutex:            &sync.Mutex{},
		bootstrapped:     true,
		bootstrapError:   nil,
	}

	// Setup volume
	volConfig := &storage.VolumeConfig{
		Name:                    "test-volume",
		RequestedAutogrowPolicy: "",
	}
	vol := &storage.Volume{
		Config:      volConfig,
		BackendUUID: "backend-1",
		Pool:        "pool-1",
	}
	o.volumes["test-volume"] = vol

	// Mock store to return error on update
	mockStoreClient.EXPECT().
		UpdateVolume(gomock.Any(), vol).
		Return(fmt.Errorf("persistence failure")).
		Times(1)

	// Call the function - should return persistence error
	err := o.UpdateVolumeAutogrowPolicy(ctx(), "test-volume", "gold-policy")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "persistence failure")

	// Verify mutex is unlocked by trying to acquire it (should succeed immediately)
	mutexAcquired := make(chan bool, 1)
	go func() {
		o.mutex.Lock()
		mutexAcquired <- true
		o.mutex.Unlock()
	}()

	select {
	case <-mutexAcquired:
		// Success - mutex was unlocked
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Mutex was not unlocked after persistence failure")
	}
}

// ============================================================================
// Tests for getAllVolumes helper function
// ============================================================================

func TestGetAllVolumes(t *testing.T) {
	o := &TridentOrchestrator{
		volumes: map[string]*storage.Volume{
			"vol1": {Config: &storage.VolumeConfig{Name: "vol1"}},
			"vol2": {Config: &storage.VolumeConfig{Name: "vol2"}},
		},
		subordinateVolumes: map[string]*storage.Volume{
			"sub1": {Config: &storage.VolumeConfig{Name: "sub1"}},
		},
		mutex: &sync.Mutex{},
	}
	o.mutex.Lock()
	result := o.getAllVolumes()
	o.mutex.Unlock()

	assert.Equal(t, 3, len(result))
	// Verify all volumes are present
	names := []string{}
	for _, v := range result {
		names = append(names, v.Config.Name)
	}
	assert.Contains(t, names, "vol1")
	assert.Contains(t, names, "vol2")
	assert.Contains(t, names, "sub1")
}

// ============================================================================
// Tests for resolveAndSetEffectiveAutogrowPolicy helper function
// ============================================================================

func TestResolveAndSetEffectiveAutogrowPolicy(t *testing.T) {
	o := &TridentOrchestrator{
		autogrowPolicies: map[string]*storage.AutogrowPolicy{
			"test-policy":   storage.NewAutogrowPolicy("test-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess),
			"failed-policy": storage.NewAutogrowPolicy("failed-policy", "90%", "10%", "2000Gi", storage.AutogrowPolicyStateFailed),
		},
		storageClasses: make(map[string]*storageclass.StorageClass),
		mutex:          &sync.Mutex{},
		bootstrapped:   true,
	}

	vol := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:                    "test-vol",
			RequestedAutogrowPolicy: "test-policy",
		},
		BackendUUID: "backend-1",
	}
	o.mutex.Lock()
	defer o.mutex.Unlock()

	// Test Success policy
	result, err := o.resolveAndSetEffectiveAutogrowPolicy(ctx(), vol, "test", false)
	assert.NoError(t, err)
	assert.Equal(t, "test-policy", result.PolicyName)
	assert.Equal(t, models.AutogrowPolicyReasonActive, result.Reason)
	assert.Equal(t, "test-policy", vol.EffectiveAGPolicy.PolicyName)

	// Test Failed policy
	vol.Config.RequestedAutogrowPolicy = "failed-policy"
	result, err = o.resolveAndSetEffectiveAutogrowPolicy(ctx(), vol, "test", false)
	assert.Error(t, err)
	assert.True(t, errors.IsAutogrowPolicyNotUsableError(err))
	assert.Equal(t, "", result.PolicyName)
	assert.Equal(t, models.AutogrowPolicyReasonUnusable, result.Reason)

	// Test NotFound policy
	vol.Config.RequestedAutogrowPolicy = "nonexistent"
	result, err = o.resolveAndSetEffectiveAutogrowPolicy(ctx(), vol, "test", false)
	assert.Error(t, err)
	assert.True(t, errors.IsAutogrowPolicyNotFoundError(err))
	assert.Equal(t, "", result.PolicyName)
	assert.Equal(t, models.AutogrowPolicyReasonNotFound, result.Reason)
}

// ============================================================================
// Tests for UpdateVolumeAutogrowPolicy with VP propagation
// ============================================================================

func TestUpdateVolumeAutogrowPolicy_WithMultipleVPs(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)

	o := &TridentOrchestrator{
		storeClient:        mockStoreClient,
		backends:           make(map[string]storage.Backend),
		autogrowPolicies:   map[string]*storage.AutogrowPolicy{"gold": storage.NewAutogrowPolicy("gold", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess)},
		storageClasses:     make(map[string]*storageclass.StorageClass),
		volumes:            map[string]*storage.Volume{"vol1": {Config: &storage.VolumeConfig{Name: "vol1"}, BackendUUID: "b1"}},
		subordinateVolumes: make(map[string]*storage.Volume),
		nodes:              *cache.NewNodeCache(),
		volumePublications: cache.NewVolumePublicationCache(),
		snapshots:          make(map[string]*storage.Snapshot),
		mutex:              &sync.Mutex{},
		bootstrapped:       true,
	}
	// The > 1 VP path spawns a background sync goroutine; drain it before the test
	// ends so it can't race the next test (e.g. on the global VP rate limiter).
	defer o.bgTasks.stop()

	// Add 3 VPs with proper labels to trigger goroutine path (> 1 VP)
	for i := 1; i <= 3; i++ {
		nodeName := fmt.Sprintf("node%d", i)
		vp := &models.VolumePublication{
			Name:       fmt.Sprintf("vol1-%s", nodeName),
			VolumeName: "vol1",
			NodeName:   nodeName,
			Labels: map[string]string{
				config.TridentNodeNameLabel: nodeName,
			},
		}
		o.volumePublications.Set("vol1", nodeName, vp)
	}

	// Expect volume update
	mockStoreClient.EXPECT().UpdateVolume(gomock.Any(), gomock.Any()).Return(nil).Times(1)

	// Since we have > 1 VP that needs syncing, the function will spawn a goroutine
	// The goroutine will call UpdateVolumePublication asynchronously, so we need to expect it
	// However, we can't reliably test async goroutine execution, so just verify the volume was updated
	mockStoreClient.EXPECT().UpdateVolumePublication(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	err := o.UpdateVolumeAutogrowPolicy(ctx(), "vol1", "gold")
	assert.NoError(t, err)
	assert.Equal(t, "gold", o.volumes["vol1"].EffectiveAGPolicy.PolicyName)
	assert.Contains(t, o.autogrowPolicies["gold"].GetVolumes(), "vol1")
}

// ============================================================================
// Tests for Policy cleanup after volume disassociation
// ============================================================================

func TestPolicyCleanup_AfterLastVolumeDisassociation(t *testing.T) {
	policy := storage.NewAutogrowPolicy("test-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateDeleting)
	policy.AddVolume("vol1")

	o := &TridentOrchestrator{
		autogrowPolicies: map[string]*storage.AutogrowPolicy{"test-policy": policy},
		volumes:          make(map[string]*storage.Volume),
		mutex:            &sync.Mutex{},
	}

	o.disassociateVolumeFromAutogrowPolicyInternal(ctx(), "vol1", "test-policy")

	// Simulate cleanup pattern
	if !policy.HasVolumes() && policy.State().IsDeleting() {
		delete(o.autogrowPolicies, "test-policy")
	}

	assert.NotContains(t, o.autogrowPolicies, "test-policy")
}

// ============================================================================
// Tests for ReevaluateVolumesForPolicy edge cases
// ============================================================================

func TestReevaluateVolumesForPolicy_CaseInsensitive(t *testing.T) {
	// Note: Policy names in the map should be normalized (lowercase) to match what
	// autogrow.ResolveEffectiveAutogrowPolicy returns after NameFix()
	o := &TridentOrchestrator{
		autogrowPolicies: map[string]*storage.AutogrowPolicy{
			"gold-policy": storage.NewAutogrowPolicy("gold-policy", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess),
		},
		storageClasses:     make(map[string]*storageclass.StorageClass),
		volumes:            make(map[string]*storage.Volume),
		subordinateVolumes: make(map[string]*storage.Volume),
		mutex:              &sync.Mutex{},
		bootstrapped:       true,
	}

	vol := &storage.Volume{
		Config: &storage.VolumeConfig{
			Name:                    "vol1",
			StorageClass:            "test-sc",
			RequestedAutogrowPolicy: "Gold-Policy", // Mixed case - will be normalized to "gold-policy"
		},
		BackendUUID: "backend-1",
	}
	o.volumes["vol1"] = vol

	// Add a storage class (even though not used, it makes the test more realistic)
	scConfig := &storageclass.Config{Name: "test-sc"}
	o.storageClasses["test-sc"] = storageclass.New(scConfig)

	// Call with mixed case - the case-insensitive check at line 8207 will match
	o.reevaluateVolumesForPolicy(ctx(), "gold-policy")

	// After resolution, the normalized name "gold-policy" should be used
	assert.Equal(t, "gold-policy", vol.EffectiveAGPolicy.PolicyName)
	assert.Contains(t, o.autogrowPolicies["gold-policy"].GetVolumes(), "vol1")
}

// ============================================================================
// Tests for upsertStorageClassAutogrowPolicyInternal
// ============================================================================

func TestUpsertStorageClassAutogrowPolicyInternal(t *testing.T) {
	o := &TridentOrchestrator{
		autogrowPolicies: map[string]*storage.AutogrowPolicy{
			"gold": storage.NewAutogrowPolicy("gold", "80%", "20%", "1000Gi", storage.AutogrowPolicyStateSuccess),
		},
		storageClasses: make(map[string]*storageclass.StorageClass),
		volumes:        make(map[string]*storage.Volume),
		mutex:          &sync.Mutex{},
		bootstrapped:   true,
	}

	sc := storageclass.New(&storageclass.Config{
		Name:           "test-sc",
		AutogrowPolicy: "gold",
	})
	o.storageClasses["test-sc"] = sc

	vol := &storage.Volume{
		Config:      &storage.VolumeConfig{Name: "vol1", StorageClass: "test-sc"},
		BackendUUID: "backend-1",
	}
	o.volumes["vol1"] = vol

	err := o.upsertStorageClassAutogrowPolicyInternal(ctx(), "test-sc")
	assert.NoError(t, err)
	assert.Equal(t, "gold", vol.EffectiveAGPolicy.PolicyName)
	assert.Contains(t, o.autogrowPolicies["gold"].GetVolumes(), "vol1")
}

// ---------------------------------------------------------------------------
// MoveInfo (volume move) tests for the classic TridentOrchestrator.
//
// These exercise the publish gate that reads volume.Config.MoveInfo and the
// Stage/Move/Unstage helpers that set it. The classic core takes o.mutex.Lock()
// on each call, so the tests rely on that single-writer guarantee rather than
// modelling lock contention.
// ---------------------------------------------------------------------------

// setupOrchestratorForMoveInfo returns an orchestrator with a fresh mock
// StoreClient and a single test volume preloaded in the cache.
func setupOrchestratorForMoveInfo(
	t *testing.T, volName, backendUUID string,
) (
	*TridentOrchestrator,
	*storage.Volume,
	*mockpersistentstore.MockStoreClient,
	*gomock.Controller,
) {
	t.Helper()

	mockCtrl := gomock.NewController(t)
	o := getOrchestrator(t, false)

	mockStoreClient := mockpersistentstore.NewMockStoreClient(mockCtrl)
	o.storeClient = mockStoreClient

	vol := &storage.Volume{
		Config:      &storage.VolumeConfig{Name: volName, InternalName: volName},
		BackendUUID: backendUUID,
		State:       storage.VolumeStateOnline,
	}
	o.volumes[volName] = vol
	t.Cleanup(func() {
		delete(o.volumes, volName)
		delete(o.backends, backendUUID)
	})
	return o, vol, mockStoreClient, mockCtrl
}

// newMoveInfo is a builder that keeps test rows readable.
func newMoveInfo(volName string, state models.VolumeMoveState) *models.VolumeMoveInfo {
	return &models.VolumeMoveInfo{
		VolumeName: volName,
		State:      state,
		SourceNode: "node-a",
		SourcePool: "pool-a",
		TargetNode: "node-b",
		TargetPool: "pool-b",
	}
}

func TestTridentOrchestrator_StageVolumeMove(t *testing.T) {
	const (
		volName     = "tvm-stage-vol"
		backendUUID = "backend-uuid-stage"
	)

	t.Run("bootstrap error short circuits", func(t *testing.T) {
		o := getOrchestrator(t, false)
		bootErr := fmt.Errorf("bootstrap failed")
		o.bootstrapError = bootErr

		err := o.StageVolumeMove(ctx(), newMoveInfo(volName, models.VolumeMoveStateControllerStaging))
		assert.ErrorIs(t, err, bootErr)
	})

	t.Run("nil VolumeMoveInfo is invalid input", func(t *testing.T) {
		o := getOrchestrator(t, false)
		err := o.StageVolumeMove(ctx(), nil)
		require.Error(t, err)
		assert.True(t, errors.IsInvalidInputError(err))
	})

	t.Run("missing volume returns NotFound", func(t *testing.T) {
		o := getOrchestrator(t, false)
		err := o.StageVolumeMove(ctx(),
			newMoveInfo("no-such-vol", models.VolumeMoveStateControllerStaging))
		require.Error(t, err)
		assert.True(t, errors.IsNotFoundError(err))
	})

	t.Run("non-online volume returns VolumeStateError", func(t *testing.T) {
		o, vol, _, _ := setupOrchestratorForMoveInfo(t, volName, backendUUID)
		vol.State = storage.VolumeStateDeleting

		err := o.StageVolumeMove(ctx(),
			newMoveInfo(volName, models.VolumeMoveStateControllerStaging))
		require.Error(t, err)
		assert.True(t, errors.IsVolumeStateError(err))
	})

	t.Run("missing backend returns NotFound", func(t *testing.T) {
		o, _, _, _ := setupOrchestratorForMoveInfo(t, volName, backendUUID)

		err := o.StageVolumeMove(ctx(),
			newMoveInfo(volName, models.VolumeMoveStateControllerStaging))
		require.Error(t, err)
		assert.True(t, errors.IsNotFoundError(err))
	})

	t.Run("backend failure does not set MoveInfo", func(t *testing.T) {
		o, vol, mockStoreClient, mockCtrl := setupOrchestratorForMoveInfo(t, volName, backendUUID)

		mockBackend := mockstorage.NewMockBackend(mockCtrl)
		mockBackend.EXPECT().StageVolumeMove(gomock.Any(), vol.Config, gomock.Any()).
			Return(fmt.Errorf("backend rejected stage")).Times(1)
		o.backends[backendUUID] = mockBackend

		_ = mockStoreClient

		err := o.StageVolumeMove(ctx(),
			newMoveInfo(volName, models.VolumeMoveStateControllerStaging))
		require.Error(t, err)
		assert.Nil(t, vol.Config.MoveInfo,
			"backend stage failure must leave MoveInfo untouched")
	})

	t.Run("happy path preserves MoveInfo", func(t *testing.T) {
		o, vol, mockStoreClient, mockCtrl := setupOrchestratorForMoveInfo(t, volName, backendUUID)

		mockBackend := mockstorage.NewMockBackend(mockCtrl)
		mockBackend.EXPECT().StageVolumeMove(gomock.Any(), vol.Config, gomock.Any()).
			Return(nil).Times(1)
		o.backends[backendUUID] = mockBackend

		_ = mockStoreClient

		err := o.StageVolumeMove(ctx(),
			newMoveInfo(volName, models.VolumeMoveStateControllerStaging))
		require.NoError(t, err)
		assert.NotNil(t, vol.Config.MoveInfo, "StageVolumeMove must not unset MoveInfo")
	})
}

func TestTridentOrchestrator_MoveVolume(t *testing.T) {
	const (
		volName     = "tvm-move-vol"
		backendUUID = "backend-uuid-move"
	)

	t.Run("bootstrap error short circuits", func(t *testing.T) {
		o := getOrchestrator(t, false)
		bootErr := fmt.Errorf("bootstrap failed")
		o.bootstrapError = bootErr

		err := o.MoveVolume(ctx(), newMoveInfo(volName, models.VolumeMoveStateMoving))
		assert.ErrorIs(t, err, bootErr)
	})

	t.Run("nil VolumeMoveInfo is invalid input", func(t *testing.T) {
		o := getOrchestrator(t, false)
		err := o.MoveVolume(ctx(), nil)
		require.Error(t, err)
		assert.True(t, errors.IsInvalidInputError(err))
	})

	t.Run("missing volume returns NotFound", func(t *testing.T) {
		o := getOrchestrator(t, false)
		err := o.MoveVolume(ctx(), newMoveInfo("no-such-vol", models.VolumeMoveStateMoving))
		require.Error(t, err)
		assert.True(t, errors.IsNotFoundError(err))
	})

	t.Run("dry-run on non-online volume returns VolumeStateError", func(t *testing.T) {
		o, vol, _, _ := setupOrchestratorForMoveInfo(t, volName, backendUUID)
		vol.State = storage.VolumeStateDeleting

		info := newMoveInfo(volName, models.VolumeMoveStatePending)
		info.DryRun = true

		err := o.MoveVolume(ctx(), info)
		require.Error(t, err)
		assert.True(t, errors.IsVolumeStateError(err))
	})

	t.Run("missing backend returns NotFound", func(t *testing.T) {
		o, _, _, _ := setupOrchestratorForMoveInfo(t, volName, backendUUID)

		err := o.MoveVolume(ctx(), newMoveInfo(volName, models.VolumeMoveStateMoving))
		require.Error(t, err)
		assert.True(t, errors.IsNotFoundError(err))
	})

	t.Run("backend transient error does not set MoveInfo", func(t *testing.T) {
		o, vol, mockStoreClient, mockCtrl := setupOrchestratorForMoveInfo(t, volName, backendUUID)
		vol.Pool = "pool-original"

		mockBackend := mockstorage.NewMockBackend(mockCtrl)
		mockBackend.EXPECT().MoveVolume(gomock.Any(), vol.Config, gomock.Any()).
			Return(fmt.Errorf("ontap still working")).Times(1)
		o.backends[backendUUID] = mockBackend

		_ = mockStoreClient

		err := o.MoveVolume(ctx(), newMoveInfo(volName, models.VolumeMoveStateMoving))
		require.Error(t, err)
		assert.Nil(t, vol.Config.MoveInfo, "MoveVolume must not set MoveInfo on failure")
		assert.Equal(t, "pool-original", vol.Pool, "pool should not change on transient move errors")
	})

	t.Run("happy path persists target pool and sets MoveInfo", func(t *testing.T) {
		o, vol, mockStoreClient, mockCtrl := setupOrchestratorForMoveInfo(t, volName, backendUUID)
		vol.Pool = "pool-original"
		moveInfo := newMoveInfo(volName, models.VolumeMoveStateMoving)
		moveInfo.TargetPool = "pool-target"

		mockBackend := mockstorage.NewMockBackend(mockCtrl)
		mockBackend.EXPECT().MoveVolume(gomock.Any(), vol.Config, gomock.Any()).
			Return(nil).Times(1)
		o.backends[backendUUID] = mockBackend

		mockStoreClient.EXPECT().UpdateVolume(gomock.Any(), vol).Return(nil).Times(1)

		err := o.MoveVolume(ctx(), moveInfo)
		require.NoError(t, err)
		assert.NotNil(t, vol.Config.MoveInfo, "MoveVolume must not unset MoveInfo")
		assert.Equal(t, "pool-target", vol.Pool, "pool should be updated to move target on success")
	})
}

func TestTridentOrchestrator_UnstageVolumeMove(t *testing.T) {
	const (
		volName     = "tvm-unstage-vol"
		backendUUID = "backend-uuid-unstage"
	)

	t.Run("bootstrap error short circuits", func(t *testing.T) {
		o := getOrchestrator(t, false)
		bootErr := fmt.Errorf("bootstrap failed")
		o.bootstrapError = bootErr

		err := o.UnstageVolumeMove(ctx(), newMoveInfo(volName, models.VolumeMoveStateControllerUnstaging))
		assert.ErrorIs(t, err, bootErr)
	})

	t.Run("nil VolumeMoveInfo is invalid input", func(t *testing.T) {
		o := getOrchestrator(t, false)
		err := o.UnstageVolumeMove(ctx(), nil)
		require.Error(t, err)
		assert.True(t, errors.IsInvalidInputError(err))
	})

	t.Run("missing volume returns NotFound", func(t *testing.T) {
		o := getOrchestrator(t, false)
		err := o.UnstageVolumeMove(ctx(),
			newMoveInfo("no-such-vol", models.VolumeMoveStateControllerUnstaging))
		require.Error(t, err)
		assert.True(t, errors.IsNotFoundError(err))
	})

	t.Run("missing backend returns NotFound", func(t *testing.T) {
		o, _, _, _ := setupOrchestratorForMoveInfo(t, volName, backendUUID)

		err := o.UnstageVolumeMove(ctx(),
			newMoveInfo(volName, models.VolumeMoveStateControllerUnstaging))
		require.Error(t, err)
		assert.True(t, errors.IsNotFoundError(err))
	})

	t.Run("backend failure does not clear MoveInfo", func(t *testing.T) {
		o, vol, mockStoreClient, mockCtrl := setupOrchestratorForMoveInfo(t, volName, backendUUID)

		vol.Config.MoveInfo = newMoveInfo(volName, models.VolumeMoveStateControllerUnstaging)

		mockBackend := mockstorage.NewMockBackend(mockCtrl)
		mockBackend.EXPECT().UnstageVolumeMove(gomock.Any(), vol.Config, gomock.Any()).
			Return(fmt.Errorf("backend rejected unstage")).Times(1)
		o.backends[backendUUID] = mockBackend

		_ = mockStoreClient

		err := o.UnstageVolumeMove(ctx(),
			newMoveInfo(volName, models.VolumeMoveStateControllerUnstaging))
		require.Error(t, err)
		assert.NotNil(t, vol.Config.MoveInfo, "backend unstage failure must leave MoveInfo untouched")
	})

	t.Run("happy path does not clear MoveInfo", func(t *testing.T) {
		o, vol, mockStoreClient, mockCtrl := setupOrchestratorForMoveInfo(t, volName, backendUUID)

		vol.Config.MoveInfo = newMoveInfo(volName, models.VolumeMoveStateControllerUnstaging)

		mockBackend := mockstorage.NewMockBackend(mockCtrl)
		mockBackend.EXPECT().UnstageVolumeMove(gomock.Any(), vol.Config, gomock.Any()).
			Return(nil).Times(1)
		o.backends[backendUUID] = mockBackend

		_ = mockStoreClient

		err := o.UnstageVolumeMove(ctx(),
			newMoveInfo(volName, models.VolumeMoveStateControllerUnstaging))
		require.NoError(t, err)
		assert.NotNil(t, vol.Config.MoveInfo, "UnstageVolumeMove must not clear MoveInfo")
	})
}

func TestTridentOrchestrator_bootstrapVolumeMoves(t *testing.T) {
	const (
		volName    = "pvc-move-bootstrap"
		sourceNode = "ontap-node-src"
		targetNode = "ontap-node-tgt"
	)

	t.Run("no volume moves returns nil", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockStore := mockpersistentstore.NewMockStoreClient(mockCtrl)
		o := getOrchestrator(t, false)
		o.storeClient = mockStore

		mockStore.EXPECT().GetVolumeMoves(gomock.Any()).Return(nil, nil)

		err := o.bootstrapVolumeMoves(ctx())
		assert.NoError(t, err)
	})

	t.Run("store error propagates", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockStore := mockpersistentstore.NewMockStoreClient(mockCtrl)
		o := getOrchestrator(t, false)
		o.storeClient = mockStore

		mockStore.EXPECT().GetVolumeMoves(gomock.Any()).Return(nil, fmt.Errorf("store unavailable"))

		err := o.bootstrapVolumeMoves(ctx())
		assert.Error(t, err)
	})

	t.Run("active move projects MoveInfo onto volume", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockStore := mockpersistentstore.NewMockStoreClient(mockCtrl)
		o := getOrchestrator(t, false)
		o.storeClient = mockStore

		vol := &storage.Volume{
			Config:      &storage.VolumeConfig{Name: volName, InternalName: volName},
			BackendUUID: "backend-uuid",
			State:       storage.VolumeStateOnline,
		}
		o.volumes[volName] = vol

		moves := []*storage.VolumeMoveExternal{
			{
				VolumeName: volName,
				State:      models.VolumeMoveStateMoving,
				SourceNode: sourceNode,
				TargetNode: targetNode,
			},
		}
		mockStore.EXPECT().GetVolumeMoves(gomock.Any()).Return(moves, nil)

		err := o.bootstrapVolumeMoves(ctx())
		assert.NoError(t, err)
		require.NotNil(t, vol.Config.MoveInfo)
		assert.Equal(t, models.VolumeMoveStateMoving, vol.Config.MoveInfo.State)
		assert.Equal(t, sourceNode, vol.Config.MoveInfo.SourceNode)
		assert.Equal(t, targetNode, vol.Config.MoveInfo.TargetNode)
	})

	t.Run("inactive move does not project MoveInfo", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockStore := mockpersistentstore.NewMockStoreClient(mockCtrl)
		o := getOrchestrator(t, false)
		o.storeClient = mockStore

		vol := &storage.Volume{
			Config:      &storage.VolumeConfig{Name: volName, InternalName: volName},
			BackendUUID: "backend-uuid",
			State:       storage.VolumeStateOnline,
		}
		o.volumes[volName] = vol

		moves := []*storage.VolumeMoveExternal{
			{
				VolumeName: volName,
				State:      models.VolumeMoveStateSucceeded,
				SourceNode: sourceNode,
				TargetNode: targetNode,
			},
		}
		mockStore.EXPECT().GetVolumeMoves(gomock.Any()).Return(moves, nil)

		err := o.bootstrapVolumeMoves(ctx())
		assert.NoError(t, err)
		assert.Nil(t, vol.Config.MoveInfo)
	})

	t.Run("move for missing volume is skipped", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockStore := mockpersistentstore.NewMockStoreClient(mockCtrl)
		o := getOrchestrator(t, false)
		o.storeClient = mockStore

		moves := []*storage.VolumeMoveExternal{
			{
				VolumeName: "no-such-volume",
				State:      models.VolumeMoveStateMoving,
				SourceNode: sourceNode,
				TargetNode: targetNode,
			},
		}
		mockStore.EXPECT().GetVolumeMoves(gomock.Any()).Return(moves, nil)

		err := o.bootstrapVolumeMoves(ctx())
		assert.NoError(t, err)
	})

	t.Run("multiple moves only active one projects", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		mockStore := mockpersistentstore.NewMockStoreClient(mockCtrl)
		o := getOrchestrator(t, false)
		o.storeClient = mockStore

		vol := &storage.Volume{
			Config:      &storage.VolumeConfig{Name: volName, InternalName: volName},
			BackendUUID: "backend-uuid",
			State:       storage.VolumeStateOnline,
		}
		o.volumes[volName] = vol

		moves := []*storage.VolumeMoveExternal{
			{
				VolumeName: volName,
				State:      models.VolumeMoveStateFailed,
				SourceNode: "old-src",
				TargetNode: "old-tgt",
			},
			{
				VolumeName: volName,
				State:      models.VolumeMoveStateMoving,
				SourceNode: sourceNode,
				TargetNode: targetNode,
			},
		}
		mockStore.EXPECT().GetVolumeMoves(gomock.Any()).Return(moves, nil)

		err := o.bootstrapVolumeMoves(ctx())
		assert.NoError(t, err)
		require.NotNil(t, vol.Config.MoveInfo)
		assert.Equal(t, models.VolumeMoveStateMoving, vol.Config.MoveInfo.State)
		assert.Equal(t, sourceNode, vol.Config.MoveInfo.SourceNode)
	})
}
