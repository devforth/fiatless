package schemarules

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The Wallets list's statements, by name, as the console runs them (api/wallets.sql.json).
func walletsListStatements(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile("../../../frontend/admin-app/src/api/wallets.sql.json")
	if err != nil {
		t.Fatal(err)
	}
	var statements map[string]string
	if err := json.Unmarshal(raw, &statements); err != nil {
		t.Fatal(err)
	}
	return statements
}

// The list's statements before the page-first rows and the kept dates, which summed every wallet's balances: the
// reference the new ones must answer alike.
const walletsListReferenceFrom = `FROM public.wallets w JOIN public.wallet_meta m ON m.id = w.meta_id
  JOIN public.blockchains b ON b.id = m.blockchain_id
  LEFT JOIN public.chains family ON family.id = b.chain_id
  LEFT JOIN public.deposit_wallets d ON d.id = w.id AND d.wallet_id = w.id`

const walletsListReferenceWhere = `WHERE ($1::uuid IS NULL OR b.id = $1) AND ($2::text IS NULL OR ($3::boolean AND w.address ILIKE $2)
    OR EXISTS (SELECT 1 FROM public.wallet_asset_balances asset
      WHERE asset.wallet_id = w.id AND (asset.symbol ILIKE $2 OR asset.asset_name ILIKE $2)))`

func walletsListReferenceRows(order string) string {
	return `SELECT w.id, CASE WHEN $3::boolean THEN w.address END AS address, activity.last_activity_at
		` + walletsListReferenceFrom + `
		LEFT JOIN (SELECT wallet_id, max(last_activity_at) AS last_activity_at FROM public.wallet_asset_balances
		            GROUP BY wallet_id) activity ON activity.wallet_id = w.id
		` + walletsListReferenceWhere + ` ORDER BY ` + order + ` LIMIT $4 OFFSET $5`
}

const walletsListReferenceCount = `SELECT count(*)::int AS total, count(DISTINCT b.id)::int AS chain_count
	` + walletsListReferenceFrom + ` ` + walletsListReferenceWhere

// The statement with gorm's placeholders, and its arguments in their order: $n may appear more than once.
func positional(sql string, args ...any) (string, []any) {
	var bound []any
	sql = regexp.MustCompile(`\$(\d+)`).ReplaceAllStringFunc(sql, func(placeholder string) string {
		n, _ := strconv.Atoi(placeholder[1:])
		bound = append(bound, args[n-1])
		return "?"
	})
	return sql, bound
}

// What a read answers as the console's role, on its own session: each row's columns, in order.
func walletsListRead(t *testing.T, console *gorm.DB, sql string, args ...any) string {
	t.Helper()
	sql, bound := positional(sql, args...)
	var rows []map[string]any
	if err := console.Raw(sql, bound...).Scan(&rows).Error; err != nil {
		t.Fatalf("the console's read as fiatless_admin: %v\n%s", err, sql)
	}
	var page []string
	for _, row := range rows {
		page = append(page, fmt.Sprint(row["id"], " ", row["address"], " ", row["last_activity_at"], " ", row["total"],
			" ", row["chain_count"]))
	}
	return strings.Join(page, "\n")
}

