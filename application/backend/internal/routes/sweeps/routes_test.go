package sweeps_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/routes/sweeps"
	sweeprules "github.com/devforth/fiatless/application/backend/internal/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	testTreasury = "TSweepRouteTestTreasuryAddress1234"
	nile         = "0x2b6653dc"
)

type network struct {
	db       *gorm.DB
	id       uuid.UUID
	native   uuid.UUID
	deposits []deposit
}

type deposit struct {
	id      uuid.UUID
	address string
}

// A Tron network with its treasury bound and three customer addresses, as the owner.
func seedNetwork(t *testing.T, db *gorm.DB, reference string) network {
	t.Helper()
	coinID, chainID, networkID := uuid.New(), uuid.New(), uuid.New()
	suffix := networkID.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Tronix', 'TRX')`,
		coinID, "trx-"+suffix)
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'sweep route test', 'TRX', ?)`, networkID, chainID, string(models.TronTestnetNile))
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: networkID, Namespace: "tron", Reference: reference, NativeDecimals: 6,
		RequiredConfirmations: 1, ProvisioningReason: "sweep route test", VerificationSource: "test",
		Signer: &provisioning.SignerBinding{Profile: "local", DerivationScheme: "bip44", CoinType: 195,
			MainAddress: testTreasury, MainDerivationPath: "m/44'/195'/0'/0/0", ChangeReason: "sweep route test"},
	}}, "sweep-route-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	n := network{db: db, id: networkID}
	if err := db.Raw(`SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`, networkID).
		Row().Scan(&n.native); err != nil {
		t.Fatalf("read the native asset: %v", err)
	}
	// The native's policy row, enabled: what admits its sweeps.
	testutil.MustExec(t, db, `
		INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, changed_by, change_reason)
		VALUES (?, ?, 1, 'sweep-route-test', 'test')`, n.native, networkID)
	for index := range 3 {
		id := testutil.SeedDepositWallet(t, db, networkID, fmt.Sprintf("sweep-route-%d", index))
		var address string
		if err := db.Raw(`SELECT address FROM deposit_wallets WHERE id = ?`, id).Row().Scan(&address); err != nil {
			t.Fatalf("read the customer address: %v", err)
		}
		n.deposits = append(n.deposits, deposit{id: id, address: address})
	}
	return n
}

type move struct {
	kind                   models.WithdrawalKind
	from                   *deposit
	to, amount, status     string
	after                  *uuid.UUID
	failure, wait, hash    string
	landed                 *uuid.UUID
	createdAt, completedAt time.Time
}

// One withdrawals row as the planner and its lanes leave it; a queued gas top-up only together with its sweep.
func (n network) insert(t *testing.T, tx *gorm.DB, m move) uuid.UUID {
	t.Helper()
	id := uuid.New()
	var source *uuid.UUID
	var sourceAddress, maxFee, failure, message, wait, hash *string
	var nextAttempt, completed, broadcast, waitAt *time.Time
	if m.from != nil {
		fee := "1000000"
		source, sourceAddress, maxFee = &m.from.id, &m.from.address, &fee
	}
	if m.createdAt.IsZero() {
		m.createdAt = time.Now()
	}
	switch m.status {
	case "queued":
		nextAttempt = &m.createdAt
	case "failed":
		text := "a route test"
		failure, message, completed = &m.failure, &text, &m.completedAt
	case "confirmed":
		completed, broadcast = &m.completedAt, &m.createdAt
	}
	if m.wait != "" {
		wait, waitAt = &m.wait, &m.createdAt
	}
	if m.hash != "" {
		hash = &m.hash
	}
	testutil.MustExec(t, tx, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
			max_fee_atomic, after_withdrawal_id, amount, destination_type, destination_address, fee_policy,
			status, next_attempt_at, max_attempts, last_error, last_error_at, failure_code, failure_message,
			tx_hash, broadcast_at, chain_transaction_id, completed_at, requested_by, created_at,
			updated_at)
		SELECT ?, asset.blockchain_id, asset.id, ?, ?, ?, ?::numeric, ?,
		       ?::numeric, 'address', ?, 'normal', ?, ?, 20, ?, ?, ?, ?, ?, ?, ?, ?, 'sweep-route-test', ?,
		       GREATEST(?::timestamptz, ?::timestamptz)
		  FROM chain_assets AS asset WHERE asset.id = ? AND asset.blockchain_id = ?`,
		id, string(m.kind), source, sourceAddress, maxFee, m.after, m.amount, m.to, m.status, nextAttempt,
		wait, waitAt, failure, message, hash, broadcast, m.landed, completed, m.createdAt, m.createdAt,
		completed, n.native, n.id)
	return id
}

