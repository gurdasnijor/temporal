package tests

import (
	"context"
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
	taskqueuespb "go.temporal.io/server/api/taskqueue/v1"
	chasmtaskqueuepb "go.temporal.io/server/chasm/lib/taskqueue/gen/taskqueuepb/v1"
	"go.temporal.io/server/common"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/metrics"
	"go.temporal.io/server/common/persistence"
	"go.temporal.io/server/common/rpc/grpcfaults"
	"go.temporal.io/server/common/testing/await"
	"go.temporal.io/server/common/testing/protorequire"
	"go.temporal.io/server/common/testing/testvars"
	"go.temporal.io/server/tests/testcore"
)

func newTaskQueueUserDataShadowEnv(t *testing.T, mirror bool) (*testcore.TestEnv, *testcore.NamespaceMetricCapture) {
	t.Helper()
	env := newTaskQueueUserDataChasmEnv(t, mirror,
		testcore.WithDynamicConfig(dynamicconfig.MatchingTaskQueueUserDataReadFromChasm, "shadow"))
	return env, env.StartNamespaceMetricCapture()
}

func shadowReadOutcomes(capture *testcore.NamespaceMetricCapture) []string {
	var outcomes []string
	for _, recording := range capture.Metric(metrics.TaskQueueUserDataChasmShadowReadOutcomes.Name()) {
		outcomes = append(outcomes, recording.Tags["outcome"])
	}
	return outcomes
}

// awaitShadowReads waits for the comparisons of the given number of loads. A comparison runs
// after its load reports ready, so tests wait for earlier ones before changing state.
func awaitShadowReads(t *testing.T, capture *testcore.NamespaceMetricCapture, loads int) []string {
	t.Helper()
	await.RequireTrue(t, func() bool { return len(shadowReadOutcomes(capture)) >= loads }, 10*time.Second, 20*time.Millisecond)
	outcomes := shadowReadOutcomes(capture)
	require.Len(t, outcomes, loads)
	return outcomes
}

// requireShadowReadOutcome cold loads the root partition after priorLoads earlier loads and
// requires that the load served the legacy user data and recorded the given comparison outcome.
func requireShadowReadOutcome(t *testing.T, env *testcore.TestEnv, capture *testcore.NamespaceMetricCapture, taskQueue string, priorLoads int, outcome string) {
	t.Helper()
	unloadTaskQueueUserData(t, env, taskQueue)
	response, err := env.GetTestCluster().MatchingClient().GetTaskQueueUserData(testcore.NewContext(t.Context()), &matchingservice.GetTaskQueueUserDataRequest{
		NamespaceId: env.NamespaceID().String(), TaskQueue: taskQueue, TaskQueueType: enumspb.TASK_QUEUE_TYPE_WORKFLOW,
	})
	require.NoError(t, err)
	db := readTaskQueueUserDataFromDB(t, env, taskQueue)
	require.Equal(t, db.GetVersion(), response.GetUserData().GetVersion())
	protorequire.ProtoEqual(t, db.GetData(), response.GetUserData().GetData())
	require.Equal(t, outcome, awaitShadowReads(t, capture, priorLoads+1)[priorLoads])
}

func TestTaskQueueUserDataShadowReadMatch(t *testing.T) {
	t.Parallel()
	env, capture := newTaskQueueUserDataShadowEnv(t, true)
	taskQueue := testvars.New(t).TaskQueue().GetName()
	updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 1)
	updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_ACTIVITY, 2)

	requireShadowReadOutcome(t, env, capture, taskQueue, 1, "match")
}

// A CHASM version far from the DB version must not register as a difference.
func TestTaskQueueUserDataShadowReadIgnoresVersions(t *testing.T) {
	t.Parallel()
	env, capture := newTaskQueueUserDataShadowEnv(t, false)
	taskQueue := testvars.New(t).TaskQueue().GetName()
	for weight := range 4 {
		updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, float32(weight+1))
	}
	awaitShadowReads(t, capture, 1)
	env.OverrideDynamicConfig(dynamicconfig.MatchingTaskQueueUserDataWriteToChasm, true)
	coldReloadTaskQueueUserData(t, env, taskQueue)
	require.NotEqual(t, readTaskQueueUserDataFromDB(t, env, taskQueue).GetVersion(), readTaskQueueUserDataFromChasm(t, env, taskQueue).GetVersion())

	requireShadowReadOutcome(t, env, capture, taskQueue, 2, "match")
}

