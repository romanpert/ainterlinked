package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"

	_ "github.com/jackc/pgx/v5/stdlib" // the "pgx" driver
)

var (
	//go:embed settings.sql
	settingsSQL string
	//go:embed schema_v1.sql
	schemaV1 string
	//go:embed background.sql
	backgroundSQL string
)

// migrations in order. Each one only adds, so the previous version of the
// service keeps working while the new one starts. One that fills in data
// must go organization by organization and check how many rows it touched:
// with FORCE the owner sees none without saying which.
var migrations = []string{schemaV1}

// RolesSQL creates the three roles and the database. The host runs it once,
// as an administrator of the server, and gives each role its password. Every
// role may be refused the server's other databases with
// REVOKE CONNECT ON DATABASE … FROM PUBLIC, which is the host's to decide.
const RolesSQL = `CREATE ROLE ` + RoleOwner + ` LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
CREATE ROLE ` + RoleApp + ` LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT;
CREATE ROLE ` + RoleAdmin + ` LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT;
CREATE DATABASE ainterlinked OWNER ` + RoleOwner + `;
REVOKE ALL ON DATABASE ainterlinked FROM PUBLIC;
GRANT CONNECT ON DATABASE ainterlinked TO ` + RoleOwner + `, ` + RoleApp + `, ` + RoleAdmin + `;
`

// Migrate brings the database to this version, as the owner. It can be run
// again: tables stay, and functions, grants and policies are set anew from
// this program's own. It takes nothing it finds for good: with something in
// the schema that isn't in the catalogue it stops.
func Migrate(ctx context.Context, ownerDSN string) error {
	db, err := sql.Open("pgx", ownerDSN)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var version int
	if err := tx.QueryRowContext(ctx, `SELECT current_setting('server_version_num')::int`).Scan(&version); err != nil {
		return err
	}
	if version < 170000 {
		return errors.New("PostgreSQL 17 or newer is needed (transaction_timeout)")
	}
	// Two migrations at once wait for each other.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(7718)`); err != nil {
		return err
	}
	for _, q := range []string{
		`CREATE SCHEMA IF NOT EXISTS bus`,
		`CREATE TABLE IF NOT EXISTS bus.migrations(version integer PRIMARY KEY, at timestamptz NOT NULL DEFAULT now())`,
		settingsSQL,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	var have int
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(version),0) FROM bus.migrations`).Scan(&have); err != nil {
		return err
	}
	for v := have + 1; v <= len(migrations); v++ {
		if _, err := tx.ExecContext(ctx, migrations[v-1]); err != nil {
			return fmt.Errorf("migration %d: %w", v, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO bus.migrations(version) VALUES($1)`, v); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, backgroundSQL); err != nil {
		return fmt.Errorf("background functions: %w", err)
	}
	if err := checkCatalogue(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, accessSQL()); err != nil {
		return fmt.Errorf("access: %w", err)
	}
	if err := plantCanary(ctx, tx); err != nil {
		return fmt.Errorf("canary: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO bus.service(base, epoch) VALUES($1,$2) ON CONFLICT DO NOTHING`, NewToken(), NewToken()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE bus.service SET fingerprint = (`+fingerprintSQL+`)`); err != nil {
		return err
	}
	return tx.Commit()
}

// NewToken is a random name for a database or an epoch.
func NewToken() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
