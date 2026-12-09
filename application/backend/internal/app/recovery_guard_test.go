package app

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Before any lane: a start records the cluster, and a start on a restored one opens a recovery.
func TestAStartOnARestoredDatabaseOpensARecovery(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, "deadbeef"))
	start := func() {
		t.Helper()
		cfg, err := config.LoadConfig()
		if err != nil {
			t.Fatalf("load the configuration: %v", err)
		}
		application, err := New(context.Background(), cfg)
		if err != nil {
			t.Fatalf("app.New: %v", err)
		}
		_ = application.Scheduler.Shutdown()
	}
	state := func() string {
		t.Helper()
		var got string
		if err := admin.Raw(`
			SELECT COALESCE((SELECT ((recorded.system_identifier, recorded.timeline) =
			                         (current_identity.system_identifier, current_identity.timeline))::text
			                   FROM database_identities AS recorded
			                  CROSS JOIN public.database_identity_now() AS current_identity), 'unrecorded') || ' ' ||
			       COALESCE((SELECT string_agg(cause, ',') FROM recovery_holds WHERE accepted_at IS NULL), 'none')`).
			Row().Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	start()
	if got := state(); got != "true none" {
		t.Fatalf("after a first start: %s, want the cluster recorded and no recovery", got)
	}
	testutil.MustExec(t, admin, `UPDATE database_identities SET timeline = timeline + 1`)
	start()
	if got := state(); got != "true database_identity_changed" {
		t.Fatalf("after a start on a restored database: %s, want a recovery and the new cluster recorded", got)
	}
}