// A transaction the scanner recorded for a move, confirmed, with its fee.
func (n network) landed(t *testing.T, hash, fee string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, n.db, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, state, effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
		       progress_percent, confirmation_calculated_at, confirmed_at, inclusion_position, inclusion_block_hash,
		       fee, raw_fee)
		SELECT ?, head.blockchain_id, ?, 'confirmed', head.policy_id, head.policy_version, 1, 1, 0, 100,
		       clock_timestamp(), clock_timestamp(), 1, repeat('0', 64), ?::numeric, ?
		  FROM confirmation_policy_heads AS head WHERE head.blockchain_id = ?`, id, hash, fee, fee, n.id)
	return id
}

type opener struct {
	run    func(context.Context, uuid.UUID) (sweeprules.Outcome, error)
	opened int
}

func (o *opener) QueueSessionsNow(context.Context, uuid.UUID) error {
	o.opened++
	return nil
}

type runner struct{ opener }

func (r *runner) RunNow(ctx context.Context, networkID uuid.UUID) (sweeprules.Outcome, error) {
	return r.run(ctx, networkID)
}

// The routes as the console's service key reaches them, mounted bare.
func serve(t *testing.T, handler *sweeps.Handler, method, path, body string) (int, map[string]any) {
	t.Helper()
	router := routes.NewRouter()
	handler.Register(router)
	digest := sha256.Sum256([]byte("sweep-route-secret"))
	verifier, err := apiauth.NewVerifier(`[{"id":"console","sha256":"` + hex.EncodeToString(digest[:]) +
		`","scopes":["admin:sweep"]}]`)
	if err != nil {
		t.Fatal(err)
	}
	principal, _ := verifier.Authenticate("sweep-route-secret")
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request = request.WithContext(reqctx.WithRequestID(apiauth.WithPrincipal(request.Context(), principal), "sweeps"))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	decoded := map[string]any{}
	if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("%s %s answered %d, not JSON: %s", method, path, response.Code, response.Body.String())
	}
	return response.Code, decoded
}

func errorCode(body map[string]any) string {
	detail, _ := body["error"].(map[string]any)
	code, _ := detail["code"].(string)
	return code
}

