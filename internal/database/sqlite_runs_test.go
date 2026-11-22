package database_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	state "github.com/collie-agent/codex-go/internal/context"
	"github.com/collie-agent/codex-go/internal/database"
	"gorm.io/gorm"
)

func openSQLiteRunStore(t *testing.T, path string) (*gorm.DB, *database.RunStore) {
	t.Helper()
	db, err := database.OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close(db) })
	return db, database.NewRunStore(db)
}

func migrateSQLiteRunStore(t *testing.T) (string, *gorm.DB, *database.RunStore) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "runs.db")
	db, store := openSQLiteRunStore(t, path)
	if err := database.Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return path, db, store
}

func TestSQLiteCreateRollsBackWhenExecutionInstanceCannotBeCreated(t *testing.T) {
	path, db, store := migrateSQLiteRunStore(t)
	// Include both generated IDs in the injected error so the public reads can
	// verify that the conversation and run were rolled back with the execution.
	const rejectExecution = `CREATE TRIGGER reject_execution BEFORE INSERT ON execution_instance
		BEGIN
			SELECT RAISE(ABORT, 'execution creation rejected: ' || NEW.run_id || ' ' ||
				(SELECT conv_id FROM agent_run WHERE run_id = NEW.run_id));
		END`
	if err := db.Exec(rejectExecution).Error; err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	_, err := store.Create(ctx, "", "create a ReAct run", t.TempDir(), "react")
	if err == nil {
		t.Fatal("Create succeeded despite execution instance write failure")
	}
	ids := regexp.MustCompile(`execution creation rejected: ([a-f0-9]+) ([a-f0-9]+)`).FindStringSubmatch(err.Error())
	if len(ids) != 3 {
		t.Fatalf("expected execution instance write failure: %v", err)
	}
	if err := database.Close(db); err != nil {
		t.Fatal(err)
	}
	_, reopened := openSQLiteRunStore(t, path)
	_, err = reopened.Get(ctx, ids[1])
	requireMissingSQLiteRecord(t, "run", err)
	_, err = reopened.Conversation(ctx, ids[2])
	requireMissingSQLiteRecord(t, "conversation", err)
	_, err = reopened.Execution(ctx, ids[1])
	requireMissingSQLiteRecord(t, "execution instance", err)
}

func requireMissingSQLiteRecord(t *testing.T, record string, err error) {
	t.Helper()
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("%s should be absent: %v", record, err)
	}
}

func TestSQLiteDurableCheckpointRollsBackWhenStepWriteFails(t *testing.T) {
	path, db, store := migrateSQLiteRunStore(t)
	ctx := t.Context()
	run, err := store.Create(ctx, "", "keep the last checkpoint", t.TempDir(), "plan-execute")
	if err != nil {
		t.Fatal(err)
	}
	step := state.StepExecution{StepId: "first", ExecutionID: "first-execution", Intent: "inspect", Status: state.PendingExecutionStatus}
	durable := &state.DurableState{
		RunId: run.RunID, ExecutionID: step.ExecutionID, Error: "previous checkpoint",
		ExecutionProgress: []byte(`{"UsedTurns":1}`),
		StepExecutions:    []state.StepExecution{step},
	}
	if err := store.SaveDurableCheckpoint(ctx, &run, durable, run.Mode); err != nil {
		t.Fatal(err)
	}
	const rejectStep = `CREATE TRIGGER reject_step BEFORE INSERT ON step_execution
		WHEN NEW.step_id = 'second' BEGIN SELECT RAISE(ABORT, 'step checkpoint unavailable'); END`
	if err := db.Exec(rejectStep).Error; err != nil {
		t.Fatal(err)
	}
	run.Status = "running"
	durable.Error = "new checkpoint"
	durable.ExecutionProgress = []byte(`{"UsedTurns":2}`)
	durable.ToolExecutions = []*state.ToolResult{{ToolCallId: "rejected-call", ToolName: "read_file"}}
	durable.StepExecutions[0].Status = state.CompletedExecutionStatus
	durable.StepExecutions = append(durable.StepExecutions, state.StepExecution{StepId: "second", Status: state.PendingExecutionStatus})
	if err := store.SaveDurableCheckpoint(ctx, &run, durable, run.Mode); err == nil || !strings.Contains(err.Error(), "step checkpoint unavailable") {
		t.Fatalf("SaveDurableCheckpoint should report the rejected step: %v", err)
	}
	if err := database.Close(db); err != nil {
		t.Fatal(err)
	}
	_, reopened := openSQLiteRunStore(t, path)
	saved, err := reopened.Get(ctx, run.RunID)
	if err != nil || saved.Status != "pending" || saved.Error != "previous checkpoint" {
		t.Fatalf("previous run checkpoint was lost: run=%+v err=%v", saved, err)
	}
	steps, err := reopened.Steps(ctx, run.RunID)
	if err != nil || len(steps) != 1 || steps[0].StepID != "first" || steps[0].Status != "pending" {
		t.Fatalf("previous steps were changed: steps=%+v err=%v", steps, err)
	}
	execution, err := reopened.ExecutionByID(ctx, run.RunID, step.ExecutionID)
	if err != nil || string(execution.ExecutionProgress) != `{"UsedTurns":1}` || len(execution.ToolExecutions) != 0 {
		t.Fatalf("previous execution was changed: execution=%+v err=%v", execution, err)
	}
}

