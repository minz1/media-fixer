package db

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

var ErrLocked = errors.New("database locked by a migration; refusing to start")

const lockFileMode = 0o600

func lockPath(path string) string { return path + ".lock" }

func takeLock(path string) (*os.File, error) {
	f, err := os.OpenFile(lockPath(path), os.O_RDWR|os.O_CREATE, lockFileMode)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("lock %s: %w", lockPath(path), err)
	}
	return f, nil
}
