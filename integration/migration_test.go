package integration_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/collie-agent/codex-go/internal/database"
)

func buildMigrationCommand(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "migrate")
	build := exec.Command("go", "build", "-o", binary, "./cmd/migrate")
	build.Dir = ".."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build migration: %v: %s", err, output)
	}
	return binary
}

func writeMigrationConfig(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "persistence.yaml")
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func runMigration(t *testing.T, binary, dir, mysqlURL string, args ...string) (string, error) {
	t.Helper()
	logDir := t.TempDir()
	cmd := exec.Command(binary, append([]string{"--log-dir", logDir}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CODEX_MYSQL_URL="+mysqlURL)
	output, err := cmd.CombinedOutput()
	logs, logErr := os.ReadFile(filepath.Join(logDir, "codex.log"))
	if logErr == nil {
		output = append(output, logs...)
	}
	return string(output), err
}

func TestMigrationCommandInitializesConfiguredSQLite(t *testing.T) {
	binary := buildMigrationCommand(t)
	for _, pathKind := range []string{"relative", "absolute"} {
		t.Run(pathKind, func(t *testing.T) {
			const filename = "runs #100%.sqlite"
			configDir := t.TempDir()
			expectedDB := filepath.Join(configDir, filename)
			configuredDB := filename
			if pathKind == "absolute" {
				expectedDB = filepath.Join(t.TempDir(), filename)
				configuredDB = expectedDB
			}
			configPath := filepath.Join(configDir, "persistence.yaml")
			data := "persistence:\n  driver: sqlite\n  path: '" + configuredDB + "'\n"
			if err := os.WriteFile(configPath, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			migrate := func(dir string) {
				t.Helper()
				if output, err := runMigration(t, binary, dir, "", "--config", configPath); err != nil {
					t.Fatalf("migrate with persistence-only config: %v: %s", err, output)
				}
			}

			migrate(t.TempDir())
			if _, err := os.Stat(expectedDB); err != nil {
				t.Fatalf("database at configured path: %v", err)
			}
			ctx := context.Background()
			db, err := database.OpenSQLite(ctx, expectedDB)
			if err != nil {
				t.Fatal(err)
			}
			const goal = "preserve migration data"
			run, err := database.NewRunStore(db).Create(ctx, "", goal, t.TempDir(), "react")
			closeErr := database.Close(db)
			if err != nil {
				t.Fatalf("create run after migration: %v", err)
			}
			if closeErr != nil {
				t.Fatal(closeErr)
			}

			migrate(t.TempDir())
			db, err = database.OpenSQLite(ctx, expectedDB)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close(db)
			saved, err := database.NewRunStore(db).Get(ctx, run.RunID)
			if err != nil || saved.Goal != goal || saved.ConvID != run.ConvID {
				t.Fatalf("migration lost run: %+v, %v", saved, err)
			}
		})
	}
}

func TestMigrationCommandRejectsInvalidPersistenceConfig(t *testing.T) {
	binary := buildMigrationCommand(t)
	for _, tc := range []struct {
		name, persistence, want string
	}{
		{"unknown driver", "  driver: sqltie\n", "unknown persistence.driver \"sqltie\""},
		{"missing SQLite path", "  driver: sqlite\n", "persistence.path is required"},
		{"blank SQLite path", "  driver: sqlite\n  path: '  '\n", "persistence.path is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := writeMigrationConfig(t, "persistence:\n"+tc.persistence)
			output, err := runMigration(t, binary, t.TempDir(), "", "--config", config)
			if err == nil || !strings.Contains(output, tc.want) {
				t.Fatalf("migrate: got %v: %s; want %q", err, output, tc.want)
			}
		})
	}
}
