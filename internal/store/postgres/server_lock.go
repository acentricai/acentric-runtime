package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// serverLockID is the advisory lock a server holds on its database for as long as it runs. It is
// not the migrations' lock: a server that runs holds this one, and any server that starts takes
// the migrations' one for a moment.
const serverLockID int64 = 72748574

// lockCheckEvery is how often the lock's connection is checked to be there still.
const lockCheckEvery = 10 * time.Second

// lockRetakeAfter is how long a server whose lock's connection is gone waits before it takes the
// lock again: longer than a server waiting for the database waits between its askings, so that
// one that waits has it first.
const lockRetakeAfter = 2 * time.Second

// ErrDatabaseInUse is another server running against the database.
var ErrDatabaseInUse = errors.New("another acentric-server is running against this database")

// ServerLock is one server's hold on its database ([SRV-034]): a server keeps schedules, the
// turns it runs, its event stream and its machines' connections in its own memory, so a second
// one on the same database would run every schedule again, and could run an actor twice.
//
// It is a session advisory lock, held on a connection of its own. Should that connection be
// lost, Postgres lets the lock go with it: it is taken again on a new one, and when it cannot be,
// Lost is closed.
type ServerLock struct {
	db   *sql.DB
	conn *sql.Conn

	mu          sync.Mutex
	lost        chan struct{}
	lostOnce    sync.Once
	watchCtx    context.Context
	cancelWatch context.CancelFunc
	done        chan struct{}
	released    bool
}

// AcquireServerLock takes the database for this server. While another server holds it, it is
// asked again each second for as long as wait, so that a server started as the one before it
// stops is not refused; after that, it fails with ErrDatabaseInUse.
func AcquireServerLock(ctx context.Context, dsn string, wait time.Duration) (*ServerLock, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("postgres database URL is required")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(1)
	deadline := time.Now().Add(wait)
	for {
		conn, held, err := tryLock(ctx, db)
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		if held {
			watchCtx, cancelWatch := context.WithCancel(context.Background())
			l := &ServerLock{
				db:          db,
				conn:        conn,
				lost:        make(chan struct{}),
				watchCtx:    watchCtx,
				cancelWatch: cancelWatch,
				done:        make(chan struct{}),
			}
			go l.watch()
			return l, nil
		}
		if !time.Now().Before(deadline) {
			_ = db.Close()
			return nil, ErrDatabaseInUse
		}
		select {
		case <-ctx.Done():
			_ = db.Close()
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// tryLock asks for the lock on a new connection, which is kept when it is given.
func tryLock(ctx context.Context, db *sql.DB) (*sql.Conn, bool, error) {
	askCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := db.Conn(askCtx)
	if err != nil {
		return nil, false, fmt.Errorf("connect to postgres: %w", err)
	}
	var held bool
	if err := conn.QueryRowContext(askCtx, `SELECT pg_try_advisory_lock($1)`, serverLockID).Scan(&held); err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
		return nil, false, fmt.Errorf("lock the postgres database: %w", err)
	}
	if !held {
		_ = conn.Close()
		return nil, false, nil
	}
	return conn, true, nil
}

// Lost is closed once the lock is no longer this server's.
func (l *ServerLock) Lost() <-chan struct{} { return l.lost }

func (l *ServerLock) watch() {
	defer close(l.done)
	ticker := time.NewTicker(lockCheckEvery)
	defer ticker.Stop()
	for {
		select {
		case <-l.watchCtx.Done():
			return
		case <-ticker.C:
		}
		l.mu.Lock()
		conn := l.conn
		l.mu.Unlock()
		if conn == nil {
			return
		}
		checkCtx, cancel := context.WithTimeout(l.watchCtx, 5*time.Second)
		err := conn.PingContext(checkCtx)
		cancel()
		if err == nil {
			continue
		}
		if l.watchCtx.Err() != nil {
			return
		}
		// The connection, and the lock with it, is gone: the lock is taken again, if no other
		// server took it meanwhile. The broken connection is not given back to the pool.
		l.mu.Lock()
		if l.conn == conn {
			l.conn = nil
		}
		l.mu.Unlock()
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
		select {
		case <-l.watchCtx.Done():
			return
		case <-time.After(lockRetakeAfter):
		}
		again, held, err := tryLock(l.watchCtx, l.db)
		if l.watchCtx.Err() != nil {
			if again != nil {
				_ = again.Close()
			}
			return
		}
		if err == nil && held {
			l.mu.Lock()
			l.conn = again
			l.mu.Unlock()
			continue
		}
		l.lostOnce.Do(func() { close(l.lost) })
		return
	}
}

// Release lets the database go.
func (l *ServerLock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return nil
	}
	l.released = true
	l.mu.Unlock()
	l.cancelWatch()
	<-l.done
	l.mu.Lock()
	conn := l.conn
	l.conn = nil
	l.mu.Unlock()
	if conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, serverLockID)
		_ = conn.Close()
	}
	return l.db.Close()
}
