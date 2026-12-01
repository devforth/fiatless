package solanaoutbound

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/testutil"
	"fiatless/pkg/utils"
	keywallet "fiatless/pkg/wallet"

	bin "github.com/gagliardetto/binary"
	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/programs/token"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Two signatures at the base fee: what every consolidation holds and the treasury pays.
const sweepFee = 2 * testFee

// The node as a sweep meets it: the treasury's balance and token account, the dry run, and the send.
type sweepNode struct {
	treasuryNode
	outcome SendOutcome
	sends   []string
	// Runs inside the dry run, between the claim and the signing.
	onSimulate func()
}

func (n *sweepNode) Simulate(ctx context.Context, transaction []byte) (any, error) {
	if n.onSimulate != nil {
		n.onSimulate()
	}
	return n.treasuryNode.Simulate(ctx, transaction)
}

// An accepted send answers as NodeRPC does when the cluster already processed the bytes: with no signature.
func (n *sweepNode) Send(_ context.Context, encoded string) (SendOutcome, string, error) {
	n.sent++
	n.sends = append(n.sends, encoded)
	if n.outcome == "" || n.outcome == SendAccepted {
		return SendAccepted, "", nil
	}
	return n.outcome, "", errors.New("connection reset")
}

// "Already processed" names no signature: the send is accepted under the hash of the very bytes the cluster holds.
func TestAnAlreadyProcessedSolanaSendIsRecordedAsAccepted(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(scannedHeight, scannedHeight+100))
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, string) (SendOutcome, string, error) { return SendAccepted, "", nil })
	if err != nil || outcome != SendAccepted {
		t.Fatalf("an already processed send recorded %s, %v; want accepted", outcome, err)
	}
	if got := f.scalar(t, `
		SELECT withdrawal.status || '/' || attempt.status || '/' || attempt.provider_reference
		  FROM withdrawals AS withdrawal
		  JOIN outbound_broadcast_attempts AS attempt ON attempt.withdrawal_id = withdrawal.id
		 WHERE withdrawal.id = ?`, f.withdrawalID); got != "broadcast/accepted/"+prepared.TxHash {
		t.Fatalf("withdrawal/attempt/reference = %s, want broadcast/accepted/%s", got, prepared.TxHash)
	}
}

// One seed's treasury (index 0) and deposit wallet (index 7); SOL and one SPL token swept by policy, 100 of each.
type sweepFixture struct {
	*fixture
	generator         *keywallet.SLIP10Ed25519KeyGenerator
	treasury, deposit *KeySigner
	wallet            uuid.UUID
	token             splToken
	node              *sweepNode
}

