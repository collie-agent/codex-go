package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"sync"
	"time"

	"gorm.io/gorm"
)

type mysqlRunLocker struct {
	lock *mysqlRunLock
}

type mysqlRunLock struct {
	conn   *sql.Conn
	name   string
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelCauseFunc
	done   chan struct{}
}

func (s mysqlRunLocker) acquire(ctx context.Context, db *gorm.DB, runID string) (*RunLock, error) {
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("run lock: get SQL connection: %w", err)
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("run lock: acquire connection: %w", err)
	}
	name := "codex:run:" + runID
	var acquired int
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", name).Scan(&acquired); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("run lock: get_lock: %w", err)
	}
	if acquired != 1 {
		_ = conn.Close()
		return nil, fmt.Errorf("run %s is already running", runID)
	}
	// Context forces GORM to clone Statement; assigning ConnPool below must not
	// replace the shared pool on db, which future lock acquisitions need.
	lockedDB := db.Session(&gorm.Session{NewDB: true, Context: ctx})
	lockedDB.Statement.ConnPool = conn
	runCtx, cancel := context.WithCancelCause(ctx)
	lock := &mysqlRunLock{conn: conn, name: name, ctx: runCtx, cancel: cancel, done: make(chan struct{})}
	go lock.watch()
	return &RunLock{
		store:  &RunStore{db: lockedDB, mu: &lock.mu, locker: s},
		ctx:    runCtx,
		cancel: cancel,
		locker: mysqlRunLocker{lock: lock},
	}, nil
}

// watch checks the dedicated connection even while a model or tool is running.
// This is connection health monitoring, not a lease or lock renewal.
func (l *mysqlRunLock) watch() {
	defer close(l.done)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
			l.mu.Lock()
			checkCtx, cancel := context.WithTimeout(l.ctx, time.Second)
			var owned sql.NullBool
			err := l.conn.QueryRowContext(checkCtx, "SELECT IS_USED_LOCK(?) = CONNECTION_ID()", l.name).Scan(&owned)
			cancel()
			l.mu.Unlock()
			if l.ctx.Err() != nil {
				return
			}
			if err != nil {
				l.cancel(fmt.Errorf("run lock: connection lost: %w", err))
				return
			}
			if !owned.Valid || !owned.Bool {
				l.cancel(fmt.Errorf("run lock: ownership lost"))
				return
			}
		}
	}
}

func (s mysqlRunLocker) release(ctx context.Context) error {
	l := s.lock
	<-l.done
	// 运行 context 可能已取消；释放锁仍需独立的短超时，避免带锁连接回池。
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	var released sql.NullInt64
	err := l.conn.QueryRowContext(releaseCtx, "SELECT RELEASE_LOCK(?)", l.name).Scan(&released)
	if err != nil {
		// RELEASE_LOCK 失败时丢弃物理连接，由 MySQL 释放连接锁。
		_ = l.conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	closeErr := l.conn.Close()
	if err != nil {
		return fmt.Errorf("run lock: release: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("run lock: close connection: %w", closeErr)
	}
	return nil
}