// A credited deposit gap of the asset at a customer of the fixture's network, as the credit door leaves it.
func (f *balanceFixture) creditedGap(t *testing.T, deposit, asset uuid.UUID) {
	t.Helper()
	account, gap, posting := uuid.New(), uuid.New(), uuid.New()
	audit := func(tx *gorm.DB) uuid.UUID {
		id := uuid.New()
		mustExec(t, tx, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
			VALUES (?, 'system', 'wallets-list-test', 'ledger.adjustment', 'ledger_account', ?, clock_timestamp())`,
			id, account.String())
		return id
	}
	mustExec(t, f.db, `INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id) VALUES (?, ?, ?)`,
		account, f.blockchainID, asset)
	mustExec(t, f.db, `
		INSERT INTO deposit_gap_incidents (id, blockchain_id, deposit_wallet_id, chain_asset_id, kind, position,
		    chain_balance, ledger_balance, delta)
		VALUES (?, ?, ?, ?, 'deposit_gap', 7, 3, 0, 3)`, gap, f.blockchainID, deposit, asset)
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		adjusted := audit(tx)
		mustExec(t, tx, `
			INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
			    source_type, audit_event_id, created_by, effective_at)
			VALUES (?, ?, ?, ?, 'credit', 3, 'adjustment', 'operator_adjustment', ?, 'wallets-list-test', now())`,
			posting, account, f.blockchainID, asset, adjusted)
		return tx.Exec(`
			UPDATE deposit_gap_incidents
			   SET status = 'credited', closed_at = clock_timestamp(), posting_id = ?, audit_event_id = ?,
			       console_audit_event_id = ?, credited_by = 'wallets-list-test', credit_reason = 'list test'
			 WHERE id = ?`, posting, adjusted, audit(tx), gap).Error
	}); err != nil {
		t.Fatalf("credit the gap: %v", err)
	}
}

// A customer address of the fixture's network, with its deposit row.
func (f *balanceFixture) customerAddress(t *testing.T, index int, address string) (wallet, deposit uuid.UUID) {
	t.Helper()
	wallet = f.customer(t, index, address)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, actual_address_type, address, status,
		    requested_by)
		VALUES (?, ?, ?, ?, 'default', ?, 'active', 'wallets list test')`,
		wallet, f.blockchainID, wallet, "customer-"+address, address)
	return wallet, wallet
}

