package schemaupgrade

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/sqlfrag"
	"fiatless/internal/testutil"
)

// The balance fixture's wallet is the treasury (index 0); this adds one customer's deposit wallet.
type paymentFixture struct {
	*balanceFixture
	depositID       uuid.UUID
	depositWalletID uuid.UUID
	depositAddress  string
	customer        string
}

func seedPaymentFixture(t *testing.T, namespace, reference, treasury, depositAddress string) *paymentFixture {
	t.Helper()

	f := &paymentFixture{
		balanceFixture: seedBalanceFixture(t, namespace, reference, treasury),
		// Distinct ids, so a view joining deposit_wallets.id to the wallet id lists nothing.
		depositID:       uuid.New(),
		depositWalletID: uuid.New(),
		depositAddress:  depositAddress,
		customer:        "customer-" + uuid.NewString()[:8],
	}
	var metaID uuid.UUID
	if err := f.db.Raw(`SELECT meta_id FROM wallets WHERE id = ?`, f.walletID).Row().Scan(&metaID); err != nil {
		t.Fatalf("read the custody root: %v", err)
	}
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, index, derivation_path)
		VALUES (?, ?, ?, 1, 'm/44h/0h/0h/0/1')`, f.depositWalletID, depositAddress, metaID)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type,
			actual_address_type, address, status, next_attempt_at, completed_at, requested_by
		) VALUES (?, ?, ?, ?, 'default', 'default', ?, 'active', NULL, now(), 'customer payments test')`,
		f.depositID, f.blockchainID, f.depositWalletID, f.customer, depositAddress)
	// The customer asked for the native asset: only a requested asset is a payment.
	mustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
		SELECT ?, blockchain_id, chain_asset_id, allowlist_revision FROM chain_asset_states WHERE chain_asset_id = ?`,
		f.depositID, f.assetID)
	return f
}

// A confirmed transfer to address; an empty sender stays NULL, as Bitcoin stores it.
func (f *paymentFixture) transfer(t *testing.T, address, amount, sender string) seededEffect {
	t.Helper()

	seeded := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, amount)
	if sender != "" {
		mustExec(t, f.db, `UPDATE chain_transactions SET sender_address = ? WHERE id = ?`,
			sender, seeded.transactionID)
	}
	return seeded
}

type paymentRow struct {
	ID                 string `gorm:"column:id"`
	DepositWalletID    string `gorm:"column:deposit_wallet_id"`
	Customer           string `gorm:"column:customer"`
	DepositAddress     string `gorm:"column:deposit_address"`
	ChainTransactionID string `gorm:"column:chain_transaction_id"`
	Amount             string `gorm:"column:amount"`
	Sender             string `gorm:"column:sender_address"`
}

func readPayments(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) []paymentRow {
	t.Helper()

	var rows []paymentRow
	if err := db.Raw(`
		SELECT id, deposit_wallet_id::text AS deposit_wallet_id, customer, deposit_address,
		       chain_transaction_id::text AS chain_transaction_id,
		       trim_scale(amount)::text AS amount, COALESCE(sender_address, '') AS sender_address
		  FROM customer_payments
		 WHERE blockchain_id = ?
		 ORDER BY event_time`, blockchainID).Scan(&rows).Error; err != nil {
		t.Fatalf("read customer_payments: %v", err)
	}
	return rows
}

func TestCustomerPaymentsListAnExternalCreditToADepositWallet(t *testing.T) {
	t.Cleanup(startPostgres(t))
	f := seedPaymentFixture(t, "tron", "2b6653dc",
		"TCustomerPaymentsTreasuryAddress01", "TCustomerPaymentsDepositAddress001")
	payer := "TCustomerPaymentsExternalPayer0001"
	credit := f.transfer(t, f.depositAddress, "12.5", payer)

	rows := readPayments(t, f.db, f.blockchainID)
	if len(rows) != 1 {
		t.Fatalf("customer_payments rows = %d, want 1: %+v", len(rows), rows)
	}
	want := paymentRow{
		ID:                 fmt.Sprintf("%s:%s:%s", f.depositWalletID, f.assetID, credit.transactionID),
		DepositWalletID:    f.depositID.String(),
		Customer:           f.customer,
		DepositAddress:     f.depositAddress,
		ChainTransactionID: credit.transactionID.String(),
		Amount:             "12.5",
		Sender:             payer,
	}
	if rows[0] != want {
		t.Errorf("customer payment = %+v\nwant             %+v", rows[0], want)
	}
}

// Each excluded movement carries its own amount, so a leak names itself.
func TestCustomerPaymentsLeaveOutTheGatewaysOwnMoney(t *testing.T) {
	t.Cleanup(startPostgres(t))
	treasury := "TCustomerPaymentsTreasuryAddress02"
	f := seedPaymentFixture(t, "tron", "2b6653dc", treasury, "TCustomerPaymentsDepositAddress002")
	payer := "TCustomerPaymentsExternalPayer0002"

	external := f.transfer(t, f.depositAddress, "12.5", payer)

	topUp := f.transfer(t, f.depositAddress, "3000", treasury)
	f.effectOn(t, topUp, 1, "balance_delta", treasury, "-3000")

	// No sender, so only the sign keeps the sweep's deposit leg out.
	sweep := f.transfer(t, f.depositAddress, "-40000", "")
	f.effectOn(t, sweep, 1, "balance_delta", treasury, "40000")

	treasuryCredit := f.transfer(t, treasury, "500000", payer)

	// No sender, as on Bitcoin: only the treasury's own debit keeps the payout out.
	payout := f.transfer(t, f.depositAddress, "250", "")
	f.effectOn(t, payout, 1, "balance_delta", treasury, "-250.5")

	rows := readPayments(t, f.db, f.blockchainID)
	for _, excluded := range []struct {
		what        string
		transaction uuid.UUID
	}{
		{"a treasury top-up (the sender is the treasury)", topUp.transactionID},
		{"a sweep out of the deposit wallet", sweep.transactionID},
		{"a credit to the treasury", treasuryCredit.transactionID},
		{"a payout from the treasury into the deposit wallet", payout.transactionID},
	} {
		for _, row := range rows {
			if row.ChainTransactionID == excluded.transaction.String() {
				t.Errorf("%s is listed as a customer payment: %+v", excluded.what, row)
			}
		}
	}
	if len(rows) != 1 || rows[0].ChainTransactionID != external.transactionID.String() {
		t.Errorf("customer_payments = %+v, want only the external credit %s", rows, external.transactionID)
	}
}

// EVM stores senders lowercase and wallets in EIP-55.
func TestCustomerPaymentsExcludeATreasurySenderInAnyCaseOnEIP155(t *testing.T) {
	t.Cleanup(startPostgres(t))
	treasury := "0xAbC0000000000000000000000000000000000123"
	deposit := "0xDeF0000000000000000000000000000000000456"
	f := seedPaymentFixture(t, "eip155", "11155111", treasury, deposit)

	external := f.transfer(t, strings.ToLower(deposit), "5",
		"0x9990000000000000000000000000000000000789")
	topUp := f.transfer(t, strings.ToLower(deposit), "700000", strings.ToLower(treasury))

	rows := readPayments(t, f.db, f.blockchainID)
	for _, row := range rows {
		if row.ChainTransactionID == topUp.transactionID.String() {
			t.Errorf("a treasury top-up from %s is listed as a customer payment: "+
				"the sender comparison does not fold case on eip155", strings.ToLower(treasury))
		}
	}
	if len(rows) != 1 || rows[0].ChainTransactionID != external.transactionID.String() {
		t.Fatalf("customer_payments = %+v, want only the external credit %s", rows, external.transactionID)
	}
	if rows[0].DepositAddress != deposit {
		t.Errorf("deposit_address = %q, want the stored EIP-55 spelling %q", rows[0].DepositAddress, deposit)
	}
}

const (
	customerPaymentsView   = "VIEW public.customer_payments AS"
	walletTransactionsView = "VIEW public.wallet_transactions AS"
)

// The up migrations that define view, oldest first, found by content; fewer than least is a vacuous pass.
func viewDefinitions(t *testing.T, view string, least int) []string {
	t.Helper()
	ups, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	version := func(name string) int {
		prefix, _, _ := strings.Cut(name, "_")
		number, err := strconv.Atoi(prefix)
		if err != nil {
			t.Fatalf("migration %s has no numeric version", name)
		}
		return number
	}
	var names []string
	for _, up := range ups {
		if name := filepath.Base(up); strings.Contains(migrationText(t, name), view) {
			names = append(names, name)
		}
	}
	slices.SortFunc(names, func(a, b string) int { return version(a) - version(b) })
	if len(names) < least {
		t.Fatalf("%q is defined by %v, want at least %d versions", view, names, least)
	}
	return names
}

// The console, transaction.* events and getTransaction apply one rule: a change to the fragment needs a migration.
func TestCustomerPaymentsApplySentByOwnWalletVerbatim(t *testing.T) {
	definitions := viewDefinitions(t, customerPaymentsView, 3)
	newest := definitions[len(definitions)-1]
	view := strings.Join(strings.Fields(migrationFunction(t, newest, customerPaymentsView, ";\n")), " ")
	for _, rule := range []string{
		"SELECT " + strings.Join(strings.Fields(sqlfrag.OwnSpend("payment", "asset.id")), " ") +
			" AS own OFFSET 0) AS judged",
		"AND NOT judged.own UNION ALL",
		"SELECT moved.chain_asset_id, " + strings.Join(strings.Fields(sqlfrag.SentByOwnWallet("payment",
			"moved.chain_asset_id")), " ") + " AS own FROM",
	} {
		if !strings.Contains(view, rule) {
			t.Errorf("%s: an arm of customer_payments does not apply its rule verbatim:\nview: %s\nrule: %s", newest,
				view, rule)
		}
	}
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestEachDownRestoresTheViewBeforeItVerbatim(t *testing.T) {
	for view, least := range map[string]int{
		customerPaymentsView: 3, walletTransactionsView: 2, "VIEW public.wallet_asset_balances AS": 5,
		unrequestedArrivalsView: 2, "VIEW public.deposit_gap_outflows AS": 2,
	} {
		definitions := viewDefinitions(t, view, least)
		for index := 1; index < len(definitions); index++ {
			installed := migrationFunction(t, definitions[index-1], view, ";\n")
			down := strings.TrimSuffix(definitions[index], ".up.sql") + ".down.sql"
			if restored := migrationFunction(t, down, view, ";\n"); restored != installed {
				t.Errorf("%s does not restore %s's view verbatim.\ninstalled:\n%s\nrestored:\n%s",
					down, definitions[index-1], installed, restored)
			}
		}
	}
}

func TestTheConsoleReadsCustomerPaymentsAndNotTheMoneyTables(t *testing.T) {
	t.Cleanup(startPostgres(t))
	f := seedPaymentFixture(t, "tron", "2b6653dc",
		"TCustomerPaymentsTreasuryAddress03", "TCustomerPaymentsDepositAddress003")
	f.transfer(t, f.depositAddress, "77", "TCustomerPaymentsExternalPayer0003")

	testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(adminDB *gorm.DB) {
		rows := readPayments(t, adminDB, f.blockchainID)
		if len(rows) != 1 || rows[0].Customer != f.customer || rows[0].Amount != "77" {
			t.Errorf("as fiatless_admin: customer_payments = %+v, want one row for %s of 77",
				rows, f.customer)
		}

		var count int64
		err := adminDB.Raw(`SELECT count(*) FROM chain_effects`).Scan(&count).Error
		requireSQLState(t, err, "42501", "fiatless_admin SELECT on chain_effects")
	})
}
