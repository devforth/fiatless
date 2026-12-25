package evmoutbound

import (
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const retiredLog = "a lower EVM nonce answer at a newer confirmed block retired the answers kept above it"

// The kept answers retired, as position/account nonce.
func loadRetirements(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) string {
	t.Helper()
	var rows []string
	if err := db.Raw(`
		SELECT block_position || '/' || account_nonce FROM evm_nonce_consumption_proofs
		 WHERE blockchain_id = ? AND retired_at IS NOT NULL ORDER BY block_position, nonce`, blockchainID).
		Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return strings.Join(rows, ",")
}

// The canonical block at position, by id and lowercase hash.
func blockAt(t *testing.T, fixture preparationFixture, hashes map[int64]common.Hash, position int64) (uuid.UUID, string) {
	t.Helper()
	var id uuid.UUID
	if err := fixture.db.Raw(`SELECT id FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
		fixture.blockchainID, position).Row().Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id, strings.ToLower(hashes[position].Hex())
}

// A provider's answer at position that nonce is taken, kept as the lanes keep one; returns its row.
func keepAnswer(
	t *testing.T, fixture preparationFixture, hashes map[int64]common.Hash, nonce string, position int64, account uint64,
) uuid.UUID {
	t.Helper()
	id, hash := blockAt(t, fixture, hashes, position)
	if err := RecordNonceConsumption(fixture.db, ConsumedNonceCheck{
		BlockchainID: fixture.blockchainID, Address: fixture.signerAddress, Nonce: nonce, BlockID: id,
		BlockPosition: position, BlockHash: hash, ReorgDepth: testReorgDepth,
	}, account, preparationProviderID, "retirement-test"); err != nil {
		t.Fatal(err)
	}
	var proof uuid.UUID
	if err := fixture.db.Raw(`SELECT id FROM evm_nonce_consumption_proofs WHERE blockchain_id = ? AND nonce = ?::numeric
		AND block_id = ?`, fixture.blockchainID, nonce, id).Row().Scan(&proof); err != nil {
		t.Fatal(err)
	}
	return proof
}

func answerAt(answer *AccountNonceAt) string {
	if answer == nil {
		return "none"
	}
	return fmt.Sprintf("%d@%d", answer.Nonce, answer.BlockPosition)
}

// A kept answer one too high held every payout for good; a replaced provider's lower answer at a newer confirmed block
// retires it, on the cursor path and the adoption path alike.
func TestAWrongKeptAnswerStopsHoldingOnceAProviderAnswersLowerAtANewerBlock(t *testing.T) {
	for name, tc := range map[string]struct{ pending uint64 }{
		// The gateway signed nonce 0 and nothing else used the key: the count is 1.
		"cursor path": {pending: 1},
		// An outside transaction took nonce 1 as well: the count is 2.
		"adoption path": {pending: 2},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			seedNonceCursor(t, fixture, 1)
			confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
			logs := captureLaneLog(t)
			tick := func(node *fakeOutboundNode) {
				asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
					cycle(t, worker, 1)
				})
			}
			held := "queued/0/" + treasuryNonceDriftCode + "/0/0"

			faulty := &fakeOutboundNode{nonce: tc.pending, canonicalNonce: tc.pending + 1, gasPrice: big.NewInt(1_000_000_000)}
			tick(faulty)
			kept := fmt.Sprintf("%d/%d/%d", proofTip, tc.pending+1, testReorgDepth)
			if proofs := strings.Join(loadAddressProofs(t, fixture, 1), ","); proofs != kept {
				t.Fatalf("proofs for nonce 1 are %q, want the faulty answer %s kept", proofs, kept)
			}

			healthy := &fakeOutboundNode{nonce: tc.pending, canonicalNonce: tc.pending, gasPrice: big.NewInt(1_000_000_000)}
			tick(healthy)
			if state := payoutState(t, fixture, withdrawalID); state != held || len(faulty.sent)+len(healthy.sent) != 0 {
				t.Fatalf("the payout is %s, want it held while the confirmed block is the one the wrong answer was "+
					"read at", state)
			}
			retired := loadRetirements(t, fixture.db, fixture.blockchainID)
			if retired != "" || len(healthy.nonceReads) != 0 {
				t.Fatalf("retired %q reading %d blocks, want none at the block the kept answer was read at", retired,
					len(healthy.nonceReads))
			}

			confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip+1)
			tick(healthy)
			if nonces := sentNonces(t, healthy); len(nonces) != 1 || nonces[0] != tc.pending {
				t.Fatalf("sent at %v, want one payout at the true count %d", nonces, tc.pending)
			}
			want := fmt.Sprintf("%d/%d", proofTip, tc.pending+1)
			if retired := loadRetirements(t, fixture.db, fixture.blockchainID); retired != want {
				t.Fatalf("retired %q, want %q", retired, want)
			}
			if drifts := loadNonceDrifts(t, fixture.db, fixture.blockchainID); len(drifts) != 0 {
				t.Fatalf("drifts %+v, want none once the wrong answer is retired", drifts)
			}
			var proof uuid.UUID
			if err := fixture.db.Raw(`SELECT id FROM evm_nonce_consumption_proofs WHERE retired_at IS NOT NULL`).
				Row().Scan(&proof); err != nil {
				t.Fatal(err)
			}
			named := fmt.Sprintf("address=%s account_nonce=%d block_position=%d retired=1 provider=%s proof_ids=[%s]",
				fixture.signerAddress, tc.pending, proofTip+1, preparationProviderID, proof)
			if logged := logs.String(); !strings.Contains(logged, retiredLog) || !strings.Contains(logged, named) {
				t.Fatalf("logged %s; want the retirement named with %s", logged, named)
			}
		})
	}
}

// A wrong answer the database would not withdraw keeps holding the payouts, and the lane names why.
func TestAWithdrawalTheDatabaseRefusesIsReported(t *testing.T) {
	t.Parallel()
	g := newNonceGate(t, proofTip, 1, &fakeOutboundNode{nonce: 2, canonicalNonce: 3})
	g.tick(1)
	g.requireProofs(1, proofAt(proofTip, 3))
	g.confirm(proofTip + 1)
	g.node.canonicalNonce = 2
	testutil.MustExec(t, g.db, `REVOKE UPDATE (retired_at) ON evm_nonce_consumption_proofs FROM fiatless_runtime`)
	if failed := errors.Join(g.try(1)...); failed == nil ||
		!strings.Contains(failed.Error(), "retire the EVM nonce answers a newer one contradicts") {
		t.Fatalf("the tick answered %v, want the withdrawal's own error", failed)
	}
	g.requireHeld(2, 1)
}

// A faulty node showed a signed payout's nonce taken: at the gateway's next nonce the wrong answer holds nothing, but
// the operator's door fails the payout on it. The payout lane's next reading of the confirmed block withdraws it, at no
// node call more, so the door fails no payout whose bytes can still land.
func TestAWrongAnswerAboutASignedNonceIsWithdrawnByThePayoutLanesNextReading(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		pending uint64
		// The blocks a tick reads the nonce at, and as many statements on the kept answers.
		reads int
	}{
		"the node's count below the gateway's next nonce": {pending: 7, reads: 1},
		"the count at it":                        {pending: 8, reads: 1},
		"the count above it, held for the drift": {pending: 9, reads: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reconciled := seedReconciliationFixture(t)
			fixture, payout := reconciled.preparationFixture, reconciled.prepared.WithdrawalID
			confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
			signed := reconciliationTestTransaction(t, reconciled.prepared.SignedTransactionBytes())
			reconcilePayouts(t, fixture, consumedNonceNode(signed), 1)
			if proofs := loadPayoutProofs(t, fixture.db, reconciled.prepared); len(proofs) != 1 || proofs[0].AccountNonce != 8 {
				t.Fatalf("proofs %+v, want the faulty node's 8 kept", proofs)
			}
			sinkProofs(t, fixture.db, fixture.blockchainID)
			createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.0")
			// One tick with a payout waiting behind the signed one; its statements on the kept answers.
			tick := func(node *fakeOutboundNode) (statements []string, err error) {
				t.Helper()
				asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
					var all *[]string
					worker.store.db, all = testutil.CaptureSQL(worker.store.db)
					err = worker.ProcessNext(t.Context())
					for _, statement := range *all {
						if strings.Contains(statement, "evm_nonce_consumption_proofs") {
							statements = append(statements, statement)
						}
					}
				})
				if len(node.nonceReads) != tc.reads || len(node.sent) != 0 {
					t.Fatalf("read the nonce at %d blocks and sent %d, want %d and none", len(node.nonceReads), len(node.sent),
						tc.reads)
				}
				node.nonceReads = nil
				return statements, err
			}

			// A node that does not hold the block answers 0 there: it withdraws nothing.
			lacking := evictionNode(signed)
			lacking.nonce, lacking.canonicalNonce = tc.pending, 0
			if _, err := tick(lacking); err != nil && !errors.As(err, new(*BelowOwnNoncesError)) {
				t.Fatal(err)
			}
			if retired := loadRetirements(t, fixture.db, fixture.blockchainID); retired != "" {
				t.Fatalf("an answer of 0 withdrew %s", retired)
			}

			healthy := evictionNode(signed)
			healthy.nonce = tc.pending
			if _, err := tick(healthy); err != nil {
				t.Fatal(err)
			}
			failed, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db, payout))
			var refusal *ops.ConsumedPayoutRefusal
			if !errors.As(err, &refusal) || refusal.Code != ops.ConsumedNonceNotProven {
				t.Fatalf("the door answered %+v (%v) for a payout whose bytes can still land, want %s", failed, err,
					ops.ConsumedNonceNotProven)
			}
			if retired := loadRetirements(t, fixture.db, fixture.blockchainID); retired != "1/8" {
				t.Fatalf("withdrew %q, want the faulty node's 1/8", retired)
			}

			// Nothing is kept now: no statement more.
			if statements, err := tick(healthy); err != nil || len(statements) != tc.reads ||
				strings.Contains(strings.Join(statements, ""), "UPDATE") {
				t.Fatalf("a tick with nothing kept ran (%v):\n%s\nwant %d reads", err, strings.Join(statements, "\n"), tc.reads)
			}
		})
	}
}

// A retired answer counts nowhere a kept answer counts: the payout gate and preparation, the schema's release of a
// payout's or a top-up's allocation, the consumed-nonce candidates and door, and a gap fill's proof.
func TestARetiredAnswerIsEvidenceOfNothing(t *testing.T) {
	t.Parallel()
	reconciled := seedReconciliationFixture(t)
	fixture := reconciled.preparationFixture
	tip := int64(testReorgDepth + 2)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, tip)
	if _, err := requestGapFill(t, fixture.db, reconciled.prepared.WithdrawalID, 6); err != nil {
		t.Fatal(err)
	}
	// A provider answered 9 at block 2: the gap fill's nonce 6 and the payout's 7 taken.
	keepAnswer(t, fixture, hashes, "6", 2, 9)
	keepAnswer(t, fixture, hashes, "7", 2, 9)
	networks := []uuid.UUID{fixture.blockchainID}
	view := func() string {
		t.Helper()
		kept, keptErr := KeptAnswerPast(fixture.db, fixture.blockchainID, fixture.signerAddress, 7)
		recorded, _, recordedErr := RecordedNonceProof(fixture.db, fixture.blockchainID, fixture.signerAddress, 9,
			testReorgDepth, math.MaxInt64)
		var payoutTaken bool
		takenErr := fixture.db.Raw(`SELECT evm_payout_nonce_consumed_elsewhere(?, ?, 7, ?)`, fixture.blockchainID,
			fixture.signerAddress, reconciled.prepared.TxHash).Row().Scan(&payoutTaken)
		candidates, candidatesErr := fixture.store.consumedPayoutCandidates(t.Context(), networks, testReorgDepth)
		fills, fillsErr := fixture.store.openNonceGapFills(t.Context(), networks, testReorgDepth)
		if err := errors.Join(keptErr, recordedErr, takenErr, candidatesErr, fillsErr); err != nil || len(fills) != 1 {
			t.Fatalf("read the kept answers (%d fills): %v", len(fills), err)
		}
		return fmt.Sprintf("kept %s, recorded %s, taken %t, candidates %d, fill proven %t",
			answerAt(kept), answerAt(recorded), payoutTaken, len(candidates), fills[0].Proven)
	}
	if got, want := view(), "kept 9@2, recorded 9@2, taken true, candidates 0, fill proven true"; got != want {
		t.Fatalf("before any retirement: %s, want %s", got, want)
	}

	// The newest confirmed block reads 8: both answers were too high.
	id, hash := blockAt(t, fixture, hashes, tip)
	if err := RetireContradictedAnswers(fixture.db, fixture.blockchainID, fixture.signerAddress, AccountNonceAt{
		BlockID: id, BlockPosition: tip, BlockHash: hash, Nonce: 8,
	}, preparationProviderID); err != nil {
		t.Fatal(err)
	}
	if got, want := view(), "kept none, recorded none, taken false, candidates 1, fill proven false"; got != want {
		t.Fatalf("after the retirement: %s, want %s", got, want)
	}

	// A true answer at block 1 shows nonce 7 taken: the door acts on it, never on the retired one at block 2.
	keepAnswer(t, fixture, hashes, "7", 1, 8)
	failed, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
		reconciled.prepared.WithdrawalID))
	if err != nil || failed.ProofBlockPosition != 1 || failed.AccountNonce != "8" {
		t.Fatalf("the door answered %+v (%v), want it to act on the answer 8 at block 1", failed, err)
	}
}

// Only a lower answer read at a newer canonical block the chain has confirmed retires a kept one, and only once. No
// other change of a proof passes, and the runtime may write no other column of it.
func TestOnlyALowerAnswerAtANewerConfirmedBlockRetiresAKeptOne(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	// A count of 2 through block 5: block 4 is confirmed, block 5 is not yet.
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 2, 5)
	// Another network with the same treasury and the same blocks.
	other := seedPreparationNetwork(t, fixture.db, "1")
	confirmPayoutChain(t, other.db, other.blockchainID, 2, 5)
	keepAnswer(t, fixture, hashes, "1", 2, 3)
	// Not above the newer answer, and at the newer block itself: both stand.
	keepAnswer(t, fixture, hashes, "0", 2, 1)
	keepAnswer(t, fixture, hashes, "2", 4, 5)
	at := func(network preparationFixture, position int64, nonce uint64) AccountNonceAt {
		id, hash := blockAt(t, network, hashes, position)
		return AccountNonceAt{BlockID: id, BlockPosition: position, BlockHash: hash, Nonce: nonce}
	}
	unknown, moved, forked := at(fixture, 4, 1), at(fixture, 4, 1), at(fixture, 4, 1)
	unknown.BlockID, moved.BlockPosition, forked.BlockHash = uuid.New(), 3, strings.ToLower(hashes[3].Hex())

	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		retires := func(name string, network uuid.UUID, address string, answer AccountNonceAt, want string) {
			t.Helper()
			if err := RetireContradictedAnswers(runtime, network, address, answer, preparationProviderID); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if retired := loadRetirements(t, fixture.db, fixture.blockchainID); retired != want {
				t.Fatalf("%s: retired %q, want %q", name, retired, want)
			}
		}
		treasury := fixture.signerAddress
		retires("an answer not lower", fixture.blockchainID, treasury, at(fixture, 4, 3), "")
		retires("at the kept answer's own block", fixture.blockchainID, treasury, at(fixture, 2, 1), "")
		retires("at a block not yet confirmed", fixture.blockchainID, treasury, at(fixture, 5, 1), "")
		retires("at another network's block", fixture.blockchainID, treasury, at(other, 4, 1), "")
		retires("of another network", other.blockchainID, treasury, at(fixture, 4, 1), "")
		retires("of another address", fixture.blockchainID, storeDestination, at(fixture, 4, 1), "")
		retires("at a block nobody stored", fixture.blockchainID, treasury, unknown, "")
		retires("at a position the block does not have", fixture.blockchainID, treasury, moved, "")
		retires("at a hash the block does not have", fixture.blockchainID, treasury, forked, "")
		retires("a lower answer at a newer confirmed block", fixture.blockchainID, treasury, at(fixture, 4, 1), "2/3")

		const times = `SELECT string_agg(retired_at::text, ',') FROM evm_nonce_consumption_proofs`
		var first, second string
		if err := fixture.db.Raw(times).Row().Scan(&first); err != nil {
			t.Fatal(err)
		}
		retires("the same answer again", fixture.blockchainID, treasury, at(fixture, 4, 1), "2/3")
		if err := fixture.db.Raw(times).Row().Scan(&second); err != nil || first != second {
			t.Fatalf("retired at %s, then at %s (%v): want the first time kept", first, second, err)
		}

		// Off the canonical chain a block neither retires an answer nor has one retired.
		orphan := func(position int64) {
			testutil.MustExec(t, fixture.db, `UPDATE chain_blocks SET status = 'orphaned'
				WHERE blockchain_id = ? AND position = ?`, fixture.blockchainID, position)
		}
		keepAnswer(t, fixture, hashes, "3", 1, 4)
		orphan(3)
		retires("at an orphaned block", fixture.blockchainID, treasury, at(fixture, 3, 1), "2/3")
		keepAnswer(t, fixture, hashes, "4", 2, 5)
		orphan(2)
		retires("with one answer at an orphaned block", fixture.blockchainID, treasury, at(fixture, 4, 1), "1/4,2/3")

		var writable string
		if err := runtime.Raw(`
			SELECT string_agg(attname, ',') FROM pg_attribute
			 WHERE attrelid = 'evm_nonce_consumption_proofs'::regclass AND attnum > 0 AND NOT attisdropped
			   AND has_column_privilege(attrelid, attnum, 'UPDATE')`).Row().Scan(&writable); err != nil ||
			writable != "retired_at" {
			t.Errorf("the runtime may update %q of a proof (%v), want retired_at alone", writable, err)
		}
		for _, statement := range []string{
			`UPDATE evm_nonce_consumption_proofs SET nonce = 0`, `DELETE FROM evm_nonce_consumption_proofs`,
		} {
			testutil.RequireRefusal(t, runtime.Exec(statement).Error, "42501", "permission denied", statement)
		}
	})
	for _, statement := range []string{
		`UPDATE evm_nonce_consumption_proofs SET retired_at = NULL WHERE retired_at IS NULL`,
		`UPDATE evm_nonce_consumption_proofs SET retired_at = NULL WHERE retired_at IS NOT NULL`,
		`UPDATE evm_nonce_consumption_proofs SET retired_at = now() WHERE retired_at IS NOT NULL`,
		`UPDATE evm_nonce_consumption_proofs SET retired_at = now(), account_nonce = 9 WHERE retired_at IS NULL`,
		`UPDATE evm_nonce_consumption_proofs SET provider = 'edited'`,
		`DELETE FROM evm_nonce_consumption_proofs`,
	} {
		testutil.RequireRefusal(t, fixture.db.Exec(statement).Error, "55000",
			"a nonce consumption proof is evidence: it is retired once and never changes", statement)
	}
}

// Each transaction the treasury sent that landed by the newer block took a nonce, so an answer below their count retires
// nothing: a node answering 0 for a block it does not hold cannot retire the true answer an outside send left.
func TestAnAnswerBelowTheTreasurysLandedSendsRetiresNothing(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 2, 5)
	other := seedPreparationNetwork(t, fixture.db, "1")
	confirmPayoutChain(t, other.db, other.blockchainID, 2, 5)
	// One outside transaction from the treasury landed by block 4, at block 1. The rest took no nonce by then: of
	// another address, on another network, in a later block and in an orphaned one.
	for _, sent := range []struct {
		network  uuid.UUID
		sender   string
		position int64
	}{
		{fixture.blockchainID, fixture.signerAddress, 1},
		{fixture.blockchainID, storeDestination, 1},
		{other.blockchainID, fixture.signerAddress, 1},
		{fixture.blockchainID, fixture.signerAddress, 5},
		{fixture.blockchainID, fixture.signerAddress, 2},
	} {
		testutil.MustExec(t, fixture.db, `
			INSERT INTO chain_transactions (
				id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
				effective_policy_id, effective_policy_version, required_confirmation_count,
				current_confirmation_count, remaining_confirmation_count, progress_percent, required_position,
				confirmation_calculated_at, scanner_stale, sender_address, created_at, updated_at)
			SELECT gen_random_uuid(), block.blockchain_id, '0x' || encode(sha256(random()::text::bytea), 'hex'), block.id,
			       block.position, block.block_hash, 'detected', head.policy_id, head.policy_version, 2, 0, 2, 0,
			       block.position + 1, now(), false, ?, now(), now()
			  FROM chain_blocks AS block
			  JOIN confirmation_policy_heads AS head ON head.blockchain_id = block.blockchain_id
			 WHERE block.blockchain_id = ? AND block.position = ?`,
			strings.ToLower(sent.sender), sent.network, sent.position)
	}
	testutil.MustExec(t, fixture.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position = 2`,
		fixture.blockchainID)
	keepAnswer(t, fixture, hashes, "0", 1, 1)
	// A provider answered 3 at block 3 for a true 1.
	keepAnswer(t, fixture, hashes, "1", 3, 3)
	retire := func(answer uint64) string {
		t.Helper()
		id, hash := blockAt(t, fixture, hashes, 4)
		if err := RetireContradictedAnswers(fixture.db, fixture.blockchainID, fixture.signerAddress, AccountNonceAt{
			BlockID: id, BlockPosition: 4, BlockHash: hash, Nonce: answer,
		}, preparationProviderID); err != nil {
			t.Fatal(err)
		}
		return loadRetirements(t, fixture.db, fixture.blockchainID)
	}
	if retired := retire(0); retired != "" {
		t.Fatalf("a 0 below the treasury's landed send retired %q", retired)
	}
	if retired := retire(1); retired != "3/3" {
		t.Fatalf("retired %q, want only the wrong answer 3 at block 3", retired)
	}
}

// A send the node refuses as nonce too low is warned once per address until one of its sends is accepted; nothing the
// node said is logged, since a provider's text can carry its URL.
func TestANonceTooLowRefusalIsWarnedOncePerEpisode(t *testing.T) {
	logs := captureLaneLog(t)
	warned := func() int {
		return strings.Count(logs.String(), "the node refused an EVM transaction as nonce too low")
	}
	signed := func(key *ecdsa.PrivateKey, nonce uint64) []byte {
		t.Helper()
		transaction, err := types.SignTx(types.NewTx(&types.LegacyTx{Nonce: nonce, GasPrice: big.NewInt(1), Gas: 21_000,
			To: &common.Address{}}), types.LatestSignerForChainID(big.NewInt(8453)), key)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := transaction.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return wire
	}
	treasury, err := crypto.HexToECDSA(strings.Repeat("2", 64))
	if err != nil {
		t.Fatal(err)
	}
	other, err := crypto.HexToECDSA(strings.Repeat("3", 64))
	if err != nil {
		t.Fatal(err)
	}
	network := uuid.New()
	var episodes NonceTooLowEpisodes
	episodes.Observe(network, signed(treasury, 2), errors.New("nonce too low: address 0xabc, tx: 2 state: 3"))
	episodes.Observe(network, signed(treasury, 2), errors.New("Nonce too low"))
	episodes.Observe(network, signed(treasury, 3), errors.New("insufficient funds for gas * price + value"))
	if warned() != 1 {
		t.Fatalf("warned %d times for one episode, want once:\n%s", warned(), logs.String())
	}
	episodes.Observe(network, signed(other, 0), errors.New("NONCE_TOO_LOW"))
	episodes.Observe(uuid.New(), signed(treasury, 2), errors.New("OldNonce, Current nonce: 3, nonce of rejected tx: 2"))
	if warned() != 3 {
		t.Fatalf("warned %d times, want once more for each other address and network", warned())
	}
	episodes.Observe(network, signed(treasury, 3), nil)
	episodes.Observe(network, signed(treasury, 3), errors.New("nonce too low"))
	if warned() != 4 || !strings.Contains(logs.String(), "the node accepts EVM transactions from the address again") {
		t.Fatalf("warned %d times; want an accepted send to end the episode and the next refusal warned:\n%s",
			warned(), logs.String())
	}
	if strings.Contains(logs.String(), "state: 3") {
		t.Fatalf("the node's own text was logged:\n%s", logs.String())
	}

	// Every payout send goes through it.
	fixture := seedPreparationFixture(t)
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
	createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), sendErr: errors.New("nonce too low")}
	before := warned()
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 1)
	})
	named := fmt.Sprintf("address=%s nonce=0", fixture.signerAddress)
	if len(node.sent) != 1 || warned() != before+1 || !strings.Contains(logs.String(), named) {
		t.Fatalf("sent %d, warned %d times; want the refused payout warned once with %s", len(node.sent),
			warned()-before, named)
	}
}
