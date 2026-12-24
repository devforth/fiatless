package xrploutbound

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	xrplruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl/runtime"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// rippled's validated ledgers as the scanner reads them over JSON-RPC: a header, and its transactions when asked.
type ledgerNode struct {
	mu      sync.Mutex
	ledgers map[uint64][]string
	head    uint64
}

func ledgerHash(position uint64) string { return fmt.Sprintf("%064X", position) }

func (n *ledgerNode) set(position uint64, transactions ...string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ledgers[position] = transactions
	n.head = max(n.head, position)
}

func (n *ledgerNode) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	var envelope struct {
		Method string           `json:"method"`
		Params []map[string]any `json:"params"`
	}
	if err := json.NewDecoder(request.Body).Decode(&envelope); err != nil || len(envelope.Params) != 1 {
		http.Error(writer, "bad request", http.StatusBadRequest)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	if envelope.Method == "server_info" {
		_ = json.NewEncoder(writer).Encode(map[string]any{"result": map[string]any{"status": "success",
			"info": map[string]any{"build_version": "2.2.0", "network_id": 1}}})
		return
	}
	n.mu.Lock()
	position := n.head
	if index, ok := envelope.Params[0]["ledger_index"].(float64); ok {
		position = uint64(index)
	}
	transactions, found := n.ledgers[position]
	n.mu.Unlock()
	if envelope.Method != "ledger" || !found {
		_, _ = writer.Write([]byte(`{"result":{"status":"error","error":"lgrNotFound"}}`))
		return
	}
	tree, body := strings.Repeat("0", 64), []json.RawMessage{}
	if len(transactions) > 0 {
		tree = strings.Repeat("AB", 32)
	}
	for _, transaction := range transactions {
		if envelope.Params[0]["transactions"] == true {
			body = append(body, json.RawMessage(transaction))
		}
	}
	_ = json.NewEncoder(writer).Encode(map[string]any{"result": map[string]any{
		"validated": true, "ledger_hash": ledgerHash(position), "ledger_index": position,
		"ledger": map[string]any{
			"ledger_hash": ledgerHash(position), "ledger_index": strconv.FormatUint(position, 10),
			"parent_hash": ledgerHash(position - 1), "closed": true,
			// Ripple epoch seconds.
			"close_time":       time.Now().Add(-time.Minute).Unix() - 946684800,
			"transaction_hash": tree, "transactions": body,
		},
	}})
}

