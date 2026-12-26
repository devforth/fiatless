package schemarules

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	xrplSource      = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	xrplDestination = "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe"
)

type xrplIntentFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	withdrawalID uuid.UUID
	owner        string
	fence        int64
	generation   int64
}

func seedXRPLIntentFixture(t *testing.T) *xrplIntentFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'XRP', 'XRP')`, coinID, "xrp-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'XRPL', 'XRP', ?, true)`, chainID, "xrpl-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'XRPL intent test', 'XRP', 'testnet')`, blockchainID, chainID)

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "xrpl", Reference: "1",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "xrpl intent test", VerificationSource: "test",
	}}, "xrpl-intent-test"); err != nil {
		t.Fatalf("provision the canonical XRPL configuration: %v", err)
	}

	var assetID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}

	withdrawalID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id,
			amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
		) VALUES (?, ?, ?, 10, 'address', ?,
			'normal', 'queued', now(), 'xrpl-test', now(), now(), gen_random_uuid()::text)`,
		withdrawalID, blockchainID, assetID, xrplDestination)

	owner := "xrpl-outbound-test"
	fence := testutil.ClaimOutboundWithdrawal(t, db, withdrawalID, owner)
	return &xrplIntentFixture{
		db: db, blockchainID: blockchainID, assetID: assetID,
		withdrawalID: withdrawalID, owner: owner, fence: fence, generation: 1,
	}
}

type xrplIntent struct {
	sequence   int64
	lastLedger int64
	seed       byte
}

func (f *xrplIntentFixture) sign(t *testing.T, intent xrplIntent) error {
	t.Helper()
	f.generation++
	digest := make([]byte, 32)
	digest[0] = intent.seed
	return f.db.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, signer_key_reference,
			signed_by, signed_at, xrpl_account_sequence, xrpl_last_ledger_sequence,
			xrpl_source_address
		) VALUES (gen_random_uuid(), ?, ?, ?, ?, ?, 'xrpl', '{}'::jsonb, ?, ?, ?,
			?, ?, now(), ?, ?, ?)
	`, f.withdrawalID, f.blockchainID,
		f.assetID, f.generation, f.fence, fmt.Sprintf("%064X", 0xAB00+int(intent.seed)),
		[]byte{intent.seed, 0x02}, digest,
		"local-chain-signer-binding-v1:"+f.blockchainID.String(), f.owner,
		intent.sequence, intent.lastLedger, xrplSource).Error
}

// Classic addresses are base58 and case significant.
func TestXRPLAddressesAreNotCaseFolded(t *testing.T) {
	t.Parallel()
	f := seedXRPLIntentFixture(t)
	if !strings.ContainsAny(xrplSource, "ABCDEFGHJKLMNPQRSTUVWXYZ") ||
		!strings.ContainsAny(xrplSource, "abcdefghijkmnopqrstuvwxyz") {
		t.Fatal("the fixture address is not mixed case, so it proves nothing")
	}
	if err := f.sign(t, xrplIntent{
		sequence: 42, lastLedger: 1020, seed: 1,
	}); err != nil {
		t.Fatalf("a mixed-case XRPL address was refused: %v", err)
	}
}

func TestAnXRPLIntentIsImmutable(t *testing.T) {
	t.Parallel()
	f := seedXRPLIntentFixture(t)
	if err := f.sign(t, xrplIntent{
		sequence: 42, lastLedger: 1020, seed: 1,
	}); err != nil {
		t.Fatalf("sign: %v", err)
	}
	for name, query := range map[string]string{
		"update": `UPDATE signed_transaction_intents SET xrpl_account_sequence = 1 WHERE withdrawal_id = ?`,
		"delete": `DELETE FROM signed_transaction_intents WHERE withdrawal_id = ?`,
	} {
		t.Run(name, func(t *testing.T) {
			err := f.db.Exec(query, f.withdrawalID).Error
			if err == nil || !strings.Contains(err.Error(), "immutable") {
				t.Fatalf("expected an immutability refusal, got %v", err)
			}
		})
	}
}

func TestAnXRPLAccountReserveObservationOnlyMovesForward(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	blockchainID := testutil.SeedConfirmationBlockchain(t, db, "xrplreserve", "testnet")
	const account = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	testutil.MustExec(t, db, `
		INSERT INTO xrpl_account_reserves (
			blockchain_id, account_address, xrp_balance_drops, owner_count,
			reserve_base_drops, reserve_increment_drops, observed_ledger, observed_at
		) VALUES (?, ?, 100000000, 2, 1000000, 200000, 4200000, clock_timestamp())`,
		blockchainID, account)
	err := db.Exec(`
		UPDATE xrpl_account_reserves SET observed_ledger = 4199999
		 WHERE blockchain_id = ? AND account_address = ?`, blockchainID, account).Error
	if testutil.PostgresCode(err) != "55000" || !strings.Contains(err.Error(), "moves backwards") {
		t.Fatalf("backwards reserve observation error = %v, want 55000 naming the regression", err)
	}
	err = db.Exec(`
		DELETE FROM xrpl_account_reserves WHERE blockchain_id = ? AND account_address = ?`,
		blockchainID, account).Error
	if testutil.PostgresCode(err) != "55000" || !strings.Contains(err.Error(), "not deleted") {
		t.Fatalf("reserve observation delete error = %v, want 55000", err)
	}
	testutil.MustExec(t, db, `
		UPDATE xrpl_account_reserves SET observed_ledger = 4200001, owner_count = 3
		 WHERE blockchain_id = ? AND account_address = ?`, blockchainID, account)
}
