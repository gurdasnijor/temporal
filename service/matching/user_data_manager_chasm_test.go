package matching

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	clockspb "go.temporal.io/server/api/clock/v1"
	enumsspb "go.temporal.io/server/api/enums/v1"
	"go.temporal.io/server/api/matchingservice/v1"
	persistencespb "go.temporal.io/server/api/persistence/v1"
	chasmtaskqueuepb "go.temporal.io/server/chasm/lib/taskqueue/gen/taskqueuepb/v1"
	"go.temporal.io/server/common"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/metrics"
	"go.temporal.io/server/common/metrics/metricstest"
	"go.temporal.io/server/common/namespace"
	"go.temporal.io/server/common/persistence"
	"go.temporal.io/server/common/testing/await"
	"go.temporal.io/server/common/testing/protorequire"
	"go.temporal.io/server/common/testing/testlogger"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"
)

// userDataChasmTestClient stores one task queue's CHASM user data and enforces the version check.
type userDataChasmTestClient struct {
	chasmtaskqueuepb.TaskQueueUserDataServiceClient

	mu           sync.Mutex
	response     *chasmtaskqueuepb.GetTaskQueueUserDataResponse
	readErr      error
	writeErrs    []error // returned by successive writes before the version check
	writeRequest *chasmtaskqueuepb.UpsertTaskQueueUserDataRequest
	readCalls    int
	writeCalls   int
	writeTimes   []time.Time
	// When a release channel is set, each call of that kind reports on its entered channel and
	// waits until the release channel is closed.
	readEntered, readRelease   chan struct{}
	writeEntered, writeRelease chan struct{}
	// afterRead, when set, runs after a read returns and before the matching write.
	afterRead func(*userDataChasmTestClient)
	// beforeWrite, when set, runs once before the next write takes effect, outside the client lock.
	beforeWrite func()
}

