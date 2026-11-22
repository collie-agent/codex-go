package integration_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/collie-agent/codex-go/internal/database"
	"gorm.io/gorm"
)

type runTestBackend struct {
	mysqlURL   string
	sqlitePath string
}

func forEachRunBackend(t *testing.T, test func(*testing.T, runTestBackend)) {
	t.Helper()
	t.Run("mysql", func(t *testing.T) {
		backend := runTestBackend{mysqlURL: os.Getenv("CODEX_TEST_MYSQL_URL")}
		if backend.mysqlURL == "" {
			t.Skip("set CODEX_TEST_MYSQL_URL for MySQL command tests")
		}
		testMigratedBackend(t, backend, test)
	})
	t.Run("sqlite", func(t *testing.T) {
		backend := runTestBackend{sqlitePath: filepath.Join(t.TempDir(), "runs.db")}
		testMigratedBackend(t, backend, test)
	})
}

func testMigratedBackend(t *testing.T, backend runTestBackend, test func(*testing.T, runTestBackend)) {
	t.Helper()
	db := backend.open(t)
	if err := database.Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(db); err != nil {
		t.Fatal(err)
	}
	test(t, backend)
}

func (b runTestBackend) open(t *testing.T) *gorm.DB {
	t.Helper()
	var db *gorm.DB
	var err error
	if b.sqlitePath == "" {
		db, err = database.Open(context.Background(), b.mysqlURL)
	} else {
		db, err = database.OpenSQLite(context.Background(), b.sqlitePath)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close(db) })
	return db
}

func (b runTestBackend) config(t *testing.T, endpoint string, extra ...string) string {
	t.Helper()
	if b.sqlitePath != "" {
		extra = append(extra, fmt.Sprintf("persistence:\n  driver: sqlite\n  path: %q\n", b.sqlitePath))
	}
	return configFile(t, endpoint, extra...)
}

func TestAgentCommandsPromptToMigrateSQLite(t *testing.T) {
	for _, binary := range buildCommands(t) {
		config := configFile(t, "http://127.0.0.1:1", "persistence:\n  driver: sqlite\n  path: runs.db\n")
		for _, args := range [][]string{{"--workspace", t.TempDir(), "--task", "inspect"}, {"--run-id", "unknown"}} {
			cmd := exec.Command(binary, append([]string{"--config", config}, args...)...)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "CODEX_MYSQL_URL=")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err, logs := runLoggedCommand(t, cmd)
			if err == nil || stdout.Len() != 0 || !strings.Contains(logs, "run the migration command first") || strings.Contains(logs, "run_id=") {
				t.Fatalf("expected migration diagnostic before starting a run: err=%v, stdout=%q, logs=%s", err, &stdout, logs)
			}
		}
	}
}
