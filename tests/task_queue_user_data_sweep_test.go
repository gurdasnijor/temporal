package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/server/api/adminservice/v1"
	enumsspb "go.temporal.io/server/api/enums/v1"
	"go.temporal.io/server/api/matchingservice/v1"
	taskqueuespb "go.temporal.io/server/api/taskqueue/v1"
	chasmtaskqueuepb "go.temporal.io/server/chasm/lib/taskqueue/gen/taskqueuepb/v1"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/persistence"
	"go.temporal.io/server/common/testing/protorequire"
	"go.temporal.io/server/common/testing/testvars"
	"go.temporal.io/server/tests/testcore"
	"go.temporal.io/server/tools/tdbg"
	"go.temporal.io/server/tools/tdbg/tdbgtest"
)

type taskQueueUserDataSweepReport struct {
	Namespace  string
	Scanned    int
	Skipped    int
	Loaded     int
	Verified   int
	Failed     int
	Mismatched int
	Complete   bool
	Failure    *struct {
		TaskQueue  string
		Error      string
		Comparison struct {
			State              string
			DifferingFields    []string
			NamespaceID        string
			ChasmArchetype     string
			ChasmBusinessID    string
			PartitionWasLoaded bool
			Chasm              json.RawMessage
		}
	}
}

func runTaskQueueCommand(t *testing.T, env *testcore.TestEnv, args ...string) ([]byte, error) {
	t.Helper()
	var out bytes.Buffer
	err := tdbgtest.NewCliApp(func(params *tdbg.Params) {
		params.ClientFactory = tdbg.NewClientFactory(tdbg.WithFrontendAddress(env.FrontendGRPCAddress()))
		params.Writer = &out
		params.ErrWriter = &out
	}).RunContext(testcore.NewContext(t.Context()), append([]string{"tdbg", "taskqueue"}, args...))
	return out.Bytes(), err
}

func runTaskQueueUserDataSweep(t *testing.T, env *testcore.TestEnv, pageSize int) (*taskQueueUserDataSweepReport, error) {
	t.Helper()
	out, err := runTaskQueueCommand(t, env, "sweep-user-data", "--"+tdbg.FlagNamespace, env.Namespace().String(), "--"+tdbg.FlagPageSize, fmt.Sprint(pageSize))
	report := &taskQueueUserDataSweepReport{}
	require.NoError(t, json.Unmarshal(out, report), string(out))
	return report, err
}

func TestTaskQueueUserDataSweepReportsInventoryFailure(t *testing.T) {
	t.Parallel()
	env := newTaskQueueUserDataChasmEnv(t, true)
	out, err := runTaskQueueCommand(t, env, "sweep-user-data", "--"+tdbg.FlagNamespace, env.Namespace().String()+"-absent")
	require.Error(t, err)
	var report taskQueueUserDataSweepReport
	require.NoError(t, json.Unmarshal(out, &report))
	require.False(t, report.Complete)
	require.Equal(t, 1, report.Failed)
	require.NotNil(t, report.Failure)
	require.Contains(t, report.Failure.Error, "unable to list")
}