// The network as the XRPL runtime provisions it against the node's validated ledger 1000, the one the sweep lane's
// accounts are read at: its scanner anchors there, as it boots in production. The treasury is bound and funded.
func newRuntimeFixture(t *testing.T, node *ledgerNode) (*fixture, map[string]func(context.Context) error) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'XRP', 'XRP')`, coinID, "xrp-"+suffix)
	mustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'XRPL', 'XRP', ?, true)`, chainID, "xrpl-"+suffix, coinID)
	mustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'XRPL sweep runtime test', 'XRP', 'testnet')`, blockchainID, chainID)
	mustExec(t, db, `
		INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
		       main_derivation_path, activated_at, created_by, change_reason)
		VALUES (?, 'local', 'xrpl', 144, ?, 'm/44h/144h/0h/0/0', now(), 'test', 'fixture')`, blockchainID,
		treasuryAddress)
	node.set(1000)
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	bundle, err := xrplruntime.New(db, chainxrpl.SourceConfig{URL: server.URL, Client: server.Client()},
		xrplruntime.Network{BlockchainID: blockchainID, Reference: xrplruntime.TestnetReference},
		xrplruntime.Config{Owner: "xrpl-sweep-runtime-test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision the XRPL runtime: %v", err)
	}
	tasks := map[string]func(context.Context) error{}
	for _, task := range bundle.Tasks() {
		tasks[strings.SplitN(task.Name, "-"+blockchainID.String(), 2)[0]] = task.Do
	}
	f := &fixture{db: db, blockchainID: blockchainID, signer: &fakeSigner{address: treasuryAddress}}
	if err := db.Raw(`SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`, blockchainID).
		Row().Scan(&f.assetID); err != nil {
		t.Fatal(err)
	}
	f.seedAccount(t)
	if f.store, err = NewStore(db); err != nil {
		t.Fatal(err)
	}
	return f, tasks
}

// The ledger's record of the sweep the node was handed: its deposit's AccountRoot falls by the amount and the fee,
// the treasury's rises by the amount.
func landedSweep(t *testing.T, blob, deposit string, amount, fee, depositBefore, treasuryBefore int64) (string, string) {
	t.Helper()
	raw, err := hex.DecodeString(blob)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := HashSignedBlob(raw)
	if err != nil {
		t.Fatal(err)
	}
	return hash, fmt.Sprintf(`{
		"Account": %[1]q, "Destination": %[2]q, "Fee": "%[3]d", "TransactionType": "Payment", "hash": %[4]q,
		"metaData": {"TransactionIndex": 0, "TransactionResult": "tesSUCCESS", "AffectedNodes": [
			{"ModifiedNode": {"LedgerEntryType": "AccountRoot",
				"FinalFields": {"Account": %[1]q, "Balance": "%[5]d"}, "PreviousFields": {"Balance": "%[6]d"}}},
			{"ModifiedNode": {"LedgerEntryType": "AccountRoot",
				"FinalFields": {"Account": %[2]q, "Balance": "%[7]d"}, "PreviousFields": {"Balance": "%[8]d"}}}
		]}}`, deposit, treasuryAddress, fee, hash, depositBefore-amount-fee, depositBefore,
		treasuryBefore+amount, treasuryBefore)
}

// A native XRPL sweep from its lane through the composed runtime: the scanner ingests its ledger and links it as the
// sweep's own, the confirmations post its legs and fee from chain effects, and only then does settlement end it: no
// settlement posting, its one fee hold released, the deposit debited the amount and the fee and the treasury credited
// the amount, each once; late work posts nothing new.
func TestALandedXRPLSweepPostsFromItsEffectsThroughTheComposedRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	node := &ledgerNode{ledgers: map[uint64][]string{}}
	base, tasks := newRuntimeFixture(t, node)
	s := sweepFixtureOn(t, base)
	id := s.sweep(t, sweepAmount, sweepFeeDrops)
	s.run(t)
	if got := s.state(t, id); got != "broadcast/1/-/1" || len(s.node.sent) != 1 {
		t.Fatalf("the sweep is %s with %d sent, want broadcast", got, len(s.node.sent))
	}
	hash, payment := landedSweep(t, s.node.sent[0], s.deposit.Address, 23_999_980, sweepFeeDrops, 25_000_000,
		50_000_000)
	node.set(1001, payment)
	settle := func() {
		t.Helper()
		for _, task := range []string{"canonical-xrpl-live", "canonical-xrpl-confirmation"} {
			if err := tasks[task](ctx); err != nil {
				t.Fatalf("run %s: %v", task, err)
			}
		}
		s.withWorker(t, sweepFeeDrops, func(worker *SweepWorker) {
			if err := worker.SettleNext(ctx); err != nil {
				t.Fatalf("settle: %v", err)
			}
		})
	}
	settle()
	if got := s.state(t, id); got != "confirmed/1/-/1" {
		t.Fatalf("the sweep is %s, want confirmed", got)
	}
	if got := s.scalar(t, `
		SELECT (SELECT count(*) FROM ledger_postings WHERE withdrawal_id = ?) || '/' ||
		       (SELECT string_agg(purpose || ':' || status || ':' || COALESCE(release_reason_code, '-'), ',')
		          FROM withdrawal_reservations WHERE withdrawal_id = ?) || '/' ||
		       COALESCE((SELECT string_agg(role.role, ',' ORDER BY role.role)
		                   FROM ledger_chain_transaction_roles AS role
		                   JOIN chain_transactions AS landed ON landed.id = role.chain_transaction_id
		                  WHERE landed.blockchain_id = ? AND landed.tx_hash = ?), '-')`,
		id, id, s.blockchainID, hash); got != "0/network_fee:released:posted_from_chain_effects/deposit,sweep" {
		t.Fatalf("the settled sweep left %s, want no settlement posting, its hold released and both its roles", got)
	}
	// Each effect's postings, netted: one line per effect, in byte order.
	moves := func() string {
		return s.scalar(t, `
			SELECT string_agg(line, ',' ORDER BY line COLLATE "C") FROM (
			    SELECT effect.address || '=' || trim_scale(sum(CASE posting.direction WHEN 'debit' THEN -posting.amount
			                                                   ELSE posting.amount END))::text AS line
			      FROM ledger_postings AS posting
			      JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
			      JOIN chain_events AS event ON event.id = effect.event_id
			      JOIN chain_transactions AS landed ON landed.id = event.chain_transaction_id
			     WHERE landed.blockchain_id = ? AND landed.tx_hash = ?
			     GROUP BY effect.id, effect.address) AS moved`, s.blockchainID, hash)
	}
	// The deposit's amount and fee, and the treasury's amount: one each, so the ledger moved -fee in all.
	lines := []string{s.deposit.Address + "=-0.00002", s.deposit.Address + "=-23.99998", treasuryAddress + "=23.99998"}
	slices.Sort(lines)
	want := strings.Join(lines, ",")
	if got := moves(); got != want {
		t.Fatalf("the sweep posted %s, want %s", got, want)
	}
	settle()
	if got := moves(); got != want {
		t.Fatalf("late work posted again: %s", got)
	}
}