func holdCall(ctx context.Context, entered, release chan struct{}) error {
	if release == nil {
		return nil
	}
	entered <- struct{}{}
	select {
	case <-release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *userDataChasmTestClient) GetTaskQueueUserData(ctx context.Context, _ *chasmtaskqueuepb.GetTaskQueueUserDataRequest, _ ...grpc.CallOption) (*chasmtaskqueuepb.GetTaskQueueUserDataResponse, error) {
	if err := holdCall(ctx, c.readEntered, c.readRelease); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readCalls++
	if c.readErr != nil {
		return nil, c.readErr
	}
	if c.response == nil {
		return nil, serviceerror.NewNotFound("missing")
	}
	response := common.CloneProto(c.response)
	if c.afterRead != nil {
		c.afterRead(c)
	}
	return response, nil
}

func (c *userDataChasmTestClient) UpsertTaskQueueUserData(ctx context.Context, req *chasmtaskqueuepb.UpsertTaskQueueUserDataRequest, _ ...grpc.CallOption) (*chasmtaskqueuepb.UpsertTaskQueueUserDataResponse, error) {
	if err := holdCall(ctx, c.writeEntered, c.writeRelease); err != nil {
		return nil, err
	}
	c.mu.Lock()
	beforeWrite := c.beforeWrite
	c.beforeWrite = nil
	c.mu.Unlock()
	if beforeWrite != nil {
		beforeWrite()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writeCalls++
	c.writeTimes = append(c.writeTimes, time.Now())
	c.writeRequest = req
	if len(c.writeErrs) > 0 {
		err := c.writeErrs[0]
		c.writeErrs = c.writeErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	if req.GetExpectedVersion() != c.response.GetVersion() {
		return nil, serviceerror.NewFailedPrecondition("task queue user data version changed")
	}
	data := common.CloneProto(req)
	c.response = &chasmtaskqueuepb.GetTaskQueueUserDataResponse{Version: req.GetExpectedVersion() + 1, PerType: data.PerType, Clock: data.Clock}
	return &chasmtaskqueuepb.UpsertTaskQueueUserDataResponse{Version: c.response.Version}, nil
}

func (c *userDataChasmTestClient) snapshot() (response *chasmtaskqueuepb.GetTaskQueueUserDataResponse, readCalls int, writeCalls int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return common.CloneProto(c.response), c.readCalls, c.writeCalls
}

func userDataChasmTestData(clock *clockspb.HybridLogicalClock) *persistencespb.TaskQueueUserData {
	return &persistencespb.TaskQueueUserData{
		Clock: clock,
		PerType: map[int32]*persistencespb.TaskQueueTypeUserData{
			int32(enumspb.TASK_QUEUE_TYPE_WORKFLOW): {DeploymentData: &persistencespb.DeploymentData{}},
		},
	}
}

func userDataChasmTestClock(wallClock int64) *clockspb.HybridLogicalClock {
	return &clockspb.HybridLogicalClock{WallClock: wallClock}
}

func newUserDataChasmTestManager(t *testing.T, client *userDataChasmTestClient) *userDataManagerImpl {
	t.Helper()
	registry := namespace.NewMockRegistry(gomock.NewController(t))
	registry.EXPECT().GetNamespaceName(gomock.Any()).Return(namespace.Name("test-namespace"), nil).AnyTimes()
	return &userDataManagerImpl{
		namespaceRegistry: registry,
		chasmClient:       client,
		metricsHandler:    metrics.NoopMetricsHandler,
		partition:         newTestUnversionedPhysicalQueueKey(defaultNamespaceId, defaultRootTqID, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 0).Partition(),
		config: &taskQueueConfig{
			WriteUserDataToChasm: func() bool { return true },
			GetUserDataRefresh:   func() time.Duration { return time.Minute },
		},
		logger:             log.NewTestLogger(),
		userDataChanged:    make(chan struct{}),
		chasmMirrorPending: make(chan struct{}, 1),
	}
}

func TestUserDataCHASMMirror(t *testing.T) {
	t.Parallel()
	clock := userDataChasmTestClock
	fairnessV2 := func(clock *clockspb.HybridLogicalClock) *persistencespb.TaskQueueUserData {
		data := userDataChasmTestData(clock)
		data.PerType[int32(enumspb.TASK_QUEUE_TYPE_WORKFLOW)].FairnessState = enumsspb.FAIRNESS_STATE_V2
		return data
	}
	for _, testCase := range []struct {
		name   string
		legacy *persistencespb.TaskQueueUserData
		chasm  *persistencespb.TaskQueueUserData // nil when CHASM has no user data
		// dbVersion is the legacy version in the DB when the pass checks it; zero means unchecked.
		dbVersion int64
		// confirmed means this owner already mirrored the legacy version.
		confirmed   bool
		readErr     error
		writeErr    error
		wantOutcome string // empty when no pass is recorded
		wantWrite   bool
		wantErr     bool
		warning     string
	}{
		{name: "nothing to migrate", legacy: &persistencespb.TaskQueueUserData{Clock: clock(20)}},
		{name: "CHASM missing", legacy: userDataChasmTestData(clock(20)), wantOutcome: "wrote_missing", wantWrite: true},
		{name: "CHASM empty with older clock", legacy: userDataChasmTestData(clock(20)), chasm: &persistencespb.TaskQueueUserData{Clock: clock(10)}, wantOutcome: "wrote_missing", wantWrite: true},
		{
			name: "CHASM empty with newer clock", legacy: userDataChasmTestData(clock(20)), chasm: &persistencespb.TaskQueueUserData{Clock: clock(30)},
			wantOutcome: "chasm_newer", warning: "task queue user data clock in db is older than CHASM",
		},
		{name: "DB newer", legacy: userDataChasmTestData(clock(20)), chasm: userDataChasmTestData(clock(10)), wantOutcome: "wrote_db_newer", wantWrite: true},
		{name: "CHASM clock missing", legacy: userDataChasmTestData(clock(20)), chasm: userDataChasmTestData(nil), wantOutcome: "wrote_db_newer", wantWrite: true},
		{name: "same data already confirmed", legacy: userDataChasmTestData(clock(20)), chasm: userDataChasmTestData(clock(20)), confirmed: true, wantOutcome: "in_sync"},
		{name: "same data not yet confirmed", legacy: userDataChasmTestData(clock(20)), chasm: userDataChasmTestData(clock(20)), wantOutcome: "wrote_fence", wantWrite: true},
		{
			name: "CHASM empty with the same clock", legacy: userDataChasmTestData(clock(20)), chasm: &persistencespb.TaskQueueUserData{Clock: clock(20)}, dbVersion: 875,
			wantOutcome: "wrote_same_clock", wantWrite: true, warning: "task queue user data in db differs from CHASM with the same clock",
		},
		{
			name: "CHASM empty with the same clock from a stale owner", legacy: userDataChasmTestData(clock(20)), chasm: &persistencespb.TaskQueueUserData{Clock: clock(20)}, dbVersion: 876,
			wantOutcome: "legacy_stale",
		},
		{
			name: "same clock with a fairness change", legacy: fairnessV2(clock(20)), chasm: userDataChasmTestData(clock(20)), dbVersion: 875,
			wantOutcome: "wrote_same_clock", wantWrite: true, warning: "task queue user data in db differs from CHASM with the same clock",
		},
		{
			// A newer owner has written the DB, so this owner's same-clock data may be stale.
			name: "same clock from a stale owner", legacy: fairnessV2(clock(20)), chasm: userDataChasmTestData(clock(20)), dbVersion: 876,
			wantOutcome: "legacy_stale",
		},
		{
			name: "CHASM newer", legacy: userDataChasmTestData(clock(10)), chasm: userDataChasmTestData(clock(20)),
			wantOutcome: "chasm_newer", warning: "task queue user data clock in db is older than CHASM",
		},
		{
			name: "DB clock missing", legacy: userDataChasmTestData(nil), chasm: userDataChasmTestData(clock(20)),
			wantOutcome: "chasm_newer", warning: "task queue user data clock in db is older than CHASM",
		},
		{name: "read fails", legacy: userDataChasmTestData(clock(20)), readErr: serviceerror.NewUnavailable("unavailable"), wantOutcome: "error", wantErr: true},
		{name: "write fails", legacy: userDataChasmTestData(clock(20)), writeErr: serviceerror.NewUnavailable("unavailable"), wantOutcome: "error", wantWrite: true, wantErr: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			client := &userDataChasmTestClient{readErr: testCase.readErr, writeErrs: []error{testCase.writeErr}}
			if testCase.chasm != nil {
				client.response = &chasmtaskqueuepb.GetTaskQueueUserDataResponse{Version: 3, PerType: testCase.chasm.PerType, Clock: testCase.chasm.Clock}
			}
			manager := newUserDataChasmTestManager(t, client)
			if testCase.confirmed {
				manager.chasmMirroredVersion.Store(875)
			}
			store := persistence.NewMockTaskManager(gomock.NewController(t))
			if testCase.dbVersion != 0 {
				store.EXPECT().GetTaskQueueUserData(gomock.Any(), gomock.Any()).Return(&persistence.GetTaskQueueUserDataResponse{
					UserData: &persistencespb.VersionedTaskQueueUserData{Version: testCase.dbVersion},
				}, nil)
			}
			manager.store = store
			metricsHandler := metricstest.NewCaptureHandler()
			capture := metricsHandler.StartCapture()
			t.Cleanup(func() { metricsHandler.StopCapture(capture) })
			manager.metricsHandler = metricsHandler
			logger := testlogger.NewTestLogger(t, testlogger.FailOnExpectedErrorOnly)
			logs := logger.StartCapture()
			manager.logger = logger

			err := manager.mirrorUserDataToChasm(context.Background(), &persistencespb.VersionedTaskQueueUserData{Version: 875, Data: testCase.legacy})

			if testCase.wantErr {
				require.Error(t, err)
				require.Zero(t, manager.chasmMirroredVersion.Load())
			} else {
				require.NoError(t, err)
				require.Equal(t, int64(875), manager.chasmMirroredVersion.Load())
			}
			passes := capture.SnapshotMetric("task_queue_user_data_chasm_mirror_outcomes")
			if testCase.wantOutcome == "" {
				require.Empty(t, passes)
			} else {
				require.Len(t, passes, 1)
				require.Equal(t, testCase.wantOutcome, passes[0].Tags["outcome"])
			}
			_, _, writeCalls := client.snapshot()
			if !testCase.wantWrite {
				require.Zero(t, writeCalls)
			} else {
				require.Equal(t, 1, writeCalls)
				expectedVersion := int64(0)
				if testCase.chasm != nil {
					expectedVersion = 3
				}
				protorequire.ProtoEqual(t, &chasmtaskqueuepb.UpsertTaskQueueUserDataRequest{
					NamespaceId: defaultNamespaceId, TaskQueue: defaultRootTqID, ExpectedVersion: expectedVersion,
					PerType: testCase.legacy.PerType, Clock: testCase.legacy.Clock,
				}, client.writeRequest)
				require.NotSame(t, testCase.legacy.Clock, client.writeRequest.Clock)
			}
			if testCase.warning != "" {
				logs.RequireContains(t, testlogger.CapturedLogPattern{
					Level: testlogger.Warn, Message: testCase.warning,
					Tags: map[string]any{"db-task-queue-user-data": testlogger.AnyTagValue, "chasm-task-queue-user-data": testlogger.AnyTagValue},
				})
			}
		})
	}
}

func TestUserDataCHASMMirrorCannotOverwriteConcurrentWrite(t *testing.T) {
	t.Parallel()
	newerData := userDataChasmTestData(userDataChasmTestClock(30))
	client := &userDataChasmTestClient{
		response: &chasmtaskqueuepb.GetTaskQueueUserDataResponse{Version: 3, PerType: userDataChasmTestData(nil).PerType, Clock: userDataChasmTestClock(10)},
		afterRead: func(c *userDataChasmTestClient) {
			// Another owner mirrors newer data between this owner's read and write.
			c.response = &chasmtaskqueuepb.GetTaskQueueUserDataResponse{Version: 4, PerType: newerData.PerType, Clock: newerData.Clock}
			c.afterRead = nil
		},
	}
	manager := newUserDataChasmTestManager(t, client)
	legacy := &persistencespb.VersionedTaskQueueUserData{Version: 875, Data: userDataChasmTestData(userDataChasmTestClock(20))}

	require.Error(t, manager.mirrorUserDataToChasm(context.Background(), legacy))
	newer := &chasmtaskqueuepb.GetTaskQueueUserDataResponse{Version: 4, PerType: newerData.PerType, Clock: newerData.Clock}
	snapshot, _, _ := client.snapshot()
	protorequire.ProtoEqual(t, newer, snapshot)

	// The retry sees the newer clock and leaves it.
	require.NoError(t, manager.mirrorUserDataToChasm(context.Background(), legacy))
	snapshot, _, writeCalls := client.snapshot()
	require.Equal(t, 1, writeCalls)
	protorequire.ProtoEqual(t, newer, snapshot)
}

// An owner that first sees a legacy version CHASM already has still advances the CHASM version, so a
// slower owner that read CHASM before it cannot then overwrite it with older data at the same clock.
// This holds however the owner learned the version, by its own commit, a load or a refresh.
func TestUserDataCHASMMirrorFencesSlowerOwner(t *testing.T) {
	t.Parallel()
	clock := userDataChasmTestClock(20)
	committed := userDataChasmTestData(clock)
	stale := userDataChasmTestData(clock)
	stale.PerType[int32(enumspb.TASK_QUEUE_TYPE_WORKFLOW)].FairnessState = enumsspb.FAIRNESS_STATE_V2
	client := &userDataChasmTestClient{
		response: &chasmtaskqueuepb.GetTaskQueueUserDataResponse{Version: 3, PerType: committed.PerType, Clock: clock},
	}

	newOwner := newUserDataChasmTestManager(t, client)
	newOwner.store = persistence.NewMockTaskManager(gomock.NewController(t))
	oldOwner := newUserDataChasmTestManager(t, client)
	oldStore := persistence.NewMockTaskManager(gomock.NewController(t))
	// The old owner's data is the latest when it checks, and stale by its retry.
	for _, version := range []int64{875, 876} {
		oldStore.EXPECT().GetTaskQueueUserData(gomock.Any(), gomock.Any()).Return(&persistence.GetTaskQueueUserDataResponse{
			UserData: &persistencespb.VersionedTaskQueueUserData{Version: version},
		}, nil)
	}
	oldOwner.store = oldStore
	// The new owner commits or loads the data CHASM already has, and mirrors it before the old owner writes.
	client.beforeWrite = func() {
		require.NoError(t, newOwner.mirrorUserDataToChasm(context.Background(), &persistencespb.VersionedTaskQueueUserData{Version: 876, Data: committed}))
	}

	oldLegacy := &persistencespb.VersionedTaskQueueUserData{Version: 875, Data: stale}
	require.Error(t, oldOwner.mirrorUserDataToChasm(context.Background(), oldLegacy))
	require.NoError(t, oldOwner.mirrorUserDataToChasm(context.Background(), oldLegacy))
	snapshot, _, writeCalls := client.snapshot()
	require.Equal(t, 2, writeCalls)
	protorequire.ProtoEqual(t, &chasmtaskqueuepb.GetTaskQueueUserDataResponse{Version: 4, PerType: committed.PerType, Clock: clock}, snapshot)
}

// A slow CHASM must not delay queue readiness, legacy writes or cached reads, and the mirror must
// catch up to the latest legacy data once CHASM responds. This runs the production start path.
func TestUserDataCHASMMirrorRunsOffLegacyPath(t *testing.T) {
	t.Parallel()
	controller := gomock.NewController(t)
	opts := defaultTqmTestOpts(controller)
	opts.dbq = newTestUnversionedPhysicalQueueKey(defaultNamespaceId, defaultRootTqID, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 0)
	opts.matchingClientMock.EXPECT().UpdateTaskQueueUserData(gomock.Any(), gomock.Any()).Return(&matchingservice.UpdateTaskQueueUserDataResponse{}, nil).Times(2)
	manager := createUserDataManager(t, controller, opts)
	require.NoError(t, manager.store.UpdateTaskQueueUserData(context.Background(), &persistence.UpdateTaskQueueUserDataRequest{
		NamespaceID: defaultNamespaceId,
		Updates: map[string]*persistence.SingleTaskQueueUserDataUpdate{
			defaultRootTqID: {UserData: &persistencespb.VersionedTaskQueueUserData{Data: userDataChasmTestData(userDataChasmTestClock(20))}},
		},
	}))
	client := &userDataChasmTestClient{
		readEntered: make(chan struct{}, 10), readRelease: make(chan struct{}),
		writeEntered: make(chan struct{}, 10), writeRelease: make(chan struct{}),
	}
	manager.chasmClient = client
	manager.config.WriteUserDataToChasm = func() bool { return true }
	manager.config.GetUserDataInitialRefresh = time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	waitFor := func(entered chan struct{}, what string) {
		select {
		case <-entered:
		case <-ctx.Done():
			require.FailNow(t, "mirror did not "+what)
		}
	}
	// A deadline shorter than any held CHASM call shows the legacy path does not wait for CHASM.
	legacyCtx, legacyCancel := context.WithTimeout(ctx, time.Second)
	defer legacyCancel()
	update := func(wallClock int64) *persistencespb.VersionedTaskQueueUserData {
		_, err := manager.UpdateUserData(legacyCtx, UserDataUpdateOptions{}, func(*persistencespb.TaskQueueUserData) (*persistencespb.TaskQueueUserData, bool, error) {
			return userDataChasmTestData(userDataChasmTestClock(wallClock)), false, nil
		})
		require.NoError(t, err)
		cached, _, err := manager.GetUserData()
		require.NoError(t, err)
		require.Equal(t, wallClock, cached.GetData().GetClock().GetWallClock())
		return cached
	}

	manager.Start()
	defer func() {
		manager.Stop()
		manager.goroGroup.Wait()
	}()
	waitFor(client.readEntered, "read CHASM after the load")
	// The queue is ready and accepts writes while the CHASM read is held.
	require.NoError(t, manager.WaitUntilInitialized(legacyCtx))
	update(30)

	// The load's pass reaches its write, which is also held. Writes and cached reads still proceed.
	close(client.readRelease)
	waitFor(client.writeEntered, "write CHASM after the load")
	latest := update(40)
	require.NoError(t, legacyCtx.Err())

	// The load's pass writes the loaded data, then one more pass covers both updates.
	close(client.writeRelease)
	expected := &chasmtaskqueuepb.GetTaskQueueUserDataResponse{Version: 2, PerType: latest.Data.PerType, Clock: latest.Data.Clock}
	await.RequireTrue(t, func() bool {
		snapshot, _, _ := client.snapshot()
		return snapshot.GetVersion() == expected.Version
	}, 5*time.Second, 10*time.Millisecond)
	snapshot, readCalls, writeCalls := client.snapshot()
	protorequire.ProtoEqual(t, expected, snapshot)
	require.Equal(t, 2, readCalls)
	require.Equal(t, 2, writeCalls)
	await.RequireTrue(t, func() bool { return manager.chasmMirroredVersion.Load() == latest.GetVersion() }, 5*time.Second, 10*time.Millisecond)
}

func TestUserDataCHASMMirrorRetriesFailedPass(t *testing.T) {
	t.Parallel()
	client := &userDataChasmTestClient{writeErrs: []error{serviceerror.NewUnavailable("unavailable")}}
	manager := newUserDataChasmTestManager(t, client)
	manager.store = persistence.NewMockTaskManager(gomock.NewController(t))
	legacy := &persistencespb.VersionedTaskQueueUserData{Version: 7, Data: userDataChasmTestData(userDataChasmTestClock(20))}

	ctx, cancel := context.WithCancel(context.Background())
	mirrorDone := make(chan error, 1)
	go func() { mirrorDone <- manager.mirrorUserDataToChasmLoop(ctx) }()
	manager.lock.Lock()
	manager.setUserDataLocked(legacy)
	manager.lock.Unlock()

	// The first write fails, and the loop retries without another change to the legacy data.
	await.RequireTrue(t, func() bool { return manager.chasmMirroredVersion.Load() == legacy.Version }, 10*time.Second, 10*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-mirrorDone, context.Canceled)
	snapshot, _, writeCalls := client.snapshot()
	require.Equal(t, 2, writeCalls)
	protorequire.ProtoEqual(t, &chasmtaskqueuepb.GetTaskQueueUserDataResponse{Version: 1, PerType: legacy.Data.PerType, Clock: legacy.Data.Clock}, snapshot)
}

// Changes during a retry's backoff wait for it, so an outage is not retried on every change.
func TestUserDataCHASMMirrorBackoffWaitsForChanges(t *testing.T) {
	t.Parallel()
	client := &userDataChasmTestClient{writeErrs: []error{serviceerror.NewUnavailable("unavailable")}}
	manager := newUserDataChasmTestManager(t, client)
	manager.store = persistence.NewMockTaskManager(gomock.NewController(t))
	set := func(version int64) {
		manager.lock.Lock()
		manager.setUserDataLocked(&persistencespb.VersionedTaskQueueUserData{Version: version, Data: userDataChasmTestData(userDataChasmTestClock(version))})
		manager.lock.Unlock()
	}

	ctx, cancel := context.WithCancel(context.Background())
	mirrorDone := make(chan error, 1)
	go func() { mirrorDone <- manager.mirrorUserDataToChasmLoop(ctx) }()
	set(7)
	await.RequireTrue(t, func() bool {
		_, _, writeCalls := client.snapshot()
		return writeCalls == 1
	}, 5*time.Second, time.Millisecond)
	set(8)
	set(9)

	// The retry after the backoff mirrors the latest change in one write.
	await.RequireTrue(t, func() bool { return manager.chasmMirroredVersion.Load() == 9 }, 10*time.Second, 10*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-mirrorDone, context.Canceled)
	client.mu.Lock()
	writeTimes := slices.Clone(client.writeTimes)
	client.mu.Unlock()
	require.Len(t, writeTimes, 2)
	require.GreaterOrEqual(t, writeTimes[1].Sub(writeTimes[0]), userDataChasmMirrorMinRetry*8/10)
	snapshot, _, _ := client.snapshot()
	require.Equal(t, int64(9), snapshot.GetClock().GetWallClock())
}

func TestUserDataCHASMMirrorFlag(t *testing.T) {
	t.Parallel()
	client := &userDataChasmTestClient{}
	manager := newUserDataChasmTestManager(t, client)
	var enabled atomic.Bool
	manager.config.WriteUserDataToChasm = enabled.Load
	manager.store = persistence.NewMockTaskManager(gomock.NewController(t))
	legacy := &persistencespb.VersionedTaskQueueUserData{Version: 7, Data: userDataChasmTestData(userDataChasmTestClock(20))}

	// A change while the flag is off is dropped by the loop and not marked as mirrored.
	manager.lock.Lock()
	manager.setUserDataLocked(legacy)
	manager.lock.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	mirrorDone := make(chan error, 1)
	go func() { mirrorDone <- manager.mirrorUserDataToChasmLoop(ctx) }()
	await.RequireTrue(t, func() bool { return len(manager.chasmMirrorPending) == 0 }, 5*time.Second, 10*time.Millisecond)
	manager.requestChasmMirrorIfBehind()
	require.Empty(t, manager.chasmMirrorPending)

	// Once the flag is on, the next refresh finds the version behind and mirrors it.
	enabled.Store(true)
	manager.requestChasmMirrorIfBehind()
	await.RequireTrue(t, func() bool { return manager.chasmMirroredVersion.Load() == legacy.Version }, 5*time.Second, 10*time.Millisecond)
	manager.requestChasmMirrorIfBehind()
	require.Empty(t, manager.chasmMirrorPending)
	cancel()
	require.ErrorIs(t, <-mirrorDone, context.Canceled)

	// A pass that finds the flag turned off before its write does not write or mark the version.
	client = &userDataChasmTestClient{
		response:  &chasmtaskqueuepb.GetTaskQueueUserDataResponse{Version: 1, PerType: legacy.Data.PerType, Clock: userDataChasmTestClock(10)},
		afterRead: func(*userDataChasmTestClient) { enabled.Store(false) },
	}
	manager.chasmClient = client
	manager.chasmMirroredVersion.Store(0)
	enabled.Store(true)
	require.NoError(t, manager.mirrorUserDataToChasm(context.Background(), legacy))
	_, readCalls, writeCalls := client.snapshot()
	require.Equal(t, 1, readCalls)
	require.Zero(t, writeCalls)
	require.Zero(t, manager.chasmMirroredVersion.Load())
}
