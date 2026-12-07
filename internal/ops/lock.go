package ops

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// DataLock holds an exclusive OS flock on <dataDir>/server.lock so two server instances
// or a restore operation can never corrupt the same SQLite database simultaneously.
type DataLock struct {
	path string
	file *os.File
}

// AcquireDataLock acquires a non-blocking exclusive OS flock inside dataDir.
func AcquireDataLock(dataDir string) (*DataLock, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	lockPath := filepath.Join(dataDir, "server.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open server lock %s: %w", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("data directory %s is already locked by another acentric-server process: %w", dataDir, err)
	}
	return &DataLock{path: lockPath, file: f}, nil
}

// Release unlocks and closes the server lock file.
func (l *DataLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	err := l.file.Close()
	l.file = nil
	return err
}