func TestTaskQueueUserDataShadowReadMissing(t *testing.T) {
	t.Parallel()
	env, capture := newTaskQueueUserDataShadowEnv(t, false)
	taskQueue := testvars.New(t).TaskQueue().GetName()
	updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 1)

	requireShadowReadOutcome(t, env, capture, taskQueue, 1, "missing")
}

func TestTaskQueueUserDataShadowReadPayloadMismatch(t *testing.T) {
	t.Parallel()
	env, capture := newTaskQueueUserDataShadowEnv(t, true)
	taskQueue := testvars.New(t).TaskQueue().GetName()
	updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 1)
	// A fairness state update changes the payload without advancing the clock, so load-time
	// repair keeps the stale CHASM payload once the mirror has missed it.
	env.OverrideDynamicConfig(dynamicconfig.MatchingTaskQueueUserDataWriteToChasm, false)
	updateTaskQueueFairnessState(t, env, taskQueue, enumsspb.FAIRNESS_STATE_V2)
	env.OverrideDynamicConfig(dynamicconfig.MatchingTaskQueueUserDataWriteToChasm, true)

	requireShadowReadOutcome(t, env, capture, taskQueue, 1, "payload_mismatch")
}

func TestTaskQueueUserDataShadowReadClockMismatch(t *testing.T) {
	t.Parallel()
	env, capture := newTaskQueueUserDataShadowEnv(t, false)
	taskQueue := testvars.New(t).TaskQueue().GetName()
	updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 1)
	db := readTaskQueueUserDataFromDB(t, env, taskQueue)
	clock := common.CloneProto(db.Data.Clock)
	clock.WallClock++
	_, err := env.GetTestCluster().TaskQueueUserDataClient().UpsertTaskQueueUserData(testcore.NewContext(t.Context()), &chasmtaskqueuepb.UpsertTaskQueueUserDataRequest{
		NamespaceId: env.NamespaceID().String(), TaskQueue: taskQueue, PerType: db.Data.PerType, Clock: clock,
	})
	require.NoError(t, err)

	requireShadowReadOutcome(t, env, capture, taskQueue, 1, "clock_mismatch")
}

func TestTaskQueueUserDataShadowReadError(t *testing.T) {
	t.Parallel()
	env, capture := newTaskQueueUserDataShadowEnv(t, false)
	taskQueue := testvars.New(t).TaskQueue().GetName()
	updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 1)
	awaitShadowReads(t, capture, 1)
	scope := grpcfaults.Scope{NamespaceID: env.NamespaceID(), NamespaceName: env.Namespace()}
	unregister := env.GetTestCluster().Host().GetGRPCFaultGenerator().RegisterRequestCallback(scope, func(_ context.Context, _ string, req any) *grpcfaults.Outcome {
		if _, ok := req.(*chasmtaskqueuepb.GetTaskQueueUserDataRequest); ok {
			return &grpcfaults.Outcome{Error: serviceerror.NewInternal("injected CHASM read failure")}
		}
		return nil
	})
	t.Cleanup(unregister)

	requireShadowReadOutcome(t, env, capture, taskQueue, 1, "read_error")
}

// A legacy write that lands while CHASM is being read makes the two snapshots incomparable, so
// the comparison must not report it as drift.
func TestTaskQueueUserDataShadowReadLegacyChanged(t *testing.T) {
	t.Parallel()
	env, capture := newTaskQueueUserDataShadowEnv(t, false)
	taskQueue := testvars.New(t).TaskQueue().GetName()
	updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 1)
	awaitShadowReads(t, capture, 1)
	readStarted := make(chan struct{}, 1)
	releaseRead := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseRead) })
	defer release()
	interceptNamespaceRequests(t, env, func(req any) {
		if _, ok := req.(*chasmtaskqueuepb.GetTaskQueueUserDataRequest); ok {
			select {
			case readStarted <- struct{}{}:
				<-releaseRead
			default:
			}
		}
	})

	coldReloadTaskQueueUserData(t, env, taskQueue)
	select {
	case <-readStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("shadow read was not attempted")
	}
	updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 2)
	release()

	require.Equal(t, "legacy_changed", awaitShadowReads(t, capture, 2)[1])
}

