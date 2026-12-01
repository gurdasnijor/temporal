package migration

import (
	"context"
	"errors"
	"slices"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	enumsspb "go.temporal.io/server/api/enums/v1"
	"go.temporal.io/server/api/matchingservice/v1"
	persistencespb "go.temporal.io/server/api/persistence/v1"
	"go.temporal.io/server/chasm/lib/taskqueue/gen/taskqueuepb/v1"
	"go.temporal.io/server/common"
)

const (
	verifyAttempts = 4
	verifyBackoff  = 250 * time.Millisecond
)

type (
	// Verifier compares one task queue family's legacy user data, read through the root
	// partition in Matching, with the UserData component of its CHASM execution. It only reads:
	// CHASM is populated by the load that the Matching read triggers.
	Verifier struct {
		matchingClient matchingservice.MatchingServiceClient
		chasmClient    taskqueuepb.TaskQueueUserDataServiceClient
	}

	// Result is the outcome of verifying one task queue family.
	Result struct {
		State           enumsspb.TaskQueueUserDataMigrationState
		DifferingFields []string
		// Legacy is the user data the root partition served. Nil when the family has none.
		Legacy *persistencespb.VersionedTaskQueueUserData
		// Chasm is the CHASM snapshot. Nil when the execution or its UserData component is missing.
		Chasm *taskqueuepb.GetTaskQueueUserDataResponse
		// PartitionWasLoaded is whether the root partition was loaded before verification.
		PartitionWasLoaded bool
	}
)

func NewVerifier(
	matchingClient matchingservice.MatchingServiceClient,
	chasmClient taskqueuepb.TaskQueueUserDataServiceClient,
) *Verifier {
	return &Verifier{matchingClient: matchingClient, chasmClient: chasmClient}
}

// Verify returns a mismatch or missing result only when it is stable: the same result was seen
// twice against one legacy version, each time with the CHASM read bracketed by legacy reads that
// returned that version. This keeps a mirror write that is still in flight from being reported
// as drift. If legacy user data keeps changing, it returns an Unavailable error.
func (v *Verifier) Verify(ctx context.Context, namespaceID string, taskQueue string) (*Result, error) {
	wasLoaded, err := v.partitionLoaded(ctx, namespaceID, taskQueue)
	if err != nil {
		return nil, err
	}

	var previous *Result
	for attempt := range verifyAttempts {
		if attempt > 0 {
			if err := sleep(ctx, verifyBackoff); err != nil {
				return nil, err
			}
		}
		result, err := v.verifyOnce(ctx, namespaceID, taskQueue)
		if err != nil {
			return nil, err
		}
		if result == nil {
			// Legacy user data changed around the CHASM read.
			previous = nil
			continue
		}
		result.PartitionWasLoaded = wasLoaded
		if result.State == enumsspb.TASK_QUEUE_USER_DATA_MIGRATION_STATE_MATCH {
			return result, nil
		}
		if previous != nil &&
			previous.State == result.State &&
			previous.Legacy.GetVersion() == result.Legacy.GetVersion() &&
			slices.Equal(previous.DifferingFields, result.DifferingFields) {
			return result, nil
		}
		previous = result
	}
	return nil, serviceerror.NewUnavailable("task queue user data kept changing during verification")
}

// verifyOnce returns nil without an error when legacy user data changed around the CHASM read.
func (v *Verifier) verifyOnce(ctx context.Context, namespaceID string, taskQueue string) (*Result, error) {
	before, err := v.readLegacy(ctx, namespaceID, taskQueue, false)
	if err != nil {
		return nil, err
	}
	snapshot, err := v.chasmClient.GetTaskQueueUserData(ctx, &taskqueuepb.GetTaskQueueUserDataRequest{
		NamespaceId: namespaceID,
		TaskQueue:   taskQueue,
	})
	if common.IsNotFoundError(err) {
		snapshot = nil
	} else if err != nil {
		return nil, err
	}
	after, err := v.readLegacy(ctx, namespaceID, taskQueue, false)
	if err != nil {
		return nil, err
	}
	if before.GetVersion() != after.GetVersion() {
		return nil, nil
	}

	result := &Result{Legacy: before, Chasm: snapshot}
	switch {
	case !HasMigratedData(before.GetData()):
		// The root partition also returns no user data while it is closing; the retry in Verify
		// covers that because an empty result is only accepted when it repeats.
		result.State = enumsspb.TASK_QUEUE_USER_DATA_MIGRATION_STATE_EMPTY
	case snapshot == nil:
		result.State = enumsspb.TASK_QUEUE_USER_DATA_MIGRATION_STATE_MISSING
	default:
		result.DifferingFields = DifferingFields(before.GetData(), snapshot)
		if len(result.DifferingFields) == 0 {
			result.State = enumsspb.TASK_QUEUE_USER_DATA_MIGRATION_STATE_MATCH
		} else {
			result.State = enumsspb.TASK_QUEUE_USER_DATA_MIGRATION_STATE_MISMATCH
		}
	}
	return result, nil
}

func (v *Verifier) partitionLoaded(ctx context.Context, namespaceID string, taskQueue string) (bool, error) {
	_, err := v.readLegacy(ctx, namespaceID, taskQueue, true)
	if _, ok := errors.AsType[*serviceerror.FailedPrecondition](err); ok {
		return false, nil
	}
	return err == nil, err
}

// readLegacy reads the family's user data from the workflow root partition, which owns it and
// returns every task queue type. Unless onlyIfLoaded is set, this loads the partition.
func (v *Verifier) readLegacy(
	ctx context.Context,
	namespaceID string,
	taskQueue string,
	onlyIfLoaded bool,
) (*persistencespb.VersionedTaskQueueUserData, error) {
	response, err := v.matchingClient.GetTaskQueueUserData(ctx, &matchingservice.GetTaskQueueUserDataRequest{
		NamespaceId:                   namespaceID,
		TaskQueue:                     taskQueue,
		TaskQueueType:                 enumspb.TASK_QUEUE_TYPE_WORKFLOW,
		LastKnownEphemeralDataVersion: -1,
		OnlyIfLoaded:                  onlyIfLoaded,
	})
	if err != nil {
		return nil, err
	}
	return response.GetUserData(), nil
}

func sleep(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
