package repositories_test

import (
	"crypto/md5"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The transactions seeded, the i-th newest i seconds old. What each filter of the list picks of them is a rule on i, so
// the page a query must answer is known without SQL.
type transactionList struct {
	transactions, customers int
	main, quiet             testutil.OutboundAssetFixture
	// An asset of the main network that only the oldest fifth moved.
	oldAsset                uuid.UUID
	policy, quietPolicy     uuid.UUID
	policyVersion           int64
	idle, busy, few, wallet uuid.UUID
}

func md5ID(name string) uuid.UUID { return uuid.UUID(md5.Sum([]byte(name))) }

func (list transactionList) isQuiet(i int) bool { return i > list.transactions-1000 }

// Every tenth transaction is customer 1's; two of ten are a payout and a sweep, which pay no customer.
func (list transactionList) customer(i int) int {
	switch {
	case list.isQuiet(i) || i%10 == 3 || i%10 == 4:
		return 0
	case i%10 == 5:
		return 1
	}
	return 1 + i%list.customers
}

func (list transactionList) role(i int) string {
	switch {
	case !list.isQuiet(i) && i%10 == 3:
		return "payout"
	case !list.isQuiet(i) && i%10 == 4:
		return "sweep"
	}
	return "deposit"
}

func (list transactionList) asset(i int) uuid.UUID {
	switch {
	case list.isQuiet(i):
		return list.few
	case i > list.transactions*4/5:
		return list.oldAsset
	}
	return list.busy
}

func (transactionList) status(i int) string {
	switch i % 10000 {
	case 9000:
		return "reverted"
	case 9001:
		return "pending"
	}
	return "confirmed"
}

func newTransactionList(t *testing.T, db *gorm.DB, transactions, customers int) transactionList {
	t.Helper()
	list := transactionList{transactions: transactions, customers: customers,
		main:     testutil.SeedOutboundAssetFixture(t, db),
		quiet:    testutil.SeedOutboundAssetFixtureNamed(t, db, "evm-10", ""),
		oldAsset: uuid.New(),
	}
	list.idle, list.busy, list.few = list.main.NativeAssetID, list.main.TokenAssetID, list.quiet.TokenAssetID
	testutil.MustExec(t, db, `
		INSERT INTO chain_assets SELECT (jsonb_populate_record(asset, jsonb_build_object('id', ?::uuid,
		       'asset_key', 'evm:erc20:0x2222222222222222222222222222222222222222',
		       'identity', '{"contract_address":"0x2222222222222222222222222222222222222222"}'::jsonb))).*
		  FROM chain_assets AS asset WHERE id = ?`, list.oldAsset, list.busy)
	list.policy, list.policyVersion = seedAmountsConfirmationPolicy(t, db, list.main.BlockchainID)
	list.quietPolicy, _ = seedAmountsConfirmationPolicy(t, db, list.quiet.BlockchainID)
	list.wallet = seedActiveDepositWallet(t, db, list.main.BlockchainID, "0x1111111111111111111111111111111111111111")
	list.write(t, db, []listStatement{
		{`INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
			SELECT md5('w' || i)::uuid, '0x' || lpad(to_hex(i), 40, '0'), meta_id, 1000 + i, 'm/44''/60''/0''/0/' || i
			  FROM wallets, generate_series(1, ?::int) AS i WHERE id = ?`, []any{customers, list.wallet}},
		{`INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, actual_address_type, address, status,
		      history_sync_status, history_sync_completed_at, requested_by)
			SELECT md5('d' || i)::uuid, ?, md5('w' || i)::uuid, 'customer-' || i, 'evm_hex',
			       '0x' || lpad(to_hex(i), 40, '0'), 'active', 'completed', now(), 'list scale test'
			  FROM generate_series(1, ?::int) AS i`, []any{list.main.BlockchainID, customers}},
	})
	return list
}

type listStatement struct {
	sql  string
	args []any
}

// With the guards off; the effects, written last, keep the custody totals the harness checks.
func (transactionList) write(t *testing.T, db *gorm.DB, statements []listStatement) {
	t.Helper()
	testutil.WithTriggersDisabled(t, db, "chain_effects", func(tx *gorm.DB) {
		guarded := []string{"wallets", "deposit_wallets", "chain_transactions", "ledger_chain_transaction_roles", "chain_events"}
		for _, table := range guarded {
			testutil.MustExec(t, tx, `ALTER TABLE `+table+` DISABLE TRIGGER USER`)
		}
		for _, statement := range statements {
			testutil.MustExec(t, tx, statement.sql, statement.args...)
		}
		testutil.MustExec(t, tx, `SET CONSTRAINTS ALL IMMEDIATE`)
		for _, table := range guarded {
			testutil.MustExec(t, tx, `ALTER TABLE `+table+` ENABLE TRIGGER USER`)
		}
	})
}

// Writes the from-th to the to-th newest transaction.
func (list transactionList) seed(t *testing.T, db *gorm.DB, newest time.Time, from, to int) {
	t.Helper()
	made := fmt.Sprintf(`generate_series(%d, %d) AS i CROSS JOIN LATERAL (SELECT i > %d AS quiet) AS network`,
		from, to, list.transactions-1000)
	list.write(t, db, []listStatement{
		{`INSERT INTO chain_transactions (id, blockchain_id, tx_hash, inclusion_position, required_position,
		      inclusion_block_hash, succeeded, state, effective_policy_id, effective_policy_version,
		      required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
		      confirmation_calculated_at, scanner_stale, confirmed_at, reverted_at, metadata, created_at, updated_at)
			SELECT md5('tx' || i)::uuid, CASE WHEN quiet THEN ?::uuid ELSE ?::uuid END, '0x' || md5('h' || i) || md5('g' || i),
			       CASE WHEN state <> 'reverted' THEN 1 END, CASE WHEN state <> 'reverted' THEN 1 END,
			       CASE WHEN state <> 'reverted' THEN '0x' || md5('b') END, true, state,
			       CASE WHEN quiet THEN ?::uuid ELSE ?::uuid END, ?, 1, CASE WHEN state = 'confirmed' THEN 1 ELSE 0 END,
			       CASE WHEN state = 'confirmed' THEN 0 ELSE 1 END, CASE WHEN state = 'confirmed' THEN 100 ELSE 0 END, at, false,
			       CASE WHEN state = 'confirmed' THEN at END, CASE WHEN state = 'reverted' THEN at END, '{}', at, at
			  FROM ` + made + `
			 CROSS JOIN LATERAL (SELECT ?::timestamptz - make_interval(secs => i) AS at,
			       CASE i % 10000 WHEN 9000 THEN 'reverted' WHEN 9001 THEN 'detected' ELSE 'confirmed' END AS state) AS stated`,
			[]any{list.quiet.BlockchainID, list.main.BlockchainID, list.quietPolicy, list.policy, list.policyVersion, newest}},
		{`INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
			SELECT md5('tx' || i)::uuid, CASE WHEN quiet THEN ?::uuid ELSE ?::uuid END,
			       CASE WHEN quiet THEN 'deposit' WHEN i % 10 = 3 THEN 'withdrawal' WHEN i % 10 = 4 THEN 'sweep' ELSE 'deposit' END
			  FROM ` + made, []any{list.quiet.BlockchainID, list.main.BlockchainID}},
		{`INSERT INTO chain_events (id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind, source, status,
		      finality, allowlist_revision, event_time, block_position, block_hash)
			SELECT md5('ev' || i)::uuid, CASE WHEN quiet THEN ?::uuid ELSE ?::uuid END, md5('tx' || i)::uuid, 'list:' || i,
			       '0x' || md5('h' || i) || md5('g' || i), 'transfer', 'indexer', 'canonical', 'confirmed', 1,
			       ?::timestamptz - make_interval(secs => i), 1, '0x' || md5('b')
			  FROM ` + made, []any{list.quiet.BlockchainID, list.main.BlockchainID, newest}},
		{`INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id, address,
		      amount, raw_amount, kind)
			SELECT md5('ef' || i)::uuid, CASE WHEN quiet THEN ?::uuid ELSE ?::uuid END, md5('ev' || i)::uuid, 'list:1', 1,
			       CASE WHEN quiet THEN ?::uuid WHEN i > ?::int THEN ?::uuid ELSE ?::uuid END,
			       CASE WHEN customer > 0 THEN md5('w' || customer)::uuid END, '0x' || lpad(to_hex(customer), 40, '0'), 1, '1',
			       'balance_delta'
			  FROM ` + made + `
			 CROSS JOIN LATERAL (SELECT CASE WHEN quiet OR i % 10 IN (3, 4) THEN 0 WHEN i % 10 = 5 THEN 1
			       ELSE 1 + i % ?::int END AS customer) AS paid`,
			[]any{list.quiet.BlockchainID, list.main.BlockchainID, list.few, list.transactions * 4 / 5, list.oldAsset, list.busy,
				list.customers}},
	})
}

type transactionFilter struct {
	kind, name string
	set        func(*repositories.TransactionListQuery)
	picks      func(i int) bool
}

func (list transactionList) filters(newest time.Time) []transactionFilter {
	type query = repositories.TransactionListQuery
	recent, old := list.transactions/250, list.transactions*9/10
	at := func(i int) time.Time { return newest.Add(-time.Duration(i) * time.Second) }
	from, to := at(recent), at(old)
	filters := []transactionFilter{
		{"network", "main", func(q *query) { q.NetworkID = &list.main.BlockchainID }, func(i int) bool { return !list.isQuiet(i) }},
		{"network", "quiet", func(q *query) { q.NetworkID = &list.quiet.BlockchainID }, list.isQuiet},
		{"hash", "one", func(q *query) {
			q.TxHash = fmt.Sprintf("0x%x%x", md5.Sum(fmt.Append(nil, "h", old)), md5.Sum(fmt.Append(nil, "g", old)))
		},
			func(i int) bool { return i == old }},
		{"hash", "unknown", func(q *query) { q.TxHash = "0xdead" }, func(int) bool { return false }},
		{"created", "from recent", func(q *query) { q.CreatedFrom = &from }, func(i int) bool { return i <= recent }},
		{"created", "to old", func(q *query) { q.CreatedTo = &to }, func(i int) bool { return i > old }},
		{"cursor", "deep", func(q *query) { q.Cursor = &repositories.PageCursor{CreatedAt: to, ID: md5ID(fmt.Sprint("tx", old))} },
			func(i int) bool { return i > old }},
	}
	for name, id := range map[string]uuid.UUID{"busy": list.busy, "old": list.oldAsset, "few": list.few, "idle": list.idle} {
		filters = append(filters, transactionFilter{"asset", name, func(q *query) { q.AssetID = &id },
			func(i int) bool { return list.asset(i) == id }})
	}
	for name, customer := range map[string]int{"busiest": 1, "one": 77} {
		id, picks := md5ID(fmt.Sprint("d", customer)), func(i int) bool { return list.customer(i) == customer }
		filters = append(filters,
			transactionFilter{"wallet", name, func(q *query) { q.WalletID = &id }, picks},
			transactionFilter{"customer", name, func(q *query) { q.ExternalID = fmt.Sprint("customer-", customer) }, picks})
	}
	for _, status := range []string{"pending", "confirmed", "reverted"} {
		filters = append(filters, transactionFilter{"status", status, func(q *query) { q.Status = status },
			func(i int) bool { return list.status(i) == status }})
	}
	return append(filters,
		transactionFilter{"type", "payment", func(q *query) { q.Type = "payment" }, func(i int) bool { return list.customer(i) > 0 }},
		transactionFilter{"type", "payout", func(q *query) { q.Type = "payout" }, func(i int) bool { return list.role(i) == "payout" }},
		transactionFilter{"type", "sweep", func(q *query) { q.Type = "sweep" }, func(i int) bool { return list.role(i) == "sweep" }})
}

// Asks for each filter alone and with each filter of another kind, and holds the page to the rows the seed's rules pick.
func (list transactionList) askEveryPair(t *testing.T, db *gorm.DB, newest time.Time, limits bool) {
	t.Helper()
	store, err := repositories.NewSQLExternalAPIStore(db.Session(&gorm.Session{Logger: logger.Discard}), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	type asked struct {
		name string
		took time.Duration
	}
	var slowest []asked
	ask := func(filters ...transactionFilter) {
		const page = 101
		query := repositories.TransactionListQuery{Limit: page}
		name := "no filter"
		for _, filter := range filters {
			filter.set(&query)
			name = fmt.Sprintf("%s, %s %s", name, filter.kind, filter.name)
		}
		want, walked := make([]uuid.UUID, 0, page), 0
		picked := make([]int, len(filters))
		for i := 1; i <= list.transactions; i++ {
			every := true
			for index, filter := range filters {
				if filter.picks(i) {
					picked[index]++
				} else {
					every = false
				}
			}
			if every && len(want) < page {
				if want = append(want, md5ID(fmt.Sprint("tx", i))); len(want) == page {
					walked = i
				}
			}
		}
		if len(want) < page {
			walked = list.transactions
		}
		began := time.Now()
		records, err := store.ListTransactions(t.Context(), query)
		took := time.Since(began)
		got := make([]uuid.UUID, 0, len(records))
		for _, record := range records {
			got = append(got, record.ID)
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %d rows, %v; want the %d its filters pick", name, len(got), err, len(want))
		}
		// Only filters that each pick many transactions, and together none of the newest, may read the whole list.
		limit := time.Second
		if (len(picked) == 0 || slices.Min(picked) > 10_000) && walked > list.transactions/10 {
			limit = 15 * time.Second
		}
		if limits && took > limit {
			t.Errorf("%s: %s, past %s", name, took.Round(time.Millisecond), limit)
		}
		slowest = append(slowest, asked{name, took})
	}
	filters := list.filters(newest)
	ask()
	for index, filter := range filters {
		ask(filter)
		for _, other := range filters[index+1:] {
			if other.kind != filter.kind {
				ask(filter, other)
			}
		}
	}
	slices.SortFunc(slowest, func(a, b asked) int { return int(b.took - a.took) })
	for _, query := range slowest[:12] {
		t.Logf("%8s %s", query.took.Round(time.Millisecond), query.name)
	}
	t.Logf("%d queries", len(slowest))
}

// Every filter and pair answers its own rows, whichever end the list is read from (fewEffects).
func TestTheTransactionsListAnswersEveryPairOfFilters(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	list := newTransactionList(t, db, 20_000, 2_000)
	newest := time.Now().UTC().Truncate(time.Second)
	list.seed(t, db, newest, 1, list.transactions)
	testutil.MustExec(t, db, `ANALYZE`)
	list.askEveryPair(t, db, newest, false)
}

// At 1,000,000 transactions each filter and pair answers in a second, on statistics from when the install was small and
// on fresh ones: a filter that picks little reads what it picks, never the list. An asset or a customer moved often but
// long ago, or a busy customer's payouts, still walk it: 15 s, the merchant API's deadline for a read.
func TestTheTransactionsListAnswersEveryPairOfFiltersAtScale(t *testing.T) {
	testutil.Budget(t)
	testutil.StartOwnDiskPostgres(t)
	db := testutil.NewPostgresDB(t)
	list := newTransactionList(t, db, 1_000_000, 100_000)
	newest := time.Now().UTC().Truncate(time.Second)
	list.seed(t, db, newest, list.transactions-1999, list.transactions)
	testutil.MustExec(t, db, `ANALYZE`)
	list.seed(t, db, newest, 1, list.transactions-2000)
	// The first read of a row marks it committed, on disk; an install never meets a million unread ones in one request.
	for _, table := range []string{"chain_transactions", "ledger_chain_transaction_roles", "chain_events", "chain_effects"} {
		testutil.MustExec(t, db, `SELECT count(*) FROM `+table)
	}
	t.Run("statistics from before", func(t *testing.T) { list.askEveryPair(t, db, newest, true) })
	testutil.MustExec(t, db, `VACUUM (ANALYZE)`)
	t.Run("fresh statistics", func(t *testing.T) { list.askEveryPair(t, db, newest, true) })
}
