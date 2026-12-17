package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"syscall"
)

func (d *DB) JournalModeForTest(ctx context.Context) (string, error) {
	var v string
	err := d.write.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&v)
	return v, err
}

func (d *DB) ForeignKeysEnabledForTest(ctx context.Context) (bool, error) {
	var v int
	err := d.write.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&v)
	return v == 1, err
}

func (d *DB) SchemaVersionsForTest(ctx context.Context) ([]int, error) {
	rows, err := d.write.QueryContext(ctx, `SELECT version FROM schema_version ORDER BY version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []int
	for rows.Next() {
		var v int
		if scanErr := rows.Scan(&v); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (d *DB) ExecForTest(ctx context.Context, query string, args ...any) error {
	_, err := d.write.ExecContext(ctx, query, args...)
	return err
}

func (d *DB) BeginWriteTxForTest(ctx context.Context) (*sql.Tx, error) {
	return d.write.BeginTx(ctx, nil)
}

func (d *DB) PingReadForTest(ctx context.Context) error {
	var one int
	return d.read.QueryRowContext(ctx, `SELECT 1`).Scan(&one)
}

func LockExclusiveForTest(path string) (func(), error) {
	f, err := os.OpenFile(lockPath(path), os.O_RDWR|os.O_CREATE, lockFileMode)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("lock %s: %w", lockPath(path), err)
	}
	return func() { _ = f.Close() }, nil
}

func (d *DB) ForeignKeysPerConnForTest(ctx context.Context) ([]int, error) {
	var conns []*sql.Conn
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	pools := []*sql.DB{d.write, d.read, d.read, d.read, d.read}
	var out []int
	for _, p := range pools {
		c, err := p.Conn(ctx)
		if err != nil {
			return nil, err
		}
		conns = append(conns, c)
		var on int
		if err = c.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&on); err != nil {
			return nil, err
		}
		out = append(out, on)
	}
	return out, nil
}

const IncidentsLifecycleDDLForTest = incidentsDDL

func (d *DB) QueryIntForTest(ctx context.Context, query string) (int, error) {
	var n int
	err := d.write.QueryRowContext(ctx, query).Scan(&n)
	return n, err
}