func seedKey(t *testing.T, generator *keywallet.SLIP10Ed25519KeyGenerator, index uint32) *KeySigner {
	t.Helper()
	private, err := generator.CreateEd25519PrivateKey(utils.SolanaCoinType, 0, 0, index)
	if err != nil {
		t.Fatal(err)
	}
	key := ed25519.PrivateKey(private)
	signer, err := NewKeySigner(&key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func newSweepFixture(t *testing.T) *sweepFixture {
	t.Helper()
	generator := keywallet.NewSLIP10Ed25519KeyGenerator(depositKeysTestMnemonic, "")
	s := &sweepFixture{
		generator: generator, treasury: seedKey(t, generator, 0), deposit: seedKey(t, generator, 7),
		wallet: uuid.New(), node: &sweepNode{treasuryNode: treasuryNode{treasury: fundedTreasury}},
	}
	s.fixture = newNetworkFixtureFor(t, s.treasury.Address())
	s.token = s.listSPL(t, 1)[0]
	for _, asset := range []uuid.UUID{s.nativeAssetID, s.token.assetID} {
		mustExec(t, s.db, `UPDATE chain_asset_states SET sweep_enabled = true WHERE chain_asset_id = ?`, asset)
		mustExec(t, s.db, `
			INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount,
			       created_by, change_reason)
			VALUES (?, ?, 0.000001, 0, 'solana-test', 'test')`, asset, s.blockchainID)
	}
	meta := uuid.New()
	mustExec(t, s.db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		meta, s.treasury.Address(), s.blockchainID)
	mustExec(t, s.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 7, ?, now(), now())`,
		s.wallet, s.deposit.Address(), meta, generator.GetDerivationPath(utils.SolanaCoinType, 0, 0, 7))
	mustExec(t, s.db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, requested_address_type,
		       actual_address_type, address, status, history_sync_status, attempt_count, max_attempts,
		       next_attempt_at, completed_at, requested_by)
		VALUES (?, ?, ?, 'sweep-test', 'seeded', 'seeded', ?, 'active', 'pending', 1, 1, NULL, clock_timestamp(),
		       'solana-test')`, s.wallet, s.blockchainID, s.wallet, s.deposit.Address())
	return s
}

// A queued sweep of the deposit wallet's asset to the treasury, as the planner writes it.
func (s *sweepFixture) sweep(t *testing.T, asset uuid.UUID, amount string, maxFee int64) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, s.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, kind, source_wallet_id, source_address,
			max_fee_atomic, amount, raw_amount, destination_type, destination_address, fee_policy, status,
			max_attempts, next_attempt_at, requested_by, created_at, updated_at
		) SELECT ?, state.blockchain_id, state.chain_asset_id, state.allowlist_revision, 'sweep', ?, ?, ?,
		         ?::numeric, ?, 'address', ?, 'normal', 'queued', 20, clock_timestamp(), 'solana-test',
		         clock_timestamp(), clock_timestamp()
		    FROM chain_asset_states AS state WHERE state.chain_asset_id = ?`,
		id, s.wallet, s.deposit.Address(), maxFee, amount, amount, s.treasury.Address(), asset)
	return id
}

// The sweep instance as the binary runs it: the runtime role, the seed's deposit keys, the scanner just stepped.
func (s *sweepFixture) withWorker(t *testing.T, run func(worker *SweepWorker)) {
	t.Helper()
	keys, err := NewDepositKeys(s.generator)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, s.db, `UPDATE chain_sync_checkpoints SET last_successful_scan_at = clock_timestamp()
		 WHERE blockchain_id = ?`, s.blockchainID)
	testutil.WithPostgresRole(t, s.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := NewSweepWorker(store, s.node, s.treasury, keys, WorkerConfig{
			Owner: SweepOwner, NetworkIDs: []uuid.UUID{s.blockchainID}, LeaseDuration: time.Minute,
			FeeLamports: testFee, ProviderID: "solana-rpc",
		})
		if err != nil {
			t.Fatal(err)
		}
		run(worker)
	})
}

func (s *sweepFixture) run(t *testing.T, cycles int) {
	t.Helper()
	for range cycles {
		if err := s.cycle(t); err != nil {
			t.Fatalf("a sweep cycle: %v", err)
		}
	}
}

func (s *sweepFixture) cycle(t *testing.T) (err error) {
	t.Helper()
	s.withWorker(t, func(worker *SweepWorker) { err = worker.ProcessNext(context.Background()) })
	return err
}

// status/attempts/failure or last error/intents/fence of the row.
func (s *sweepFixture) state(t *testing.T, id uuid.UUID) string {
	t.Helper()
	return s.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(failure_code, last_error, '-') || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) || '/' ||
		       lease_fencing_token
		  FROM withdrawals AS w WHERE id = ?`, id)
}

// Every hold the row took, purpose:status:lamports in purpose order.
func (s *sweepFixture) holds(t *testing.T, id uuid.UUID) string {
	t.Helper()
	return s.scalar(t, `
		SELECT COALESCE(string_agg(purpose || ':' || status || ':' || (amount * 1000000000)::bigint, ',' ORDER BY purpose),
		       '-')
		  FROM withdrawal_reservations WHERE withdrawal_id = ?`, id)
}

// The one transaction the node was handed, decoded without the builder.
func (s *sweepFixture) sent(t *testing.T) decodedSweep {
	t.Helper()
	if len(s.node.sends) != 1 {
		t.Fatalf("the node was handed %d transactions, want 1", len(s.node.sends))
	}
	raw, err := base64.StdEncoding.DecodeString(s.node.sends[0])
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := solanago.TransactionFromDecoder(bin.NewBinDecoder(raw))
	if err != nil {
		t.Fatalf("the sent bytes do not decode: %v", err)
	}
	message, err := transaction.Message.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return decodedSweep{transaction: transaction, message: message}
}