// Sweep now answers what the planner's pass queued and, most first, why the rest queued nothing; the lane's own open
// is never asked when the planner plans the network.
func TestSweepNowAnswersWhatThePassQueuedAndWhyTheRestWaits(t *testing.T) {
	t.Parallel()
	n := seedNetwork(t, testutil.NewPostgresDB(t), nile)
	topUp, sweep := uuid.New(), uuid.New()
	planned := &runner{opener{run: func(_ context.Context, id uuid.UUID) (sweeprules.Outcome, error) {
		if id != n.id {
			return sweeprules.Outcome{}, fmt.Errorf("ran network %s", id)
		}
		return sweeprules.Outcome{Queued: []uuid.UUID{topUp, sweep}, Reasons: map[string]int{
			sweeprules.ReasonUsedBefore: 1, sweeprules.ReasonBelowMinimum: 3, sweeprules.ReasonInFlight: 1,
			sweeprules.ReasonPaymentWaits: 1}}, nil
	}}}
	now := func(handler *sweeps.Handler, body string) (int, map[string]any) {
		return serve(t, handler, http.MethodPost, "/api/v1/sweeps/sessions", body)
	}
	body := `{"network_id":"` + n.id.String() + `"}`

	status, answer := now(sweeps.NewHandler(n.db, map[uuid.UUID]sweeps.SessionOpener{n.id: planned}, nil), body)
	if status != http.StatusOK || planned.opened != 0 {
		t.Fatalf("Sweep now: %d %v (the lane's own open asked %d times)", status, answer, planned.opened)
	}
	if got := fmt.Sprint(answer["queued"]); got != fmt.Sprint([]any{topUp.String(), sweep.String()}) {
		t.Fatalf("queued %v, want the top-up and its sweep", got)
	}
	want := []any{
		map[string]any{"reason": "below_minimum", "count": float64(3)},
		map[string]any{"reason": "in_flight", "count": float64(1)},
		map[string]any{"reason": "payment_waits", "count": float64(1)},
		map[string]any{"reason": "used_before_fiatless", "count": float64(1)},
	}
	if got := answer["reasons"].([]any); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("reasons %v, want the most named first, then by name: %v", got, want)
	}

	quiet := &runner{opener{run: func(context.Context, uuid.UUID) (sweeprules.Outcome, error) {
		return sweeprules.Outcome{}, nil
	}}}
	if status, answer := now(sweeps.NewHandler(n.db, map[uuid.UUID]sweeps.SessionOpener{n.id: quiet}, nil),
		body); status != http.StatusOK || len(answer["queued"].([]any)) != 0 || len(answer["reasons"].([]any)) != 0 {
		t.Fatalf("a pass that found nothing: %d %v, want empty lists, never null", status, answer)
	}

	for name, run := range map[string]func(context.Context, uuid.UUID) (sweeprules.Outcome, error){
		"a network the planner does not plan": func(context.Context, uuid.UUID) (sweeprules.Outcome, error) {
			return sweeprules.Outcome{}, fmt.Errorf("composed elsewhere: %w", sweeprules.ErrUnplannedNetwork)
		},
	} {
		handler := sweeps.NewHandler(n.db, map[uuid.UUID]sweeps.SessionOpener{n.id: &runner{opener{run: run}}}, nil)
		if status, answer := now(handler, body); status != http.StatusConflict || errorCode(answer) != "lane_disabled" {
			t.Fatalf("%s: %d %v, want 409 lane_disabled", name, status, answer)
		}
	}
	failing := &runner{opener{run: func(context.Context, uuid.UUID) (sweeprules.Outcome, error) {
		return sweeprules.Outcome{Queued: []uuid.UUID{sweep}}, errors.New("the database went away")
	}}}
	if status, answer := now(sweeps.NewHandler(n.db, map[uuid.UUID]sweeps.SessionOpener{n.id: failing}, nil),
		body); status != http.StatusInternalServerError || answer["queued"] != nil {
		t.Fatalf("a failed pass: %d %v, want 500 naming nothing queued", status, answer)
	}
	if status, answer := now(sweeps.NewHandler(n.db, nil, nil), body); status != http.StatusConflict ||
		errorCode(answer) != "lane_disabled" {
		t.Fatalf("no lane here: %d %v, want 409 lane_disabled", status, answer)
	}
	if status, _ := now(sweeps.NewHandler(n.db, nil, nil), `{"network_id":"`+uuid.NewString()+`"}`); status !=
		http.StatusNotFound {
		t.Fatalf("an unknown network: %d, want 404", status)
	}
	if status, _ := now(sweeps.NewHandler(n.db, nil, nil), `{"network":"x"}`); status != http.StatusBadRequest {
		t.Fatalf("an unknown member: %d, want 400", status)
	}
}

type noFamily struct{}

func (noFamily) Price(context.Context, sweeprules.Candidate) (sweeprules.Plan, error) {
	return sweeprules.Plan{}, errors.New("nothing is priced on a network no scanner has read")
}

