package treasurycustody

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// Payable subtracts what the treasury pays, as each payout lane's gate counts it: a payout's hold on every family, a
// sweep's fee hold only on Solana, whose treasury signs every sweep as fee payer. Elsewhere the deposit address pays it.
func TestPayableHoldsBackOnlyWhatTheTreasuryPays(t *testing.T) {
	t.Parallel()
	for namespace, want := range map[string]string{"eip155": "2", "tron": "2", "xrpl": "2", "solana": "5"} {
		t.Run(namespace, func(t *testing.T) {
			t.Parallel()
			treasury := map[string]string{"eip155": "0x" + "a1", "tron": "THoldsTreasury", "xrpl": "rHoldsTreasury",
				"solana": "HoldsTreasury"}[namespace]
			n := seedTotalsNetwork(t, namespace, treasury, []string{treasury + "Deposit"}, treasury+"Stranger", 3)
			testutil.MustExec(t, n.db, `
				INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type,
				    main_address, main_derivation_path, activated_at, created_by, change_reason, created_at)
				VALUES (?, 'local', 'bip44', 0, ?, 'm/0/0', now(), 'test', 'holds test', now())`, n.network, treasury)
			holdFor(t, n, "payout", "2")
			holdFor(t, n, "sweep", "3")
			var rows []overviewRow
			if err := n.db.Transaction(func(tx *gorm.DB) error { return tx.Raw(overviewSQL).Scan(&rows).Error }); err != nil {
				t.Fatal(err)
			}
			held := "not listed"
			for _, row := range rows {
				if row.AssetID == n.native {
					held = row.Held
				}
			}
			if held != want {
				t.Fatalf("%s holds back %s of the treasury's native asset, want %s", namespace, held, want)
			}
		})
	}
}

// A withdrawal of kind in flight on the network's native asset, holding amount of it: a sweep from its deposit address.
func holdFor(t *testing.T, n *totalsNetwork, kind, amount string) {
	t.Helper()
	id := uuid.New()
	testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, allowlist_revision, kind, source_wallet_id, source_address,
				max_fee_atomic, external_id, amount, raw_amount, destination_type, destination_address, fee_policy,
				status, next_attempt_at, tx_hash, broadcast_at, requested_by)
			SELECT ?, deposit.blockchain_id, ?, 1, ?::text,
			       CASE WHEN ?::text = 'sweep' THEN deposit.id END, CASE WHEN ?::text = 'sweep' THEN deposit.address END,
			       CASE WHEN ?::text = 'sweep' THEN 1 END, CASE WHEN ?::text = 'payout' THEN 'holds-' || ?::text END,
			       1, '1', 'address', 'holds-destination', 'normal', 'broadcast', NULL,
			       md5(?::text) || md5(?::text), now(), 'holds-test'
			  FROM deposit_wallets AS deposit WHERE deposit.id = ?`,
			id, n.native, kind, kind, kind, kind, kind, id.String(), id.String(), kind, n.depositID)
	})
	testutil.WithTriggersDisabled(t, n.db, "withdrawal_reservations", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawal_reservations (
				id, withdrawal_id, project_asset_account_id, blockchain_id, chain_asset_id, purpose, generation, amount,
				raw_amount, status, withdrawal_fencing_token, reservation_token, reserved_by)
			VALUES (gen_random_uuid(), ?, ?, ?, ?, 'network_fee', 1, ?::numeric, ?, 'active', 1, gen_random_uuid(),
			        'holds-test')`, id, n.account, n.network, n.native, amount, amount)
	})
}
