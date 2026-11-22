package application

import (
	"context"

	state "github.com/collie-agent/codex-go/internal/context"
	"github.com/collie-agent/codex-go/internal/database"
)

// RunWriter manages exclusive ownership of an agent run and persists its state.
type RunWriter interface {
	// AcquireRunLock obtains exclusive ownership without waiting for another owner.
	AcquireRunLock(ctx context.Context, runID string) (*database.RunLock, error)
	// Release relinquishes ownership even if the caller's context was canceled.
	Release(ctx context.Context, lock *database.RunLock) error
	// Create atomically creates a pending run and any required related records.
	Create(ctx context.Context, convID, goal, workspace, mode string) (database.AgentRun, error)
	// SaveDurableCheckpoint atomically persists the run and the supplied execution state.
	SaveDurableCheckpoint(ctx context.Context, run *database.AgentRun, current *state.DurableState, mode string) error
	// Save updates an existing run without recreating a missing record.
	Save(ctx context.Context, run *database.AgentRun) error
}

var _ RunWriter = (*database.RunStore)(nil)