func TestASolanaSweepIsCoSignedByTheDepositAndTheTreasuryAndHoldsOnlyItsFee(t *testing.T) {
	s := newSweepFixture(t)
	id := s.sweep(t, s.nativeAssetID, "1.5", sweepFee)
	s.run(t, 1)

	if got := s.state(t, id); got != "broadcast/1/-/1/1" {
		t.Fatalf("the sweep is %s, want broadcast on its first attempt", got)
	}
	// No principal: 1.5 SOL leaves the deposit, not the ledger.
	if got := s.holds(t, id); got != fmt.Sprintf("network_fee:active:%d", sweepFee) {
		t.Fatalf("the sweep holds %s, want its two signatures' fee alone", got)
	}
	want := (outbound.DepositKey{WalletID: s.wallet}).Reference() + "|" + s.treasury.Address() + "|0|-|" +
		s.deposit.Address()
	if got := s.scalar(t, `
		SELECT intent.signer_key_reference || '|' || sidecar.fee_payer_address || '|' || sidecar.rent_lamports || '|' ||
		       COALESCE(sidecar.token_mint, '-') || '|' || (intent.protocol_identity ->> 'from_address')
		  FROM signed_transaction_intents AS intent
		  JOIN solana_transaction_intents AS sidecar ON sidecar.signed_transaction_intent_id = intent.id
		 WHERE intent.withdrawal_id = ?`, id); got != want {
		t.Fatalf("the intent records %s, want %s: the deposit's key, the treasury paying, no rent", got, want)
	}
	decoded := s.sent(t)
	assertSweepIsPaidByTheTreasury(t, decoded, s.treasury, s.deposit)
	data, accounts := decoded.instructionFor(t, system.ProgramID)
	if len(accounts) != 2 || accounts[0].String() != s.deposit.Address() || accounts[1].String() != s.treasury.Address() ||
		string(data[4:]) != string([]byte{0x00, 0x2f, 0x68, 0x59, 0, 0, 0, 0}) {
		t.Fatalf("the transfer moves %x from %v, want 1.5 SOL from the deposit to the treasury", data, accounts)
	}
	if len(s.node.dryRuns) != 1 {
		t.Fatalf("ran %d dry runs, want one before the signing", len(s.node.dryRuns))
	}
}

// A token sweep opens the treasury's missing token account at the rent its opening charges, held beside the fee.
func TestASolanaTokenSweepHoldsTheRentOfTheTreasuryAccountItOpens(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rent    int64
		missing bool
		holds   string
	}{
		{"missing", destinationRentLamports, true,
			fmt.Sprintf("account_rent:active:%d,network_fee:active:%d", destinationRentLamports, sweepFee)},
		// An outsider's lamports at the unopened address: the opening charges only the rest, and nobody else can
		// take them back out (SOL-20).
		{"prefunded", 1_000_000, true,
			fmt.Sprintf("account_rent:active:1000000,network_fee:active:%d", sweepFee)},
		{"open", 0, false, fmt.Sprintf("network_fee:active:%d", sweepFee)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSweepFixture(t)
			s.node.rent, s.node.missing = tc.rent, tc.missing
			id := s.sweep(t, s.token.assetID, "25", sweepFee+tc.rent)
			s.run(t, 1)
			if got := s.state(t, id); got != "broadcast/1/-/1/1" {
				t.Fatalf("the token sweep is %s, want broadcast", got)
			}
			if got := s.holds(t, id); got != tc.holds {
				t.Fatalf("the token sweep holds %s, want %s", got, tc.holds)
			}
			if got := s.scalar(t, `SELECT rent_lamports || '|' || token_mint FROM solana_transaction_intents
				 WHERE withdrawal_id = ?`, id); got != fmt.Sprintf("%d|%s", tc.rent, s.token.mint) {
				t.Fatalf("the sidecar records %s", got)
			}
			decoded := s.sent(t)
			assertSweepIsPaidByTheTreasury(t, decoded, s.treasury, s.deposit)
			data, _ := decoded.instructionFor(t, token.ProgramID)
			if data[0] != tokenTransferCheckedOpcode || data[9] != splDecimals ||
				string(data[1:9]) != string([]byte{0x40, 0x78, 0x7d, 0x01, 0, 0, 0, 0}) {
				t.Fatalf("the token instruction is %x, want TransferChecked of 25 at %d decimals", data, splDecimals)
			}
		})
	}
}