func TestTaskQueueUserDataSweepPopulatesColdFamilies(t *testing.T) {
	t.Parallel()
	env := newTaskQueueUserDataChasmEnv(t, false)
	tv := testvars.New(t)

	const families = 5
	taskQueues := make([]string, families)
	for i := range taskQueues {
		taskQueues[i] = tv.WithTaskQueueNumber(i).TaskQueue().GetName()
		updateTaskQueueUserDataConfig(t, env, taskQueues[i], enumspb.TASK_QUEUE_TYPE_WORKFLOW, float32(i+1))
		updateTaskQueueUserDataConfig(t, env, taskQueues[i], enumspb.TASK_QUEUE_TYPE_ACTIVITY, float32(i+2))
	}
	// A family whose only per-type payload is an empty message holds no migrated data.
	emptyTaskQueue := tv.WithTaskQueueNumber(families).TaskQueue().GetName()
	updateTaskQueueFairnessState(t, env, emptyTaskQueue, enumsspb.FAIRNESS_STATE_UNSPECIFIED)

	client := env.GetTestCluster().TaskQueueUserDataClient()
	for _, taskQueue := range append(taskQueues, emptyTaskQueue) {
		_, err := client.GetTaskQueueUserData(testcore.NewContext(t.Context()), taskQueueUserDataSnapshotRequest(env, taskQueue))
		require.ErrorAs(t, err, new(*serviceerror.NotFound))
		unloadTaskQueueUserData(t, env, taskQueue)
	}
	env.OverrideDynamicConfig(dynamicconfig.MatchingTaskQueueUserDataWriteToChasm, true)

	want := &taskQueueUserDataSweepReport{
		Namespace: env.Namespace().String(),
		Scanned:   families + 1, Skipped: 1, Loaded: families, Verified: families, Complete: true,
	}
	report, err := runTaskQueueUserDataSweep(t, env, 2)
	require.NoError(t, err)
	require.Equal(t, want, report)

	for _, taskQueue := range taskQueues {
		db := readTaskQueueUserDataFromDB(t, env, taskQueue)
		snapshot := readTaskQueueUserDataFromChasm(t, env, taskQueue)
		require.Equal(t, int64(1), snapshot.Version)
		protorequire.ProtoEqual(t, db.Data.Clock, snapshot.Clock)
		require.Len(t, snapshot.PerType, 2)
		for taskQueueType, data := range db.Data.PerType {
			protorequire.ProtoEqual(t, data, snapshot.PerType[taskQueueType])
		}
	}
	_, err = client.GetTaskQueueUserData(testcore.NewContext(t.Context()), taskQueueUserDataSnapshotRequest(env, emptyTaskQueue))
	require.ErrorAs(t, err, new(*serviceerror.NotFound))

	// A rerun finds the same state and leaves CHASM untouched.
	report, err = runTaskQueueUserDataSweep(t, env, 100)
	require.NoError(t, err)
	require.Equal(t, want, report)
	for _, taskQueue := range taskQueues {
		require.Equal(t, int64(1), readTaskQueueUserDataFromChasm(t, env, taskQueue).Version)
	}
}

func TestTaskQueueUserDataSweepStopsAtMissingUserData(t *testing.T) {
	t.Parallel()
	env := newTaskQueueUserDataChasmEnv(t, false)
	tv := testvars.New(t)

	taskQueues := []string{tv.WithTaskQueueNumber(0).TaskQueue().GetName(), tv.WithTaskQueueNumber(1).TaskQueue().GetName()}
	for _, taskQueue := range taskQueues {
		updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 1)
	}
	// The partitions stay loaded, so enabling the write gate does not populate CHASM.
	env.OverrideDynamicConfig(dynamicconfig.MatchingTaskQueueUserDataWriteToChasm, true)

	report, err := runTaskQueueUserDataSweep(t, env, 100)
	require.Error(t, err)
	require.Equal(t, 1, report.Scanned)
	require.Equal(t, 1, report.Loaded)
	require.Equal(t, 1, report.Failed)
	require.Zero(t, report.Verified)
	require.Zero(t, report.Mismatched)
	require.False(t, report.Complete)
	require.NotNil(t, report.Failure)
	require.Contains(t, taskQueues, report.Failure.TaskQueue)
	comparison := report.Failure.Comparison
	require.Equal(t, "TASK_QUEUE_USER_DATA_MIGRATION_STATE_MISSING", comparison.State)
	require.Equal(t, env.NamespaceID().String(), comparison.NamespaceID)
	require.Equal(t, "taskQueue.taskQueue", comparison.ChasmArchetype)
	require.Equal(t, report.Failure.TaskQueue, comparison.ChasmBusinessID)
	require.True(t, comparison.PartitionWasLoaded)
	require.Empty(t, comparison.Chasm)

	// The sweep never writes to CHASM itself.
	client := env.GetTestCluster().TaskQueueUserDataClient()
	for _, taskQueue := range taskQueues {
		_, err := client.GetTaskQueueUserData(testcore.NewContext(t.Context()), taskQueueUserDataSnapshotRequest(env, taskQueue))
		require.ErrorAs(t, err, new(*serviceerror.NotFound))
	}

	// Once the partitions reload, the normal load path populates CHASM and the rerun passes.
	for _, taskQueue := range taskQueues {
		unloadTaskQueueUserData(t, env, taskQueue)
	}
	report, err = runTaskQueueUserDataSweep(t, env, 100)
	require.NoError(t, err)
	require.Equal(t, &taskQueueUserDataSweepReport{
		Namespace: env.Namespace().String(), Scanned: 2, Loaded: 2, Verified: 2, Complete: true,
	}, report)
}

