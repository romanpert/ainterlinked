package core_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/romanpert/ainterlinked/internal/core"
	"github.com/romanpert/ainterlinked/internal/core/rulestest"
)

// The shared rules on SQLite; store/postgres passes the same set.
func TestSharedRules(t *testing.T) {
	rulestest.Run(t, func(t *testing.T) rulestest.Env {
		s, err := core.Open(filepath.Join(t.TempDir(), "hub.db"), core.Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return rulestest.Env{
			Ana: "ana", Bea: "bea", Eva: "eva", Space: "/work/api",
			As: func(box string, fn func(core.Tx) error) error {
				return s.Write(context.Background(), core.Scope{Me: box}, func(_ context.Context, tx core.Tx) error { return fn(tx) })
			},
		}
	})
}
