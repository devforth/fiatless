package schemarules

import (
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The console's network page shows the index the seed handed out on any network, as the raise and recovery-status count
// it, and why the treasury's own history still tries: no customer's, and none that ended.
func TestTheNetworkPageReadsTheSeedsIndexAndWhyItsTreasurysHistoryTries(t *testing.T) {
	t.Parallel()
	f := testutil.NewCanonicalIngestFixture(t)
	mustExec(t, f.DB, `UPDATE wallet_meta SET last_index = 3 WHERE blockchain_id = ?`, f.BlockchainID)
	sharing, alone, elsewhere, unbound := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for network, index := range map[uuid.UUID]int{sharing: 8, alone: 11, elsewhere: 13, unbound: 5} {
		mustExec(t, f.DB, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
			SELECT ?, chain_id, name, symbol, ? FROM blockchains WHERE id = ?`, network, network.String(), f.BlockchainID)
		mustExec(t, f.DB, `INSERT INTO wallet_meta (id, blockchain_id, last_index) VALUES (gen_random_uuid(), ?, ?)`,
			network, index)
	}
	for network, bound := range map[uuid.UUID]string{
		sharing: "main_address, main_derivation_path", alone: "'0xanother', main_derivation_path",
		elsewhere: "main_address, main_derivation_path || '/1'",
	} {
		mustExec(t, f.DB, `
			INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
			       main_derivation_path, activated_at, created_by, change_reason, created_at)
			SELECT ?, signer_profile, derivation_scheme, coin_type, `+bound+`, now(), created_by, change_reason, now()
			  FROM chain_signer_bindings WHERE blockchain_id = ?`, network, f.BlockchainID)
	}
	treasury := uuid.New()
	mustExec(t, f.DB, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT ?, 'the treasury', id, 0, 'm/0' FROM wallet_meta WHERE blockchain_id = ?`, treasury, f.BlockchainID)
	mustExec(t, f.DB, `UPDATE history_backfill_jobs SET last_error = 'a customer''s', last_error_at = now() WHERE id = ?`,
		f.InsertHistoryJob(t, "a customer's"))
	job := func(status, lastError string) {
		t.Helper()
		mustExec(t, f.DB, `
			INSERT INTO history_backfill_jobs (id, wallet_id, blockchain_id, provider, stream, frozen_upper_boundary,
			       allowlist_revision, status, last_error, last_error_at, completed_at)
			VALUES (gen_random_uuid(), ?, ?, 'provider', ?, '{"position":1}', 1, ?, ?, clock_timestamp(),
			        CASE WHEN ? = 'cancelled' THEN clock_timestamp() END)`, treasury, f.BlockchainID, lastError, status,
			lastError, status)
	}
	job("pending", "an older try")
	job("pending", "the newest try")
	job("cancelled", "ended")

	shown := map[string]string{}
	for _, row := range caseRead(t, f.DB, consoleSQL(t, "api/networks.ts", "HISTORY_SQL")) {
		shown[fmt.Sprint(row["blockchain_id"])] = fmt.Sprint(row["last_index"], " ", row["retry_error"])
	}
	for network, want := range map[uuid.UUID]string{
		f.BlockchainID: "8 the newest try", sharing: "8 <nil>", alone: "11 <nil>", elsewhere: "13 <nil>",
		unbound: "5 <nil>",
	} {
		if got := shown[network.String()]; got != want {
			t.Errorf("the page of network %s shows %q, want %q", network, got, want)
		}
		var counted int64
		if err := f.DB.Raw(`SELECT `+repositories.SharedLastIndex("?::uuid"), network, network).Row().
			Scan(&counted); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(counted); got != want[:len(got)] {
			t.Errorf("the raise counts index %s on network %s, and the page wants %q", got, network, want)
		}
	}
}