// The planner itself answers through the route: a network no scanner has read yet waits.
func TestSweepNowRunsThePlannerPastItsSwitch(t *testing.T) {
	t.Parallel()
	n := seedNetwork(t, testutil.NewPostgresDB(t), nile)
	testutil.MustExec(t, n.db, `
		INSERT INTO chain_sweep_switches (blockchain_id, enabled, changed_by, change_reason)
		VALUES (?, false, 'operator:test', 'fee spike')`, n.id)
	planner, err := sweeprules.NewPlanner(n.db, func(context.Context) error { return nil }, "sweep-route-test",
		map[uuid.UUID]sweeprules.Family{n.id: noFamily{}})
	if err != nil {
		t.Fatal(err)
	}
	// As a composition hands it over: the planner, with the lane's own open beside it.
	composed := struct {
		*sweeprules.Planner
		*opener
	}{planner, &opener{}}
	status, answer := serve(t, sweeps.NewHandler(n.db, map[uuid.UUID]sweeps.SessionOpener{n.id: composed}, nil),
		http.MethodPost, "/api/v1/sweeps/sessions", `{"network_id":"`+n.id.String()+`"}`)
	want := []any{map[string]any{"reason": sweeprules.ReasonWaiting, "count": float64(1)}}
	if status != http.StatusOK || len(answer["queued"].([]any)) != 0 ||
		fmt.Sprint(answer["reasons"]) != fmt.Sprint(want) || composed.opened != 0 {
		t.Fatalf("Sweep now through the planner: %d %v, want it waiting for the scanner", status, answer)
	}
}

// A Bitcoin-like lane: its network's payouts spend only what its sweeps bring in.
type coupledOpener struct {
	opener
	payouts bool
}

func (o *coupledOpener) PayoutsNeedAutoSweep() bool { return o.payouts }

// A lane this process left out, and why.
type skippedLane string

func (skippedLane) QueueSessionsNow(context.Context, uuid.UUID) error { return errors.New("left out") }

func (s skippedLane) SweepLaneSkipped() string { return string(s) }

// Auto sweep stays on while the network's payouts need it; with payouts off a person may turn it off.
func TestAutoSweepStaysOnWhilePayoutsNeedIt(t *testing.T) {
	t.Parallel()
	n := seedNetwork(t, testutil.NewPostgresDB(t), nile)
	path, off := "/api/v1/sweeps/networks/"+n.id.String(), `{"enabled":false,"reason":"fee spike"}`
	switchedOff := func() int64 {
		var count int64
		if err := n.db.Raw(`SELECT count(*) FROM chain_sweep_switches WHERE blockchain_id = ? AND NOT enabled`, n.id).
			Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		return count
	}
	coupled := &coupledOpener{payouts: true}
	handler := sweeps.NewHandler(n.db, map[uuid.UUID]sweeps.SessionOpener{n.id: coupled}, nil)
	// The network page warns by it when Auto sweep was off before payouts were turned on.
	listed := func() any {
		_, body := serve(t, handler, http.MethodGet, "/api/v1/sweeps/assets?network_id="+n.id.String(), "")
		return body["payouts_need_auto_sweep"]
	}
	if status, body := serve(t, handler, http.MethodPost, path, off); status != http.StatusConflict ||
		errorCode(body) != "payouts_need_auto_sweep" || switchedOff() != 0 || listed() != true {
		t.Fatalf("Auto sweep off under payouts: %d %v, %d switched off, listed %v", status, body, switchedOff(), listed())
	}
	coupled.payouts = false
	if listed() != false {
		t.Fatalf("payouts off, and the network page still says %v", listed())
	}
	if status, body := serve(t, handler, http.MethodPost, path, off); status != http.StatusOK || switchedOff() != 1 {
		t.Fatalf("Auto sweep off with payouts off: %d %v, %d switched off", status, body, switchedOff())
	}
}