// The Wallets list answers what the balance view beside it answers: every wallet's last activity in every order, on
// pages one and two, and the same wallets for a search by symbol, by name, by several assets and by none, with the
// address shown and hidden. Its dates and assets come from the kept rows and wallet_assets, the reference's from the
// balance view: a treasury whose effects carry no wallet, two assets, a reverted transaction and one included again,
// an orphaned event, a time-less movement, an event of no transaction, another kind of effect, a wallet with no
// effects, a credited gap in an asset nothing moved and an open one, and a second network spelling its address in
// mixed case.
func TestTheWalletsListReadsWhatTheBalanceViewAnswers(t *testing.T) {
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TWalletsListTreasury00000000000001")
	beta := f.tokenCoin(t, "WLB")
	native := f.assetID
	effect := func(state, address, amount string) seededEffect {
		return f.effect(t, state, "observed", "provisional", "balance_delta", address, amount)
	}
	addresses := map[string]string{}
	customer := func(name string, index int) uuid.UUID {
		addresses[name] = fmt.Sprintf("TWalletsListCustomer%014d", index)
		wallet, _ := f.customerAddress(t, index, addresses[name])
		return wallet
	}
	for index, name := range []string{"twice", "reverted", "again", "timeless", "orphaned", "idle", "beta only"} {
		customer(name, index+1)
	}
	credited, open := customer("credited", 8), customer("open", 9)

	effect("confirmed", f.walletAddress, "-1")
	effect("detected", addresses["twice"], "1")
	newest := effect("detected", addresses["reverted"], "1")
	effect("detected", addresses["twice"], "2")
	includedAgain := effect("detected", addresses["again"], "1")
	effect("detected", addresses["reverted"], "1")
	mustExec(t, f.db, `UPDATE chain_events SET event_time = event_time + interval '1 hour' WHERE id = ?`, newest.eventID)
	mustExec(t, f.db, `UPDATE chain_transactions SET state = 'reverted', reverted_at = now() WHERE id = ?`,
		newest.transactionID)
	mustExec(t, f.db, `UPDATE chain_transactions SET state = 'reverted', reverted_at = now() WHERE id = ?`,
		includedAgain.transactionID)
	mustExec(t, f.db, `UPDATE chain_transactions SET state = 'detected', reverted_at = NULL WHERE id = ?`,
		includedAgain.transactionID)
	effect("detected", addresses["timeless"], "1")
	noTime := effect("detected", addresses["timeless"], "1")
	mustExec(t, f.db, `UPDATE chain_events SET event_time = NULL WHERE id = ?`, noTime.eventID)
	f.effect(t, "detected", "orphaned", "provisional", "balance_delta", addresses["orphaned"], "1")
	other := effect("detected", addresses["idle"], "1")
	mustExec(t, f.db, `UPDATE chain_effects SET kind = 'utxo_created' WHERE event_id = ?`, other.eventID)
	f.seq++
	mustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, event_key, tx_id, event_kind, source, status, finality,
		    allowlist_revision, event_time)
		VALUES (gen_random_uuid(), ?, 'no transaction', 'no transaction', 'transfer', 'indexer', 'observed',
		        'provisional', ?, now())`, f.blockchainID, f.revision)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address,
		    amount, raw_amount, kind)
		SELECT gen_random_uuid(), ?, id, 'no transaction', 0, ?, ?, 1, '1', 'balance_delta'
		  FROM chain_events WHERE blockchain_id = ? AND event_key = 'no transaction'`,
		f.blockchainID, native, addresses["idle"], f.blockchainID)
	f.assetID = beta
	effect("detected", addresses["beta only"], "5")
	f.assetID = native
	f.creditedGap(t, credited, beta)
	mustExec(t, f.db, `
		INSERT INTO deposit_gap_incidents (blockchain_id, deposit_wallet_id, chain_asset_id, kind, position,
		    chain_balance, ledger_balance, delta)
		VALUES (?, ?, ?, 'deposit_gap', 7, 4, 0, 4)`, f.blockchainID, open, beta)

	evm := seedBalanceNetwork(t, f.db, "eip155", "11155111", "0xAbC0000000000000000000000000000000000001")
	evm.seq = 100
	const mixed = "0xDeF0000000000000000000000000000000000002"
	evm.customerAddress(t, 1, mixed)
	evm.effect(t, "detected", "observed", "provisional", "balance_delta", strings.ToLower(mixed), "1")
	evm.effect(t, "confirmed", "observed", "provisional", "balance_delta", strings.ToLower(evm.walletAddress), "1")

	statements := walletsListStatements(t)
	console, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresAdminRole)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if plain, err := console.DB(); err == nil {
			_ = plain.Close()
		}
	}()
	order := regexp.MustCompile(`ORDER BY ([^)]*)$`)
	checked := 0
	for name, statement := range statements {
		if !strings.HasPrefix(name, "wallets balances address ") || !strings.Contains(name, " rows by ") {
			continue
		}
		shown := strings.Contains(name, "address shown")
		ordered := order.FindStringSubmatch(statement)
		if ordered == nil {
			t.Fatalf("%s ends with no order:\n%s", name, statement)
		}
		reference := walletsListReferenceRows(ordered[1])
		for _, search := range []any{nil, "%BVC%", "%wlb coin%", "%coin%", "%list%", "%customer000000000000_%",
			"%nothing%"} {
			for _, network := range []any{nil, f.blockchainID} {
				for _, offset := range []int{0, 4} {
					args := []any{network, search, shown, 4, offset}
					want, got := walletsListRead(t, console, reference, args...), walletsListRead(t, console, statement, args...)
					if got != want {
						t.Errorf("%s, network %v, search %v, offset %d:\n%s\nwant, as the balance view answers it:\n%s",
							name, network, search, offset, got, want)
					}
					checked++
				}
			}
		}
	}
	for _, name := range []string{"wallets balances address shown count", "wallets balances address hidden count"} {
		for _, search := range []any{nil, "%BVC%", "%wlb coin%", "%coin%", "%list%", "%customer%", "%nothing%"} {
			args := []any{nil, search, strings.Contains(name, "shown")}
			want := walletsListRead(t, console, walletsListReferenceCount, args...)
			if got := walletsListRead(t, console, statements[name], args...); got != want {
				t.Errorf("%s, search %v: %s, want %s", name, search, got, want)
			}
			checked++
		}
	}
	if checked < 12*7*2*2+14 {
		t.Fatalf("compared %d pages and counts: the list's statements moved", checked)
	}
	// Anti-vacuity: the credited gap is a balance row the list must find by its asset.
	var counted int64
	if err := f.db.Raw(`
		SELECT count(*) FROM wallet_asset_balances WHERE wallet_id = ? AND chain_asset_id = ?`, credited, beta).
		Row().Scan(&counted); err != nil || counted != 1 {
		t.Fatalf("premise: the credited gap is a balance row of its wallet (%d, %v)", counted, err)
	}
}