// While the treasury cannot pay the fee above its floor and every send in flight, the sweep waits unclaimed.
func TestASolanaSweepWaitsUnclaimedWhileTheFeePayerIsShort(t *testing.T) {
	// A payout in flight holds 2.5 SOL and its fee of the treasury's lamports.
	const inFlight = payoutLamports + testFee
	for _, tc := range []struct {
		name  string
		token bool
		// What the treasury pays above its floor: the fee, rent and what the sends in flight hold.
		needs int64
	}{
		{"beside a payout in flight", false, inFlight + sweepFee},
		{"opening the treasury's token account", true, sweepFee + destinationRentLamports},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSweepFixture(t)
			id := s.sweep(t, s.nativeAssetID, "1.5", sweepFee)
			if tc.token {
				s.node.rent = destinationRentLamports
				mustExec(t, s.db, `DELETE FROM withdrawals WHERE id = ?`, id)
				id = s.sweep(t, s.token.assetID, "25", sweepFee+destinationRentLamports)
			} else {
				s.withdrawalID = s.seedWithdrawal(t, s.nativeAssetID, 1, destinationPubkey)
				s.held(t, scannedHeight, scannedHeight+maxBlockhashWindow)
			}
			s.node.treasury.Lamports = uint64(treasuryRentExemptLamports + tc.needs - 1)

			s.run(t, 3)
			if got := s.state(t, id); got != "queued/0/"+treasuryHeldBackCode+"/0/0" {
				t.Fatalf("the sweep is %s, want queued and never claimed, named for the fee payer", got)
			}
			if s.node.sent != 0 || len(s.node.dryRuns) != 0 {
				t.Fatalf("sent %d and ran %d dry runs while the fee payer was short", s.node.sent, len(s.node.dryRuns))
			}

			s.node.treasury.Lamports++
			s.run(t, 1)
			if got := s.state(t, id); got != "broadcast/1/"+treasuryHeldBackCode+"/1/1" {
				t.Fatalf("the sweep is %s once the fee payer can pay, want broadcast on its first attempt", got)
			}
		})
	}
}

// A sweep that lost the fee payer's room between gate and lock goes back unsigned, its attempt refunded.
func TestASolanaSweepThatLostTheFeePayersRoomGoesBackRefunded(t *testing.T) {
	for _, tc := range []struct {
		name string
		rent int64
	}{
		{"native", 0},
		{"opening the treasury's token account", destinationRentLamports},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSweepFixture(t)
			s.withdrawalID = s.seedWithdrawal(t, s.nativeAssetID, 1, destinationPubkey)
			asset, amount := s.nativeAssetID, "1.5"
			if tc.rent > 0 {
				asset, amount, s.node.rent = s.token.assetID, "25", tc.rent
			}
			id := s.sweep(t, asset, amount, sweepFee+tc.rent)
			// Short by a lamport of the payout and the sweep together, but the payout signs between gate and lock.
			s.node.treasury.Lamports = uint64(treasuryRentExemptLamports + payoutLamports + testFee + sweepFee +
				tc.rent - 1)
			s.node.onSimulate = func() {
				s.node.onSimulate = nil
				s.held(t, scannedHeight, scannedHeight+maxBlockhashWindow)
			}
			s.run(t, 1)
			if got := s.state(t, id); got != "queued/0/"+feePayerShortCode+"/0/1" {
				t.Fatalf("the sweep is %s, want back in the queue unsigned with its attempt refunded", got)
			}
			if got := s.holds(t, id); got != "-" || s.node.sent != 0 {
				t.Fatalf("the sweep holds %s and sent %d, want nothing", got, s.node.sent)
			}
		})
	}
}

// A lost send is proven absent only 32 blocks (the deepest rewind) past the block after its blockhash's expiry.
func TestASolanaSweepIsRequeuedOnlyPastTheDeepestRewindAfterItsExpiry(t *testing.T) {
	s := newSweepFixture(t)
	s.node.outcome = SendAmbiguous
	id := s.sweep(t, s.nativeAssetID, "1.5", sweepFee)
	s.run(t, 1)
	if got := s.state(t, id); got != "signing/1/-/1/1" {
		t.Fatalf("the sweep is %s after a lost send, want held in signing", got)
	}
	lastValid := uint64(scannedHeight + maxBlockhashWindow)
	recoverAt := func(height uint64) {
		s.recordIngestedHeight(t, height)
		s.withWorker(t, func(worker *SweepWorker) {
			if err := worker.RecoverExpired(context.Background()); err != nil {
				t.Fatalf("recover at height %d: %v", height, err)
			}
		})
	}
	recoverAt(lastValid + rewindMargin)
	if got, holds := s.state(t, id), s.holds(t, id); got != "signing/1/-/1/1" ||
		holds != fmt.Sprintf("network_fee:active:%d", sweepFee) {
		t.Fatalf("the sweep is %s holding %s at the expiry plus %d, want still held", got, holds, rewindMargin)
	}
	recoverAt(lastValid + rewindMargin + 1)
	if got, holds := s.state(t, id), s.holds(t, id); got != "queued/1/blockhash_expired_without_inclusion/1/1" ||
		holds != fmt.Sprintf("network_fee:released:%d", sweepFee) {
		t.Fatalf("the sweep is %s holding %s past the deepest rewind, want requeued with its hold released",
			got, holds)
	}
}

