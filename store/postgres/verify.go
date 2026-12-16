package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Row security fails in silence: a role with one right too many, a table
// without FORCE or an extra policy (they add up) show everything and raise
// no error. So the service looks before it serves (Verify) and every minute
// while it does (Canary).

// fingerprintSQL describes all that decides who sees a row: policies word by
// word, row security on each table, every grant, and functions and views
// that could run as the owner. Migrate stores it; Verify compares.
const fingerprintSQL = `SELECT md5(string_agg(line, E'\n' ORDER BY line COLLATE "C")) FROM (
  SELECT format('policy %s.%s %s %s %s | %s | %s', tablename, policyname, permissive, roles, cmd, qual, with_check) AS line
    FROM pg_policies WHERE schemaname = 'bus'
  UNION ALL
  SELECT format('%s %s rls=%s force=%s acl=%s', c.relkind, c.relname, c.relrowsecurity, c.relforcerowsecurity, c.relacl)
    FROM pg_class c WHERE c.relnamespace = 'bus'::regnamespace AND c.relkind IN ('r','p','v','m','f','S')
  UNION ALL
  SELECT format('column %s.%s acl=%s', a.attrelid::regclass, a.attname, a.attacl)
    FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
    WHERE c.relnamespace = 'bus'::regnamespace AND a.attacl IS NOT NULL
  UNION ALL
  SELECT format('function %s definer=%s acl=%s src=%s', p.oid::regprocedure, p.prosecdef, p.proacl, md5(p.prosrc))
    FROM pg_proc p WHERE p.pronamespace = 'bus'::regnamespace
  UNION ALL
  SELECT format('trigger %s.%s', t.tgrelid::regclass, t.tgname)
    FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid WHERE c.relnamespace = 'bus'::regnamespace AND NOT t.tgisinternal
) d`

// Verify refuses a database whose row security isn't exactly what this
// version put there.
func (d *DB) Verify(ctx context.Context) error {
	for _, c := range []struct {
		role string
		db   *sql.DB
	}{{RoleApp, d.app}, {RoleAdmin, d.admin}, {RoleApp, d.watch}} {
		if err := verifyRole(ctx, c.db, c.role); err != nil {
			return err
		}
	}
	var version int
	if err := d.app.QueryRowContext(ctx, `SELECT coalesce(max(version),0) FROM bus.migrations`).Scan(&version); err != nil {
		return fmt.Errorf("the database isn't migrated: %w", err)
	}
	if version < len(migrations) {
		return fmt.Errorf("the database is at version %d and this service needs %d: run migrate", version, len(migrations))
	}
	if err := verifyTables(ctx, d.app); err != nil {
		return err
	}
	var same bool
	if err := d.app.QueryRowContext(ctx, `SELECT fingerprint <> '' AND fingerprint = (`+fingerprintSQL+`) FROM bus.service`).Scan(&same); err != nil {
		return err
	}
	if !same {
		return errors.New("policies, grants or functions of schema bus aren't the ones the last migration left: someone changed them by hand. Find out who and what before anything else")
	}
	return nil
}

// verifyRole checks who the connection really is. It may be no other role:
// each one it could become brings rights this service doesn't look at
// (pg_read_all_data, administration from everyday…).
func verifyRole(ctx context.Context, db *sql.DB, want string) error {
	var user, bad string
	err := db.QueryRowContext(ctx, `SELECT session_user::text, coalesce((
		SELECT string_agg(r.rolname, ', ') FROM pg_roles r
		WHERE pg_has_role(session_user, r.oid, 'MEMBER')
		  AND (r.rolname <> session_user OR r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.oid IN (
		    SELECT relowner FROM pg_class WHERE relnamespace = 'bus'::regnamespace
		    UNION SELECT proowner FROM pg_proc WHERE pronamespace = 'bus'::regnamespace
		    UNION SELECT nspowner FROM pg_namespace WHERE nspname = 'bus'))), '')`).Scan(&user, &bad)
	if err != nil {
		return err
	}
	if user != want {
		return fmt.Errorf("connected as %q, want %q", user, want)
	}
	if bad != "" {
		return fmt.Errorf("role %s has, as itself or by becoming another, the rights of %s: row security doesn't hold it", user, bad)
	}
	return nil
}

// verifyTables holds even if the stored fingerprint were wrong.
func verifyTables(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT relname, relrowsecurity AND relforcerowsecurity FROM pg_class
		WHERE relnamespace = 'bus'::regnamespace AND relkind IN ('r','p','v','m','f')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	known := map[string]table{}
	for _, t := range tables {
		known[t.name] = t
	}
	var bad []string
	for rows.Next() {
		var name string
		var forced bool
		if err := rows.Scan(&name, &forced); err != nil {
			return err
		}
		t, ok := known[name]
		if !ok {
			bad = append(bad, name+" isn't in the catalogue")
		} else if !forced && t.global == "" {
			bad = append(bad, name+" has no forced row security")
		}
		delete(known, name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for name := range known {
		bad = append(bad, name+" is missing")
	}
	if len(bad) > 0 {
		slices.Sort(bad)
		return errors.New("schema bus: " + strings.Join(bad, "; "))
	}
	return nil
}

// checkCatalogue stops a migration when the schema holds something it didn't
// make: setting grants anew around it would bless it.
func checkCatalogue(ctx context.Context, tx *sql.Tx) error {
	var want []string
	for _, t := range tables {
		want = append(want, "table "+t.name)
	}
	for _, f := range append(slices.Clone(settings), definers...) {
		want = append(want, "function "+f)
	}
	rows, err := tx.QueryContext(ctx, `SELECT CASE WHEN relkind = 'r' THEN 'table ' ELSE 'relation ' END || relname ||
		    CASE WHEN pg_get_userbyid(relowner) = current_user THEN '' ELSE ' of another owner' END
		  FROM pg_class WHERE relnamespace = 'bus'::regnamespace AND relkind IN ('r','p','v','m','f')
		UNION ALL SELECT 'function ' || proname || '(' || pg_get_function_identity_arguments(oid) || ')' ||
		    CASE WHEN pg_get_userbyid(proowner) = current_user THEN '' ELSE ' of another owner' END
		  FROM pg_proc WHERE pronamespace = 'bus'::regnamespace
		UNION ALL SELECT 'trigger ' || t.tgname FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
		  WHERE c.relnamespace = 'bus'::regnamespace AND NOT t.tgisinternal
		UNION ALL SELECT 'rule ' || r.rulename FROM pg_rewrite r JOIN pg_class c ON c.oid = r.ev_class
		  WHERE c.relnamespace = 'bus'::regnamespace`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var have, odd []string
	for rows.Next() {
		var x string
		if err := rows.Scan(&x); err != nil {
			return err
		}
		x = strings.Replace(x, "(now_ms bigint)", "(bigint)", 1)
		have = append(have, x)
		if !slices.Contains(want, x) {
			odd = append(odd, x)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, w := range want {
		if !slices.Contains(have, w) {
			odd = append(odd, "no "+w)
		}
	}
	if len(odd) > 0 {
		slices.Sort(odd)
		return errors.New("schema bus isn't this service's own: " + strings.Join(odd, "; "))
	}
	return nil
}
