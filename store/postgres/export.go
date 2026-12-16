package postgres

import (
	"bufio"
	"context"
	"fmt"
	"io"

	"github.com/romanpert/ainterlinked/internal/core"
)

// exported are the tables of an export. Used-up passes say nothing, and the
// numbers of the audit trail are shared with other organizations.
var exported = []struct{ table, skip, order string }{
	{"orgs", "", "org_id"}, {"posts", "", "id"}, {"presence", "", "run_id"}, {"messages", "", "id"}, {"receipts", "", "message_id, agent_id"},
	{"subscriptions", "", "agent_id, topic"}, {"prefs", "", "agent_id"}, {"handovers", "", "id"}, {"events", "", "id"},
	{"retries", "", "created_at"}, {"usage", "", "person"}, {"audit", "id", "id"}, {"revocations", "", "kind, value"}, {"erased", "", "person"},
}

// Export writes every row of an organization as a JSON line, all of them as
// they were at one moment.
func (d *DB) Export(ctx context.Context, org string, w io.Writer) error {
	tx, err := begin(ctx, d.admin, core.Scope{Org: org}, opts{readOnly: true, admin: true})
	if err != nil {
		return busy(err)
	}
	defer tx.Rollback()
	// Longer than any other transaction, and it blocks nobody.
	if _, err := tx.ExecContext(ctx, `SELECT set_config('statement_timeout','10min',true), set_config('transaction_timeout','20min',true)`); err != nil {
		return err
	}
	out := bufio.NewWriterSize(w, 64<<10)
	for _, t := range exported {
		rows, err := tx.QueryContext(ctx, `SELECT json_build_object('tabla', $1::text, 'fila', to_jsonb(t) - 'org_id' - $2::text)::text FROM bus.`+t.table+` t ORDER BY `+t.order, t.table, t.skip)
		if err != nil {
			return err
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				rows.Close()
				return err
			}
			if _, err := fmt.Fprintln(out, line); err != nil {
				rows.Close()
				return err
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	// The last line says it is whole: one cut halfway doesn't have it.
	if _, err := fmt.Fprintln(out, `{"fin":true}`); err != nil {
		return err
	}
	return out.Flush()
}