func TestTaskQueueUserDataSweepStopsAtStableMismatch(t *testing.T) {
	t.Parallel()
	env := newTaskQueueUserDataChasmEnv(t, true)
	taskQueue := testvars.New(t).TaskQueue().GetName()

	updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 1)
	updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_ACTIVITY, 1)
	// A legacy write the mirror misses, without an HLC change, is not repaired by a reload.
	env.OverrideDynamicConfig(dynamicconfig.MatchingTaskQueueUserDataWriteToChasm, false)
	updateTaskQueueFairnessState(t, env, taskQueue, enumsspb.FAIRNESS_STATE_V2)
	env.OverrideDynamicConfig(dynamicconfig.MatchingTaskQueueUserDataWriteToChasm, true)
	unloadTaskQueueUserData(t, env, taskQueue)
	chasmBefore := readTaskQueueUserDataFromChasm(t, env, taskQueue)

	report, err := runTaskQueueUserDataSweep(t, env, 100)
	require.Error(t, err)
	require.Equal(t, 1, report.Scanned)
	require.Equal(t, 1, report.Loaded)
	require.Equal(t, 1, report.Failed)
	require.Equal(t, 1, report.Mismatched)
	require.Zero(t, report.Verified)
	require.False(t, report.Complete)
	require.Equal(t, taskQueue, report.Failure.TaskQueue)
	comparison := report.Failure.Comparison
	require.Equal(t, "TASK_QUEUE_USER_DATA_MIGRATION_STATE_MISMATCH", comparison.State)
	require.Equal(t, []string{"per_type[1]"}, comparison.DifferingFields)
	require.False(t, comparison.PartitionWasLoaded)
	protorequire.ProtoEqual(t, chasmBefore, readTaskQueueUserDataFromChasm(t, env, taskQueue))
}

func TestTaskQueueUserDataSweepDetectsStaleMatchingCache(t *testing.T) {
	t.Parallel()
	env := newTaskQueueUserDataChasmEnv(t, true)
	taskQueue := testvars.New(t).TaskQueue().GetName()
	updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 1)
	db := readTaskQueueUserDataFromDB(t, env, taskQueue)
	db.Data.PerType[int32(enumspb.TASK_QUEUE_TYPE_WORKFLOW)].FairnessState = enumsspb.FAIRNESS_STATE_V2
	err := env.GetTestCluster().TestBase().TaskMgr.UpdateTaskQueueUserData(t.Context(), &persistence.UpdateTaskQueueUserDataRequest{
		NamespaceID: env.NamespaceID().String(),
		Updates:     map[string]*persistence.SingleTaskQueueUserDataUpdate{taskQueue: {UserData: db}},
	})
	require.NoError(t, err)
	report, err := runTaskQueueUserDataSweep(t, env, 100)
	require.Error(t, err)
	require.Equal(t, 1, report.Mismatched)
	require.True(t, report.Failure.Comparison.PartitionWasLoaded)
	require.Equal(t, []string{"per_type[1]"}, report.Failure.Comparison.DifferingFields)
	out, err := runTaskQueueCommand(t, env, "verify-user-data-migration", "--"+tdbg.FlagNamespace, env.Namespace().String(), "--"+tdbg.FlagTaskQueue, taskQueue)
	require.Error(t, err)
	require.Contains(t, string(out), "TASK_QUEUE_USER_DATA_MIGRATION_STATE_MISMATCH")
}

