package schemaupgrade

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

const solanaRewindMarginSlug = "_a_solana_send_is_signed_again_or_ended_only_below_the_deepest_rewind"

// What the version adds to each function, as the catalog prints it, and what it replaces.
var solanaRewindMargins = map[string][2]string{
	"public.validate_new_solana_transaction_intent()": {
		"       AND previous.last_valid_block_height >= NEW.signed_at_block_height\n",
		"       -- Past the expiry by the 32 blocks the scanner may rewind, as the absence proof waits (version 146).\n" +
			"       AND previous.last_valid_block_height + 32 >= NEW.signed_at_block_height\n",
	},
	"public.protect_evm_sweep_leg_execution()": {
		"                    IF observed_height IS NULL OR observed_height <= solana_horizon THEN\n",
		"                    -- 32 blocks past the expiry: the scanner may rewind the block past it (version 146).\n" +
			"                    IF observed_height IS NULL OR observed_height <= solana_horizon + 32 THEN\n",
	},
}

func readFunctionDefinitions(t *testing.T, tx *gorm.DB) map[string]string {
	t.Helper()
	read := map[string]string{}
	for signature := range solanaRewindMargins {
		var text string
		if err := tx.Raw(`SELECT pg_get_functiondef(?::regprocedure)`, signature).Row().Scan(&text); err != nil {
			t.Fatalf("read %s: %v", signature, err)
		}
		read[signature] = text
	}
	return read
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump. Its rollback must leave both
// functions as the catalog held them: the version's own text with exactly the two margins taken back.
func TestTheSolanaRewindMarginRollbackRestoresBothFunctionsVerbatim(t *testing.T) {
	t.Cleanup(startPostgres(t))
	up := migrationBySlug(t, solanaRewindMarginSlug, "up")
	version, err := strconv.ParseUint(up[:strings.Index(up, "_")], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	db := testutil.NewPostgresDB(t)
	rolledBack := errors.New("rolled back")
	err = db.Transaction(func(tx *gorm.DB) error {
		// A later version may rewrite these functions too: compare with the text this version left.
		if err := tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, version+1)).Error; err != nil {
			return err
		}
		want := map[string]string{}
		for signature, text := range readFunctionDefinitions(t, tx) {
			before, added := solanaRewindMargins[signature][0], solanaRewindMargins[signature][1]
			if strings.Count(text, added) != 1 || strings.Contains(text, before) {
				t.Fatalf("version %d's %s does not hold the margin once:\n%s", version, signature, text)
			}
			want[signature] = strings.Replace(text, added, before, 1)
		}
		if err := tx.Exec(migrationBody(t, migrationBySlug(t, solanaRewindMarginSlug, "down"))).Error; err != nil {
			return err
		}
		for signature, text := range readFunctionDefinitions(t, tx) {
			if text != want[signature] {
				t.Errorf("the rollback leaves %s as\n%s\nwant\n%s", signature, text, want[signature])
			}
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("roll back to version %d: %v", version-1, err)
	}
}