// The dry run decides the sweep and never the treasury's refusal record, which a deposit's transfer says nothing of.
func TestTheNodesDryRunDecidesASolanaSweepWithoutTouchingTheTreasurysRefusals(t *testing.T) {
	const waits, stale, refused = "queued/0/%s/0/1", "failed/1/" + sweepStaleCode + "/0/1",
		"failed/1/" + sourceRefusesCode + "/0/1"
	for _, tc := range []struct {
		name, answer string
		token        bool
		want         string
	}{
		{"passes", "", false, "broadcast/1/-/1/1"},
		{"the fee payer is short", `"InsufficientFundsForFee"`, false, fmt.Sprintf(waits, feePayerShortCode)},
		{"the fee payer would fall below its floor", `{"InsufficientFundsForRent":{"account_index":0}}`, false,
			fmt.Sprintf(waits, feePayerShortCode)},
		{"not now", `"AccountInUse"`, false, fmt.Sprintf(waits, "rpc_estimate_failed")},
		{"the deposit holds less SOL", `{"InstructionError":[0,{"Custom":1}]}`, false, stale},
		{"the deposit would be left rent-paying", `{"InsufficientFundsForRent":{"account_index":1}}`, false, refused},
		{"the treasury cannot pay the token account's rent", `{"InstructionError":[0,{"Custom":1}]}`, true,
			fmt.Sprintf(waits, feePayerShortCode)},
		{"the deposit holds fewer tokens", `{"InstructionError":[1,{"Custom":1}]}`, true, stale},
		{"the deposit's token account is frozen", `{"InstructionError":[1,{"Custom":17}]}`, true, refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSweepFixture(t)
			asset := s.nativeAssetID
			if tc.token {
				asset = s.token.assetID
			}
			// What the payout lane recorded of the treasury's own transfers of the asset.
			mustExec(t, s.db, `INSERT INTO treasury_transfer_refusals (blockchain_id, chain_asset_id) VALUES (?, ?)`,
				s.blockchainID, s.nativeAssetID)
			if tc.answer != "" {
				s.node.dryRun = txError(t, tc.answer)
			}
			id := s.sweep(t, asset, "1.5", sweepFee)
			// "Not now" is named to the task, as a payout's is.
			if err := s.cycle(t); err != nil && !strings.Contains(err.Error(), "the sweep waits") {
				t.Fatalf("a sweep cycle: %v", err)
			}
			if got := s.state(t, id); got != tc.want {
				t.Fatalf("the sweep is %s, want %s", got, tc.want)
			}
			if got := s.scalar(t, `SELECT string_agg(chain_asset_id::text, ',') FROM treasury_transfer_refusals
				 WHERE blockchain_id = ?`, s.blockchainID); got != s.nativeAssetID.String() {
				t.Fatalf("the treasury's refusals are %s after the sweep's dry run, want the payout lane's alone", got)
			}
		})
	}
}

// A key deriving another address fails its sweep unsigned and sets its wallet's asset aside at once (owner, 11-26).
func TestADepositKeyThatDerivesAnotherAddressSetsItsAssetAside(t *testing.T) {
	s := newSweepFixture(t)
	mustExec(t, s.db, `UPDATE wallets SET derivation_path = ? WHERE id = ?`,
		s.generator.GetDerivationPath(utils.SolanaCoinType, 0, 0, 8), s.wallet)
	id := s.sweep(t, s.token.assetID, "25", sweepFee+destinationRentLamports)
	s.run(t, 1)
	if got := s.state(t, id); got != "failed/1/"+depositKeyMismatchCode+"/0/1" {
		t.Fatalf("the sweep is %s, want failed unsigned", got)
	}
	if got := s.holds(t, id); got != "-" || s.node.sent != 0 || len(s.node.dryRuns) != 0 {
		t.Fatalf("the sweep holds %s, sent %d and ran %d dry runs", got, s.node.sent, len(s.node.dryRuns))
	}
	if got := s.scalar(t, `
		SELECT lane || '/' || item_id || '/' || chain_asset_id || '/' || CASE WHEN quarantined_at IS NULL THEN 'counting' ELSE 'operator_attention' END || '/' || failure_code
		  FROM lane_item_quarantine`); got != fmt.Sprintf("sweep_item/%s/%s/operator_attention/%s",
		s.wallet, s.token.assetID, depositKeyMismatchCode) {
		t.Fatalf("set aside: %s, want the wallet's token for an operator", got)
	}
}

