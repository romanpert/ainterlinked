package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Due lists organizations with background work waiting. Only their names:
// the work itself is done one by one, under row security.
func (d *DB) Due(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := d.admin.QueryContext(ctx, `SELECT org FROM bus.due($1)`, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var org string
		if err := rows.Scan(&org); err != nil {
			return nil, err
		}
		out = append(out, org)
	}
	return out, rows.Err()
}

// Sequences is the last event number of each organization, to be kept
// outside the database: going backwards gives away a restored copy.
func (d *DB) Sequences(ctx context.Context) (map[string]int64, error) {
	rows, err := d.admin.QueryContext(ctx, `SELECT org, seq FROM bus.sequences()`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var org string
		var seq int64
		if err := rows.Scan(&org, &seq); err != nil {
			return nil, err
		}
		out[org] = seq
	}
	return out, rows.Err()
}

// Identity is which database this is and its current epoch.
func (d *DB) Identity(ctx context.Context) (base, epoch string, err error) {
	err = d.app.QueryRowContext(ctx, `SELECT base, epoch FROM bus.service`).Scan(&base, &epoch)
	return
}

// NewEpoch starts a new epoch, as the owner: cursors from before stop
// working and say so. For a database that came out of a copy.
func NewEpoch(ctx context.Context, ownerDSN string) (string, error) {
	db, err := sql.Open("pgx", ownerDSN)
	if err != nil {
		return "", err
	}
	defer db.Close()
	epoch := NewToken()
	res, err := db.ExecContext(ctx, `UPDATE bus.service SET epoch = $1`, epoch)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return "", errors.Join(err, fmt.Errorf("%d rows of bus.service, want 1", n))
	}
	return epoch, nil
}
