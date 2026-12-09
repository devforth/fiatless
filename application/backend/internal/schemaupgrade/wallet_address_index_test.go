package schemaupgrade

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A page of 100 payments at 100k eip155 wallets, stored EIP-55, asks each sender and payer by index.
func TestAnEIP155PaymentsPageProbesTheWalletsByIndex(t *testing.T) {
	f := seedPaymentFixture(t, "eip155", "11155111",
		"0xAbC0000000000000000000000000000000000123", "0xDeF0000000000000000000000000000000000456")
	var metaID uuid.UUID
	if err := f.db.Raw(`SELECT meta_id FROM wallets WHERE id = ?`, f.walletID).Row().Scan(&metaID); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT gen_random_uuid(), '0x' || upper(left(md5(i::text), 8)) || md5(i::text), ?, i + 10, 'm/44h/60h/0h/0/' || i
		  FROM generate_series(1, 100000) AS i`, metaID)
	for range 100 {
		payment := f.transfer(t, strings.ToLower(f.depositAddress), "1", "0x9990000000000000000000000000000000000789")
		mustExec(t, f.db, `UPDATE chain_effects SET wallet_id = ? WHERE event_id = ?`, f.depositWalletID, payment.eventID)
		mustExec(t, f.db, `
			INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
			VALUES (?, ?, 'deposit', now()) ON CONFLICT DO NOTHING`, payment.transactionID, f.blockchainID)
	}
	mustExec(t, f.db, `ANALYZE`)

	session, statements := testutil.CaptureSQL(f.db)
	store, err := repositories.NewSQLExternalAPIStore(session, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	page, err := store.ListTransactions(t.Context(), repositories.TransactionListQuery{Limit: 100})
	if err != nil || len(page) != 100 || len(page[0].Credits) != 1 {
		t.Fatalf("listTransactions = %d records (err %v), want 100 payments that each name the customer", len(page), err)
	}
	var customers []string
	for _, statement := range *statements {
		if strings.Contains(statement, "lower(own.address)") {
			customers = append(customers, statement)
		}
	}
	if len(customers) != 1 {
		t.Fatalf("listTransactions ran %d statements asking the wallets, want the customers' one", len(customers))
	}
	nodes := testutil.PlanNodes(t, f.db, customers[0])
	for _, node := range nodes {
		if node.NodeType == "Seq Scan" && node.RelationName == "wallets" {
			t.Errorf("naming the customers reads every wallet:\n%s", customers[0])
		}
	}
	if !slices.ContainsFunc(nodes, func(node testutil.PlanNode) bool { return node.IndexName == "idx_wallets_lower_address" }) {
		t.Errorf("naming the customers never probes idx_wallets_lower_address: %+v", nodes)
	}
}