// With the default read mode, loads make no CHASM reads and record no comparison.
func TestTaskQueueUserDataShadowReadDisabledByDefault(t *testing.T) {
	t.Parallel()
	env := newTaskQueueUserDataChasmEnv(t, false)
	taskQueue := testvars.New(t).TaskQueue().GetName()
	updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 1)
	var chasmReads atomic.Int32
	interceptNamespaceRequests(t, env, func(req any) {
		if _, ok := req.(*chasmtaskqueuepb.GetTaskQueueUserDataRequest); ok {
			chasmReads.Add(1)
		}
	})
	capture := env.StartNamespaceMetricCapture()

	coldReloadTaskQueueUserData(t, env, taskQueue)
	// Wait for the comparison from a second load in shadow mode and require that it is the only one.
	env.OverrideDynamicConfig(dynamicconfig.MatchingTaskQueueUserDataReadFromChasm, "shadow")
	coldReloadTaskQueueUserData(t, env, taskQueue)

	require.Equal(t, []string{"missing"}, awaitShadowReads(t, capture, 1))
	require.Equal(t, int32(1), chasmReads.Load())
}
func unloadTaskQueueUserData(t *testing.T, env *testcore.TestEnv, taskQueue string) {
	t.Helper()
	_, err := env.GetTestCluster().MatchingClient().ForceUnloadTaskQueuePartition(testcore.NewContext(t.Context()), &matchingservice.ForceUnloadTaskQueuePartitionRequest{
		NamespaceId:        env.NamespaceID().String(),
		TaskQueuePartition: &taskqueuespb.TaskQueuePartition{TaskQueue: taskQueue, TaskQueueType: enumspb.TASK_QUEUE_TYPE_WORKFLOW},
	})
	require.NoError(t, err)
}

func coldReloadTaskQueueUserData(t *testing.T, env *testcore.TestEnv, taskQueue string) {
	t.Helper()
	unloadTaskQueueUserData(t, env, taskQueue)
	_, err := env.GetTestCluster().MatchingClient().GetTaskQueueUserData(testcore.NewContext(t.Context()), &matchingservice.GetTaskQueueUserDataRequest{
		NamespaceId: env.NamespaceID().String(), TaskQueue: taskQueue, TaskQueueType: enumspb.TASK_QUEUE_TYPE_WORKFLOW,
	})
	require.NoError(t, err)
}

func updateTaskQueueFairnessState(t *testing.T, env *testcore.TestEnv, taskQueue string, state enumsspb.FairnessState) {
	t.Helper()
	_, err := env.GetTestCluster().MatchingClient().UpdateFairnessState(testcore.NewContext(t.Context()), &matchingservice.UpdateFairnessStateRequest{
		NamespaceId: env.NamespaceID().String(), TaskQueue: taskQueue,
		TaskQueueType: enumspb.TASK_QUEUE_TYPE_WORKFLOW, FairnessState: state,
	})
	require.NoError(t, err)
}

// interceptNamespaceRequests runs fn before each gRPC handler for requests in this test's namespace.
func interceptNamespaceRequests(t *testing.T, env *testcore.TestEnv, fn func(req any)) {
	t.Helper()
	scope := grpcfaults.Scope{NamespaceID: env.NamespaceID(), NamespaceName: env.Namespace()}
	unregister := env.GetTestCluster().Host().GetGRPCFaultGenerator().RegisterRequestCallback(scope, func(_ context.Context, _ string, req any) *grpcfaults.Outcome {
		fn(req)
		return nil
	})
	t.Cleanup(unregister)
}