func TestTaskQueueUserDataSweepDuringConcurrentDualWrites(t *testing.T) {
	t.Parallel()
	env := newTaskQueueUserDataChasmEnv(t, true)
	tv := testvars.New(t)
	taskQueues := []string{tv.WithTaskQueueNumber(0).TaskQueue().GetName(), tv.WithTaskQueueNumber(1).TaskQueue().GetName()}
	for _, taskQueue := range taskQueues {
		updateTaskQueueUserDataConfig(t, env, taskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, 1)
	}

	ctx, cancel := context.WithCancel(testcore.NewContext(t.Context()))
	var writes atomic.Int32
	writersDone := make(chan struct{}, len(taskQueues))
	for _, taskQueue := range taskQueues {
		go func() {
			count := 0
			defer func() { writersDone <- struct{}{} }()
			// Leave a gap between updates: verification needs one legacy version to hold across
			// its bracketed CHASM read, and the root partition serves no reads during an update.
			ticker := time.NewTicker(150 * time.Millisecond)
			defer ticker.Stop()
			for ctx.Err() == nil {
				select {
				case <-ticker.C:
				case <-ctx.Done():
					return
				}
				_, err := env.FrontendClient().UpdateTaskQueueConfig(ctx, &workflowservice.UpdateTaskQueueConfigRequest{
					Namespace: env.Namespace().String(), TaskQueue: taskQueue, TaskQueueType: enumspb.TASK_QUEUE_TYPE_WORKFLOW,
					SetFairnessWeightOverrides: map[string]float32{"priority": float32(count + 2)},
				})
				if err == nil {
					count++
					writes.Add(1)
				}
			}
		}()
	}

	// Sweep until enough writes have landed for the sweeps to have overlapped them.
	const minSweeps, minWrites = 20, 6
	deadline := time.Now().Add(30 * time.Second)
	sweeps := 0
	for ; sweeps < minSweeps || writes.Load() < minWrites; sweeps++ {
		require.True(t, time.Now().Before(deadline), "only %d writes landed", writes.Load())
		report, err := runTaskQueueUserDataSweep(t, env, 1)
		require.NoError(t, err, "%+v", report.Failure)
		require.Equal(t, &taskQueueUserDataSweepReport{
			Namespace: env.Namespace().String(), Scanned: 2, Loaded: 2, Verified: 2, Complete: true,
		}, report)
	}
	cancel()
	for range taskQueues {
		<-writersDone
	}
	t.Logf("%d sweeps ran alongside %d dual writes", sweeps, writes.Load())

	// The concurrent updates are all in CHASM.
	for _, taskQueue := range taskQueues {
		db := readTaskQueueUserDataFromDB(t, env, taskQueue)
		snapshot := readTaskQueueUserDataFromChasm(t, env, taskQueue)
		require.Equal(t, db.Version, snapshot.Version)
		protorequire.ProtoEqual(t, db.Data.Clock, snapshot.Clock)
		protorequire.ProtoEqual(t, db.Data.PerType[int32(enumspb.TASK_QUEUE_TYPE_WORKFLOW)], snapshot.PerType[int32(enumspb.TASK_QUEUE_TYPE_WORKFLOW)])
	}
}

func TestTaskQueueUserDataVerifyMigrationRejectsPartitionName(t *testing.T) {
	t.Parallel()
	env := newTaskQueueUserDataChasmEnv(t, true)
	_, err := env.AdminClient().VerifyTaskQueueUserDataMigration(testcore.NewContext(t.Context()), &adminservice.VerifyTaskQueueUserDataMigrationRequest{
		Namespace: env.Namespace().String(), TaskQueue: "/_sys/" + testvars.New(t).TaskQueue().GetName() + "/1",
	})
	require.ErrorAs(t, err, new(*serviceerror.InvalidArgument))
}

func unloadTaskQueueUserData(t *testing.T, env *testcore.TestEnv, taskQueue string) {
	t.Helper()
	_, err := env.GetTestCluster().MatchingClient().ForceUnloadTaskQueuePartition(testcore.NewContext(t.Context()), &matchingservice.ForceUnloadTaskQueuePartitionRequest{
		NamespaceId:        env.NamespaceID().String(),
		TaskQueuePartition: &taskqueuespb.TaskQueuePartition{TaskQueue: taskQueue, TaskQueueType: enumspb.TASK_QUEUE_TYPE_WORKFLOW},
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

func readTaskQueueUserDataFromChasm(t *testing.T, env *testcore.TestEnv, taskQueue string) *chasmtaskqueuepb.GetTaskQueueUserDataResponse {
	t.Helper()
	snapshot, err := env.GetTestCluster().TaskQueueUserDataClient().GetTaskQueueUserData(testcore.NewContext(t.Context()), taskQueueUserDataSnapshotRequest(env, taskQueue))
	require.NoError(t, err)
	return snapshot
}