// What the sweep holds may not pass the ceiling it was planned under: it ends stale, unsigned, and is planned again.
func TestASolanaSweepPastItsPlannedFeeCeilingEndsStale(t *testing.T) {
	s := newSweepFixture(t)
	// Planned while the treasury's token account was open; it is missing now.
	s.node.rent = destinationRentLamports
	id := s.sweep(t, s.token.assetID, "25", sweepFee)
	s.run(t, 1)
	if got := s.state(t, id); got != "failed/1/"+sweepStaleCode+"/0/1" {
		t.Fatalf("the sweep is %s, want failed stale", got)
	}
	if got := s.holds(t, id); got != "-" || s.node.sent != 0 {
		t.Fatalf("the sweep holds %s and sent %d", got, s.node.sent)
	}
}

// A sweep whose policy an operator removed can never sign as planned: it ends at its claim, unsigned and uncharged,
// instead of parking for every attempt.
func TestASolanaSweepWhosePolicyIsGoneEndsAtItsClaim(t *testing.T) {
	s := newSweepFixture(t)
	id := s.sweep(t, s.token.assetID, "25", sweepFee)
	mustExec(t, s.db, `DELETE FROM chain_sweep_policies WHERE chain_asset_id = ?`, s.token.assetID)
	s.run(t, 1)
	if got := s.state(t, id); got != "failed/1/"+outbound.SweepNotAdmittedCode+"/0/1" {
		t.Fatalf("the sweep is %s, want ended at its claim", got)
	}
	if got := s.holds(t, id); got != "-" || s.node.sent != 0 {
		t.Fatalf("the sweep holds %s and sent %d", got, s.node.sent)
	}
}

// A mint the treasury's token account cannot receive, or the node did not answer for, waits unclaimed by name.
func TestASolanaSweepWaitsForATreasuryTokenAccountThatCannotReceive(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{"unusable", fmt.Errorf("%w: it is frozen", ErrDestinationAccountUnusable), treasuryAccountBlockCode},
		{"unread", errors.New("connection reset"), nodeNotReadyCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSweepFixture(t)
			s.node.rentErr = tc.err
			id := s.sweep(t, s.token.assetID, "25", sweepFee)
			s.run(t, 2)
			if got := s.state(t, id); got != "queued/0/"+tc.code+"/0/0" {
				t.Fatalf("the token sweep is %s, want waiting unclaimed", got)
			}
		})
	}
}

// Each instance looks only at the kinds it claims: the treasury's neither reads the node for a sweep nor names one
// as waiting on the treasury, and the sweep instance never claims a payout.
func TestEachSolanaInstanceLeavesTheOthersKindsAlone(t *testing.T) {
	s := newSweepFixture(t)
	sweep := s.sweep(t, s.nativeAssetID, "1.5", sweepFee)
	// Short of every payout, so a payout cycle that took the sweep for its own would name it waiting.
	treasury := &treasuryNode{treasury: TreasuryBalance{Lamports: treasuryRentExemptLamports,
		RentExemptLamports: treasuryRentExemptLamports, TokenAccountRentLamports: uint64(destinationRentLamports)}}
	s.asRuntime(t, treasury, func(_ *Store, worker *Worker) {
		for range 2 {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	})
	if treasury.reads != 1 {
		t.Fatalf("the treasury instance read the node %d times over a sweep alone, want its one idle rent read",
			treasury.reads)
	}

	payout := s.seedWithdrawal(t, s.nativeAssetID, 1, destinationPubkey)
	s.asRuntime(t, treasury, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
	if got := s.state(t, sweep); got != "queued/0/-/0/0" {
		t.Fatalf("the sweep is %s after the treasury instance's cycle, want untouched", got)
	}
	if got := s.state(t, payout); got != "queued/0/"+treasuryHeldBackCode+"/0/0" {
		t.Fatalf("the payout is %s, want waiting on the treasury", got)
	}

	s.run(t, 2)
	if got := s.state(t, sweep); !strings.HasPrefix(got, "broadcast/1/") {
		t.Fatalf("the sweep is %s, want sent by its own instance", got)
	}
	if got := s.state(t, payout); got != "queued/0/"+treasuryHeldBackCode+"/0/0" {
		t.Fatalf("the payout is %s after the sweep instance's cycles, want untouched", got)
	}
}