func readTaskQueueUserDataFromChasm(t *testing.T, env *testcore.TestEnv, taskQueue string) *chasmtaskqueuepb.GetTaskQueueUserDataResponse {
	t.Helper()
	snapshot, err := env.GetTestCluster().TaskQueueUserDataClient().GetTaskQueueUserData(testcore.NewContext(t.Context()), taskQueueUserDataSnapshotRequest(env, taskQueue))
	require.NoError(t, err)
	return snapshot
}

func TestTaskQueueUserDataShadowDoesNotDelayRefresh(t *testing.T) {
	t.Parallel()
	env := newTaskQueueUserDataChasmEnv(t, false, testcore.WithDedicatedCluster(),
		testcore.WithDynamicConfig(dynamicconfig.MatchingGetUserDataRefresh, 100*time.Millisecond))
	queue := testvars.New(t).TaskQueue().GetName()
	updateTaskQueueUserDataConfig(t, env, queue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 1)
	row := readTaskQueueUserDataFromDB(t, env, queue)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	interceptNamespaceRequests(t, env, func(req any) {
		if r, ok := req.(*chasmtaskqueuepb.GetTaskQueueUserDataRequest); ok && r.TaskQueue == queue {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
		}
	})
	env.OverrideDynamicConfig(dynamicconfig.MatchingTaskQueueUserDataReadFromChasm, "shadow")
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("shadow read did not start")
	}

	ctx := testcore.NewContext(t.Context())
	row.Data.PerType[int32(enumspb.TASK_QUEUE_TYPE_WORKFLOW)].FairnessState = enumsspb.FAIRNESS_STATE_V2
	require.NoError(t, env.GetTestCluster().TestBase().TaskMgr.UpdateTaskQueueUserData(ctx, &persistence.UpdateTaskQueueUserDataRequest{
		NamespaceID: env.NamespaceID().String(), Updates: map[string]*persistence.SingleTaskQueueUserDataUpdate{queue: {UserData: row}},
	}))
	await.Require(t.Context(), t, func(t *await.T) {
		r, err := env.GetTestCluster().MatchingClient().GetTaskQueueUserData(t.Context(), &matchingservice.GetTaskQueueUserDataRequest{
			NamespaceId: env.NamespaceID().String(), TaskQueue: queue, TaskQueueType: enumspb.TASK_QUEUE_TYPE_WORKFLOW,
		})
		require.NoError(t, err)
		require.Equal(t, row.Version+1, r.GetUserData().GetVersion())
		protorequire.ProtoEqual(t, row.Data, r.GetUserData().GetData())
	}, 2*time.Second, 20*time.Millisecond)
}

func TestTaskQueueUserDataShadowEmptyChildClock(t *testing.T) {
	t.Parallel()
	env := newTaskQueueUserDataChasmEnv(t, false)
	queue := testvars.New(t).TaskQueue().GetName()
	env.OverrideDynamicConfig(dynamicconfig.MatchingTaskQueueUserDataReadFromChasm, []dynamicconfig.ConstrainedValue{{
		Constraints: dynamicconfig.Constraints{TaskQueueName: queue}, Value: "shadow",
	}})
	capture := env.StartNamespaceMetricCapture()
	coldReloadTaskQueueUserData(t, env, queue+"-excluded")
	coldReloadTaskQueueUserData(t, env, queue)
	require.Equal(t, []string{"match"}, awaitShadowReads(t, capture, 1))
	_, err := env.GetTestCluster().TaskQueueUserDataClient().UpsertTaskQueueUserData(testcore.NewContext(t.Context()), &chasmtaskqueuepb.UpsertTaskQueueUserDataRequest{
		NamespaceId: env.NamespaceID().String(), TaskQueue: queue,
		PerType: map[int32]*persistencespb.TaskQueueTypeUserData{1: {}},
		Clock:   &clockspb.HybridLogicalClock{WallClock: 1},
	})
	require.NoError(t, err)
	require.Empty(t, readTaskQueueUserDataFromChasm(t, env, queue).PerType)
	coldReloadTaskQueueUserData(t, env, queue)
	require.Equal(t, []string{"match", "clock_mismatch"}, awaitShadowReads(t, capture, 2))
}