// A lane left out for a reason is named on the network page, and Sweep now refuses it with that reason.
func TestALaneLeftOutIsNamedAndSweepNowRefusesIt(t *testing.T) {
	t.Parallel()
	n := seedNetwork(t, testutil.NewPostgresDB(t), nile)
	const reason = "no wallet-history lane is composed"
	handler := sweeps.NewHandler(n.db, map[uuid.UUID]sweeps.SessionOpener{n.id: skippedLane(reason)}, nil)
	assets := "/api/v1/sweeps/assets?network_id=" + n.id.String()
	if status, body := serve(t, handler, http.MethodGet, assets, ""); status != http.StatusOK ||
		body["lane_enabled"] != false || body["lane_reason"] != reason {
		t.Fatalf("the network page of a lane left out: %d %v", status, body)
	}
	status, body := serve(t, handler, http.MethodPost, "/api/v1/sweeps/sessions", `{"network_id":"`+n.id.String()+`"}`)
	detail, _ := body["error"].(map[string]any)
	if message, _ := detail["message"].(string); status != http.StatusConflict ||
		errorCode(body) != "lane_disabled" || !strings.Contains(message, reason) {
		t.Fatalf("Sweep now on a lane left out: %d %v", status, body)
	}
	if status, body := serve(t, sweeps.NewHandler(n.db, nil, nil), http.MethodGet, assets, ""); status !=
		http.StatusOK || body["lane_enabled"] != false || body["lane_reason"] != nil {
		t.Fatalf("the network page with no lane at all: %d %v", status, body)
	}
}

// A person's stop reads as declined, with the amounts their next set starts from; their set ends it.
func TestAStoppedAssetReadsDeclinedUntilAPersonSetsIt(t *testing.T) {
	t.Parallel()
	n := seedNetwork(t, testutil.NewPostgresDB(t), nile)
	handler := sweeps.NewHandler(n.db, nil, nil)
	set := func(body string) {
		t.Helper()
		if status, answer := serve(t, handler, http.MethodPost, "/api/v1/sweeps/assets/"+n.native.String(), body); status !=
			http.StatusOK {
			t.Fatalf("set %s: %d %v", body, status, answer)
		}
	}
	read := func() string {
		t.Helper()
		_, state := serve(t, handler, http.MethodGet, "/api/v1/sweeps/assets?network_id="+n.id.String(), "")
		native := state["assets"].([]any)[0].(map[string]any)
		return fmt.Sprintf("%v %v %v %v", native["sweep_enabled"], native["declined"], native["minimum_sweep_amount"],
			native["source"])
	}
	// A policy no default wrote reads set, whoever wrote it.
	if got := read(); got != "true false 1 set" {
		t.Fatalf("an asset its policy sweeps reads %s", got)
	}
	set(`{"sweep_enabled": false, "reason": "fee spike"}`)
	if got := read(); got != "false true 1 set" {
		t.Fatalf("a stopped asset reads %s, want it declined at the amounts it kept", got)
	}
	set(`{"sweep_enabled": true, "minimum_sweep_amount": "2", "reason": "fees are back"}`)
	if got := read(); got != "true false 2 set" {
		t.Fatalf("an asset set again reads %s", got)
	}
}

