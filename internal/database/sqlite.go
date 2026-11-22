package database

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"github.com/ncruces/go-sqlite3/gormlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

//go:embed sqlite_schema.sql
var sqliteSchema string

// OpenSQLite opens a local database file without migrating its schema.
func OpenSQLite(ctx context.Context, path string) (*gorm.DB, error) {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve SQLite path: %w", err)
	}
	pragmas := url.Values{"_pragma": {"busy_timeout(5000)", "foreign_keys(ON)"}}
	sqlDB, err := driver.Open(sqliteURI(absolutePath, pragmas))
	if err != nil {
		return nil, fmt.Errorf("open SQLite: %w", err)
	}
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping SQLite: %w", err)
	}
	// SQLite journal and run-lock names are path based. Hard links would let
	// different names address the same data through independent lock files.
	links, err := sqliteLinkCount(absolutePath)
	if err != nil || links != 1 {
		_ = sqlDB.Close()
		if err != nil {
			return nil, fmt.Errorf("inspect SQLite file: %w", err)
		}
		return nil, fmt.Errorf("SQLite database must have a single hard link: %s", absolutePath)
	}
	db, err := gorm.Open(gormlite.OpenDB(sqlDB), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("initialize SQLite: %w", err)
	}
	return db, nil
}

func sqliteURI(path string, params url.Values) string {
	uriPath := filepath.ToSlash(path)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	// 将路径按 URI 编码，确保文件名中的 ? 和 # 不会被解释为连接参数。
	dsn := url.URL{Scheme: "file", Path: uriPath, RawQuery: params.Encode()}
	return dsn.String()
}

type sqliteRunLocker struct {
	conn *sqlite3.Conn
}

func (s sqliteRunLocker) acquire(ctx context.Context, db *gorm.DB, runID string) (*RunLock, error) {
	var path string
	if err := db.WithContext(ctx).Raw("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path).Error; err != nil {
		return nil, fmt.Errorf("run lock: locate SQLite database: %w", err)
	}
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("run lock: resolve SQLite database: %w", err)
	}
	lockDir := path + ".run-locks"
	if err := os.MkdirAll(lockDir, 0700); err != nil {
		return nil, fmt.Errorf("run lock: create SQLite lock directory: %w", err)
	}
	lockPath := filepath.Join(lockDir, fmt.Sprintf("%x", sha256.Sum256([]byte(runID))))
	conn, err := sqlite3.OpenContext(ctx, sqliteURI(lockPath, url.Values{"_pragma": {"busy_timeout(0)"}}))
	if err != nil {
		return nil, fmt.Errorf("run lock: open SQLite lock file: %w", err)
	}
	// 独立文件上的写事务保持到运行结束，主库仍可保存其他运行的检查点。
	// 保留锁文件，避免并发进程分别锁住旧文件和同名的新文件。
	conn.SetInterrupt(ctx)
	err = conn.Exec("BEGIN IMMEDIATE")
	conn.SetInterrupt(context.Background())
	if err != nil {
		_ = conn.Close()
		if errors.Is(err, sqlite3.BUSY) {
			return nil, fmt.Errorf("run %s is already running", runID)
		}
		return nil, fmt.Errorf("run lock: acquire SQLite lock: %w", err)
	}
	// SQLite 在关闭连接时回滚事务，进程退出时操作系统也会释放文件锁。
	runCtx, cancel := context.WithCancelCause(ctx)
	return &RunLock{
		store:  &RunStore{db: db, locker: s},
		ctx:    runCtx,
		cancel: cancel,
		locker: sqliteRunLocker{conn: conn},
	}, nil
}

func (s sqliteRunLocker) release(context.Context) error {
	if err := s.conn.Close(); err != nil {
		return fmt.Errorf("run lock: close SQLite lock file: %w", err)
	}
	return nil
}

func migrateSQLite(db *gorm.DB) error {
	// SQLite 支持事务内执行 DDL，建表失败时回滚整个初始化。
	return db.Transaction(func(tx *gorm.DB) error {
		for _, statement := range strings.Split(sqliteSchema, ";") {
			if strings.TrimSpace(statement) == "" {
				continue
			}
			if err := tx.Exec(statement).Error; err != nil {
				return fmt.Errorf("migrate SQLite: %w", err)
			}
		}
		return nil
	})
}
