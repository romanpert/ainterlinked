package postgres

import (
	"context"
	"database/sql"
)

// VerifyRole is verifyRole for a connection of the test's own.
func VerifyRole(ctx context.Context, dsn, want string) error {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	return verifyRole(ctx, db, want)
}