func TestSQLiteSaveRejectsMissingRun(t *testing.T) {
	path, db, store := migrateSQLiteRunStore(t)
	ctx := t.Context()
	run, err := store.Create(ctx, "", "existing conversation", t.TempDir(), "react")
	if err != nil {
		t.Fatal(err)
	}
	run.RunID = "missing-run"
	if err := store.Save(ctx, &run); err == nil || !strings.Contains(err.Error(), "run does not exist") {
		t.Fatalf("Save should report a missing run: %v", err)
	}
	if err := database.Close(db); err != nil {
		t.Fatal(err)
	}
	_, reopened := openSQLiteRunStore(t, path)
	_, err = reopened.Get(ctx, run.RunID)
	requireMissingSQLiteRecord(t, "run", err)
}

func TestSQLiteRunLockReleasesWhileProcessRemainsAlive(t *testing.T) {
	path, _, store := migrateSQLiteRunStore(t)
	ctx := t.Context()
	first, err := store.Create(ctx, "", "first task", t.TempDir(), "react")
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	lock, err := store.AcquireRunLock(ownerCtx, first.RunID)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release(ctx)
	_, contender := openSQLiteRunStore(t, path)
	if competingLock, err := contender.AcquireRunLock(ctx, first.RunID); err == nil {
		_ = competingLock.Release(ctx)
		t.Fatal("second owner acquired the first run's lock")
	} else if !strings.Contains(err.Error(), "already running") {
		t.Fatalf("unexpected lock error: %v", err)
	}
	second, err := contender.Create(ctx, first.ConvID, "independent task", first.Workspace, "react")
	if err != nil {
		t.Fatalf("first run blocked an independent write: %v", err)
	}
	independent, err := contender.AcquireRunLock(ctx, second.RunID)
	if err != nil {
		t.Fatalf("first run blocked an independent lock: %v", err)
	}
	defer independent.Release(ctx)
	cancel()
	if err := lock.Release(ownerCtx); err != nil {
		t.Fatal(err)
	}
	next, err := contender.AcquireRunLock(ctx, first.RunID)
	if err != nil {
		t.Fatalf("run lock remained held after Release: %v", err)
	}
	if err := next.Release(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteRejectsHardLinkedDatabase(t *testing.T) {
	path, _, _ := migrateSQLiteRunStore(t)
	alias := filepath.Join(filepath.Dir(path), "alias.db")
	if err := os.Link(path, alias); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{path, alias} {
		db, err := database.OpenSQLite(t.Context(), name)
		if err == nil {
			database.Close(db)
			t.Fatal("opened hard-linked database")
		}
		if !strings.Contains(err.Error(), "single hard link") {
			t.Fatal(err)
		}
	}
}

func TestSQLiteConcurrentRunsInExistingConversation(t *testing.T) {
	_, _, store := migrateSQLiteRunStore(t)
	ctx := t.Context()
	workspace := t.TempDir()
	root, err := store.Create(ctx, "", "first", workspace, "react")
	if err != nil {
		t.Fatal(err)
	}
	const workers = 12
	errors := make(chan error, workers)
	start := make(chan struct{})
	for range workers {
		go func() {
			<-start
			_, err := store.Create(ctx, root.ConvID, "follow up", workspace, "react")
			errors <- err
		}()
	}
	close(start)
	for range workers {
		if err := <-errors; err != nil {
			t.Error(err)
		}
	}
	runs, err := store.ConversationRuns(ctx, root.ConvID)
	if err != nil || len(runs) != workers+1 {
		t.Fatalf("saved %d runs: %v", len(runs), err)
	}
}