// The network page's list: each move newest first, what a queued one waits on, its fee once landed, never a payout
// or another network's move; the last sweep is the newest confirmed one. Read as the API process's role.
func TestTheSweepListShowsEachMoveAndWhatItWaitsOn(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	n, other := seedNetwork(t, db, nile), seedNetwork(t, db, "0x94a9059e")
	at := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	landed := n.landed(t, "aa"+strings.Repeat("0", 62), "1.5")

	hold := uuid.New()
	testutil.WithTriggersDisabled(t, db, "payment_holds", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `INSERT INTO payment_holds (id, blockchain_id, chain_transaction_id, deposit_wallet_id,
			chain_asset_id, amount) VALUES (?, ?, ?, ?, ?, 6)`, hold, n.id, landed, n.deposits[0].id, n.native)
	})

	var confirmed, stale, readyTopUp, readySweep, gasTopUp, gasSweep, thereTopUp, thereSweep, returned uuid.UUID
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		confirmed = n.insert(t, tx, move{kind: models.WithdrawalKindSweep, from: &n.deposits[0], to: testTreasury,
			amount: "12.5", status: "confirmed", hash: "aa" + strings.Repeat("0", 62), landed: &landed,
			createdAt: at, completedAt: at.Add(time.Minute)})
		stale = n.insert(t, tx, move{kind: models.WithdrawalKindSweep, from: &n.deposits[0], to: testTreasury,
			amount: "3", status: "failed", failure: "sweep_stale", createdAt: at.Add(2 * time.Minute),
			completedAt: at.Add(3 * time.Minute)})
		readyTopUp = n.insert(t, tx, move{kind: models.WithdrawalKindGasTopUp, to: n.deposits[1].address,
			amount: "2", status: "confirmed", hash: "bb" + strings.Repeat("0", 62), landed: &landed,
			createdAt: at.Add(4 * time.Minute), completedAt: at.Add(5 * time.Minute)})
		other.insert(t, tx, move{kind: models.WithdrawalKindSweep, from: &other.deposits[0], to: testTreasury,
			amount: "9", status: "failed", failure: "sweep_stale", createdAt: at, completedAt: at.Add(time.Minute)})
		// A top-up that found its gas already there ends unsent and its sweep goes on (outbound.ToppedUp): the sweep
		// waits on its own reason, never on gas.
		thereTopUp = n.insert(t, tx, move{kind: models.WithdrawalKindGasTopUp, to: n.deposits[0].address,
			amount: "2", status: "failed", failure: "gas_already_there", createdAt: at.Add(9 * time.Minute),
			completedAt: at.Add(10 * time.Minute)})
		thereSweep = n.insert(t, tx, move{kind: models.WithdrawalKindSweep, from: &n.deposits[0], to: testTreasury,
			amount: "4", status: "queued", after: &thereTopUp, wait: "deposit_nonce_unproven",
			createdAt: at.Add(11 * time.Minute)})
		// A held payment sent to the shop's address is no sweep, so it is not the last one either.
		returned = n.insert(t, tx, move{kind: models.WithdrawalKindSweep, from: &n.deposits[0], to: "TShopAddress",
			amount: "6", status: "confirmed", hash: "cc" + strings.Repeat("0", 62), landed: &landed,
			createdAt: at.Add(12 * time.Minute), completedAt: at.Add(13 * time.Minute)})
		testutil.MustExec(t, tx, `UPDATE withdrawals SET payment_hold_id = ? WHERE id = ?`, hold, returned)
	})
	if err := db.Transaction(func(tx *gorm.DB) error {
		readySweep = n.insert(t, tx, move{kind: models.WithdrawalKindSweep, from: &n.deposits[1], to: testTreasury,
			amount: "7", status: "queued", after: &readyTopUp, wait: "treasury_requires_destination_tag",
			createdAt: at.Add(6 * time.Minute)})
		gasTopUp = n.insert(t, tx, move{kind: models.WithdrawalKindGasTopUp, to: n.deposits[2].address, amount: "2",
			status: "queued", createdAt: at.Add(7 * time.Minute)})
		gasSweep = n.insert(t, tx, move{kind: models.WithdrawalKindSweep, from: &n.deposits[2], to: testTreasury,
			amount: "8", status: "queued", after: &gasTopUp, createdAt: at.Add(8 * time.Minute)})
		return nil
	}); err != nil {
		t.Fatalf("queue the moves: %v", err)
	}
	testutil.MustExec(t, db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount,
		       destination_type, destination_address, fee_policy, status, next_attempt_at, requested_by, external_id,
		       created_at, updated_at)
		SELECT gen_random_uuid(), blockchain_id, id, 1, 'address',
		       'TSweepRouteTestPayoutDestination12', 'normal', 'queued', clock_timestamp(), 'merchant', 'refund-1',
		       clock_timestamp(), clock_timestamp()
		  FROM chain_assets WHERE id = ?`, n.native)
	// The payout lane's last reading: the treasury funds 1 TRX and the ledger covers 5. A top-up of 2 waits for
	// funds; a sweep of 4 leaves a customer's address and never does.
	testutil.MustExec(t, db, `INSERT INTO treasury_payout_headroom (blockchain_id, chain_asset_id, fundable, covered)
		VALUES (?, ?, 1, 5)`, n.id, n.native)

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		handler := sweeps.NewHandler(runtime, nil, nil)
		status, body := serve(t, handler, http.MethodGet, "/api/v1/sweeps?network_id="+n.id.String(), "")
		if status != http.StatusOK || body["network_id"] != n.id.String() {
			t.Fatalf("list: %d %v", status, body)
		}
		listed := body["sweeps"].([]any)
		var ids []string
		for _, entry := range listed {
			ids = append(ids, entry.(map[string]any)["id"].(string))
		}
		if want := []string{returned.String(), thereSweep.String(), thereTopUp.String(), gasSweep.String(), gasTopUp.String(),
			readySweep.String(), readyTopUp.String(), stale.String(), confirmed.String()}; !slices.Equal(ids, want) {
			t.Fatalf("listed %v, want the nine moves newest first and no payout or other network's: %v", ids, want)
		}
		row := func(id uuid.UUID) map[string]any { return listed[slices.Index(ids, id.String())].(map[string]any) }
		for id, want := range map[uuid.UUID]map[string]any{
			returned: {"kind": "held_payment", "status": "confirmed", "destination_address": "TShopAddress"},
			thereSweep: {"kind": "sweep", "status": "queued", "waiting_code": "deposit_nonce_unproven",
				"after_withdrawal_id": thereTopUp.String()},
			thereTopUp: {"kind": "gas_top_up", "status": "failed", "failure_code": "gas_already_there",
				"waiting_code": nil, "tx_hash": nil},
			gasSweep: {"kind": "sweep", "status": "queued", "waiting_code": "gas_top_up",
				"after_withdrawal_id": gasTopUp.String(), "source_address": n.deposits[2].address, "amount": "8"},
			gasTopUp: {"kind": "gas_top_up", "status": "queued", "waiting_code": "treasury_funds_insufficient",
				"source_address": nil, "destination_address": n.deposits[2].address},
			readySweep: {"status": "queued", "waiting_code": "treasury_requires_destination_tag",
				"after_withdrawal_id": readyTopUp.String()},
			stale: {"status": "failed", "failure_code": "sweep_stale", "waiting_code": nil, "fee": nil, "tx_hash": nil},
			confirmed: {"status": "confirmed", "fee": "1.5", "tx_hash": "aa" + strings.Repeat("0", 62),
				"amount": "12.5", "symbol": "TRX", "asset_key": "native", "destination_address": testTreasury},
		} {
			got := row(id)
			for field, value := range want {
				if fmt.Sprint(got[field]) != fmt.Sprint(value) {
					t.Errorf("%s reads %s = %v, want %v: %v", id, field, got[field], value, got)
				}
			}
		}
		completed, err := time.Parse(time.RFC3339Nano, row(confirmed)["completed_at"].(string))
		if err != nil || !completed.Equal(at.Add(time.Minute)) {
			t.Fatalf("the confirmed sweep completed %v (%v), want %v", row(confirmed)["completed_at"], err,
				at.Add(time.Minute))
		}

		status, state := serve(t, handler, http.MethodGet, "/api/v1/sweeps/assets?network_id="+n.id.String(), "")
		last, err := time.Parse(time.RFC3339Nano, fmt.Sprint(state["last_sweep_at"]))
		if status != http.StatusOK || err != nil || !last.Equal(at.Add(time.Minute)) {
			t.Fatalf("the last sweep reads %v (%d, %v), want the confirmed sweep's %v, never a top-up's or failure's",
				state["last_sweep_at"], status, err, at.Add(time.Minute))
		}
		if status, body := serve(t, handler, http.MethodGet, "/api/v1/sweeps", ""); status != http.StatusBadRequest {
			t.Fatalf("a list with no network: %d %v, want 400", status, body)
		}
		// A filter naming no network is the request's mistake, as on the merchant API.
		for _, list := range []string{"/api/v1/sweeps", "/api/v1/sweeps/assets"} {
			for query, message := range map[string]string{
				"?network_id=" + uuid.NewString(): "network_id names no network on this install",
				"?network_id=not-a-uuid":          "network_id must be a uuid",
				"?network_id=" + n.id.String() + "&network_id=" + uuid.NewString(): "the query takes network_id once " +
					"and nothing else",
				"?network_id=" + n.id.String() + "&limit=5": "the query takes network_id once and nothing else",
				"?network_id=" + n.id.String() + "&%zz=1":   "invalid query string",
			} {
				status, body := serve(t, handler, http.MethodGet, list+query, "")
				detail, _ := body["error"].(map[string]any)
				if status != http.StatusBadRequest || errorCode(body) != "invalid_request" ||
					detail["field"] != "network_id" || detail["message"] != message {
					t.Fatalf("%s%s: %d %v, want 400 naming network_id: %s", list, query, status, body, message)
				}
			}
		}
	})
}

// Failed internal moves stay, so a network's list and its last sweep read by index: past none of them.
func TestTheSweepListAndTheLastSweepReadByIndexPastFailedMoves(t *testing.T) {
	t.Parallel()
	const failed = 3000
	db := testutil.NewPostgresDB(t)
	n := seedNetwork(t, db, nile)
	at := time.Now().Add(-48 * time.Hour).Truncate(time.Microsecond)
	landed := n.landed(t, "cc"+strings.Repeat("0", 62), "0.1")
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		n.insert(t, tx, move{kind: models.WithdrawalKindSweep, from: &n.deposits[0], to: testTreasury, amount: "5",
			status: "confirmed", hash: "cc" + strings.Repeat("0", 62), landed: &landed, createdAt: at,
			completedAt: at.Add(time.Minute)})
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
				max_fee_atomic, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, failure_code, failure_message, completed_at, requested_by, created_at, updated_at)
			SELECT gen_random_uuid(), asset.blockchain_id, asset.id, 'sweep', ?,
			       ?, 1, 1, 'address', ?, 'normal', 'failed', NULL, 'sweep_stale', 'a scale test',
			       ?::timestamptz + make_interval(mins => g + 1), 'sweep-route-scale',
			       ?::timestamptz + make_interval(mins => g), ?::timestamptz + make_interval(mins => g + 1)
			  FROM chain_assets AS asset, generate_series(1, ?) AS g
			 WHERE asset.id = ? AND asset.blockchain_id = ?`,
			n.deposits[0].id, n.deposits[0].address, testTreasury, at, at, at, failed, n.native, n.id)
	})
	testutil.MustExec(t, db, `ANALYZE withdrawals`)

	for _, read := range []struct {
		name, path string
		most       int64
	}{
		{"the list", "/api/v1/sweeps?network_id=" + n.id.String(), 3 * 50},
		{"the last sweep", "/api/v1/sweeps/assets?network_id=" + n.id.String(), 10},
	} {
		if err := db.Transaction(func(tx *gorm.DB) error {
			before := testutil.RowsRead(t, tx, "withdrawals")
			status, body := serve(t, sweeps.NewHandler(tx, nil, nil), http.MethodGet, read.path, "")
			if status != http.StatusOK {
				t.Fatalf("%s: %d %v", read.name, status, body)
			}
			if got := testutil.RowsRead(t, tx, "withdrawals") - before; got > read.most {
				t.Errorf("%s read %d withdrawals under %d failed sweeps, want at most %d", read.name, got, failed,
					read.most)
			}
			if read.name == "the list" && len(body["sweeps"].([]any)) != 50 {
				t.Errorf("the list answered %d sweeps, want its 50 newest", len(body["sweeps"].([]any)))
			}
			if last, _ := body["last_sweep_at"].(string); read.name == "the last sweep" && last == "" {
				t.Errorf("the last sweep reads %v, want the confirmed one", body["last_sweep_at"])
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
