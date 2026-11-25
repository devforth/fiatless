package evmoutbound

import (
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const retiredLog = "a lower EVM nonce answer at a newer confirmed block retired the answers kept above it"

// The kept answers retired, as kept position/account nonce by the retiring position/account nonce.
func loadRetirements(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) string {
	t.Helper()
	var rows []string
	if err := db.Raw(`
		SELECT proof.block_position || '/' || proof.account_nonce || ' by ' ||
		       retired.block_position || '/' || retired.account_nonce
		  FROM evm_nonce_proof_retirements AS retired
		  JOIN evm_nonce_consumption_proofs AS proof ON proof.id = retired.proof_id
		 WHERE retired.blockchain_id = ? ORDER BY proof.block_position, proof.nonce`, blockchainID).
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
			if retired := loadRetirements(t, fixture.db, fixture.blockchainID); retired != "" {
				t.Fatalf("retired %s at the block the kept answer was read at", retired)
			}

			confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip+1)
			tick(healthy)
			if nonces := sentNonces(t, healthy); len(nonces) != 1 || nonces[0] != tc.pending {
				t.Fatalf("sent at %v, want one payout at the true count %d", nonces, tc.pending)
			}
			want := fmt.Sprintf("%d/%d by %d/%d", proofTip, tc.pending+1, proofTip+1, tc.pending)
			if retired := loadRetirements(t, fixture.db, fixture.blockchainID); retired != want {
				t.Fatalf("retired %q, want %q", retired, want)
			}
			if drifts := loadNonceDrifts(t, fixture.db, fixture.blockchainID); len(drifts) != 0 {
				t.Fatalf("drifts %+v, want none once the wrong answer is retired", drifts)
			}
			named := fmt.Sprintf("address=%s account_nonce=%d block_position=%d retired=1", fixture.signerAddress,
				tc.pending, proofTip+1)
			if logged := logs.String(); !strings.Contains(logged, retiredLog) || !strings.Contains(logged, named) {
				t.Fatalf("logged %s; want the retirement named with %s", logged, named)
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
		var payoutTaken, legTaken bool
		takenErr := fixture.db.Raw(`SELECT evm_payout_nonce_consumed_elsewhere(?, ?, 7, ?),
			evm_nonce_consumed_elsewhere(?, ?, 6, ?)`, fixture.blockchainID, fixture.signerAddress,
			reconciled.prepared.TxHash, fixture.blockchainID, fixture.signerAddress, reconciled.prepared.TxHash).
			Row().Scan(&payoutTaken, &legTaken)
		candidates, candidatesErr := fixture.store.consumedPayoutCandidates(t.Context(), networks, testReorgDepth)
		fills, fillsErr := fixture.store.openNonceGapFills(t.Context(), networks, testReorgDepth)
		if err := errors.Join(keptErr, recordedErr, takenErr, candidatesErr, fillsErr); err != nil || len(fills) != 1 {
			t.Fatalf("read the kept answers (%d fills): %v", len(fills), err)
		}
		return fmt.Sprintf("kept %s, recorded %s, taken %t/%t, candidates %d, fill proven %t",
			answerAt(kept), answerAt(recorded), payoutTaken, legTaken, len(candidates), fills[0].Proven)
	}
	if got, want := view(), "kept 9@2, recorded 9@2, taken true/true, candidates 0, fill proven true"; got != want {
		t.Fatalf("before any retirement: %s, want %s", got, want)
	}

	// The newest confirmed block reads 8: both answers were too high.
	id, hash := blockAt(t, fixture, hashes, tip)
	if err := RetireContradictedAnswers(fixture.db, fixture.blockchainID, fixture.signerAddress, AccountNonceAt{
		BlockID: id, BlockPosition: tip, BlockHash: hash, Nonce: 8,
	}, preparationProviderID, "retirement-test"); err != nil {
		t.Fatal(err)
	}
	if got, want := view(), "kept none, recorded none, taken false/false, candidates 1, fill proven false"; got != want {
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

// The schema retires a kept answer only on a lower one read at a newer canonical block the chain has confirmed, and a
// retirement never changes: the runtime may add one, and nothing may edit or remove it.
func TestOnlyALowerAnswerAtANewerConfirmedBlockRetiresAKeptOne(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	// A count of 2 through block 5: block 4 is confirmed, block 5 is not yet.
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 2, 5)
	wrong := keepAnswer(t, fixture, hashes, "1", 2, 3)
	// Not above the newer answer, and at the newer block itself: both stand.
	keepAnswer(t, fixture, hashes, "0", 2, 1)
	keepAnswer(t, fixture, hashes, "2", 4, 5)
	insert := func(proof, blockchainID uuid.UUID, position int64, answer uint64) error {
		id, hash := blockAt(t, fixture, hashes, position)
		return fixture.db.Exec(`
			INSERT INTO evm_nonce_proof_retirements (
				proof_id, blockchain_id, block_id, block_position, block_hash, account_nonce, provider, retired_by)
			VALUES (?, ?, ?, ?, ?, ?::numeric, 'guard-test', 'guard-test')`,
			proof, blockchainID, id, position, hash, strconv.FormatUint(answer, 10)).Error
	}
	const refused = "a kept nonce answer is retired only by a lower one at a newer canonical block the chain has confirmed"
	refuses := func(name string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), refused) {
			t.Errorf("%s: %v, want %q", name, err, refused)
		}
	}
	refuses("an answer not lower", insert(wrong, fixture.blockchainID, 4, 3))
	refuses("at the kept answer's own block", insert(wrong, fixture.blockchainID, 2, 1))
	refuses("at a block not yet confirmed", insert(wrong, fixture.blockchainID, 5, 1))
	refuses("on another network", insert(wrong, uuid.New(), 4, 1))

	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		id, hash := blockAt(t, fixture, hashes, 4)
		if err := RetireContradictedAnswers(runtime, fixture.blockchainID, fixture.signerAddress, AccountNonceAt{
			BlockID: id, BlockPosition: 4, BlockHash: hash, Nonce: 1,
		}, preparationProviderID, "guard-test"); err != nil {
			t.Fatal(err)
		}
		for _, statement := range []string{
			`UPDATE evm_nonce_proof_retirements SET provider = 'edited'`, `DELETE FROM evm_nonce_proof_retirements`,
		} {
			if err := runtime.Exec(statement).Error; err == nil || !strings.Contains(err.Error(), "permission denied") {
				t.Errorf("the runtime ran %q: %v, want it refused", statement, err)
			}
		}
	})
	if retired := loadRetirements(t, fixture.db, fixture.blockchainID); retired != "2/3 by 4/1" {
		t.Fatalf("retired %q, want only the answer 3 at block 2", retired)
	}
	for _, statement := range []string{
		`UPDATE evm_nonce_proof_retirements SET provider = 'edited'`, `DELETE FROM evm_nonce_proof_retirements`,
	} {
		if err := fixture.db.Exec(statement).Error; err == nil ||
			!strings.Contains(err.Error(), "a nonce proof retirement is evidence and never changes") {
			t.Errorf("the owner ran %q: %v, want it refused", statement, err)
		}
	}

	// Off the canonical chain a block neither retires an answer nor has one retired; unretired answers, so only the guard.
	early := keepAnswer(t, fixture, hashes, "3", 1, 4)
	testutil.MustExec(t, fixture.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position = 3`,
		fixture.blockchainID)
	refuses("at an orphaned block", insert(early, fixture.blockchainID, 3, 1))
	late := keepAnswer(t, fixture, hashes, "4", 2, 5)
	testutil.MustExec(t, fixture.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position = 2`,
		fixture.blockchainID)
	refuses("of an answer at an orphaned block", insert(late, fixture.blockchainID, 4, 1))
}

// Each transaction the treasury sent that landed by the newer block took a nonce, so an answer below their count retires
// nothing: a node answering 0 for a block it does not hold cannot retire the true answer an outside send left.
func TestAnAnswerBelowTheTreasurysLandedSendsRetiresNothing(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 2, 5)
	// An outside transaction from the treasury landed at block 1.
	testutil.MustExec(t, fixture.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
			effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position,
			confirmation_calculated_at, scanner_stale, sender_address, created_at, updated_at)
		SELECT ?, block.blockchain_id, ?, block.id, block.position, block.block_hash, 'detected',
		       head.policy_id, head.policy_version, 'count', 2, 0, 2, 0, block.position + 1, now(), false, ?, now(), now()
		  FROM chain_blocks AS block
		  JOIN confirmation_policy_heads AS head ON head.blockchain_id = block.blockchain_id
		 WHERE block.blockchain_id = ? AND block.position = 1 AND block.status = 'canonical'`,
		uuid.New(), "0x"+strings.Repeat("ab", 32), strings.ToLower(fixture.signerAddress), fixture.blockchainID)
	keepAnswer(t, fixture, hashes, "0", 2, 1)
	// A provider answered 3 at block 3 for a true 1.
	keepAnswer(t, fixture, hashes, "1", 3, 3)
	retire := func(answer uint64) string {
		t.Helper()
		id, hash := blockAt(t, fixture, hashes, 4)
		if err := RetireContradictedAnswers(fixture.db, fixture.blockchainID, fixture.signerAddress, AccountNonceAt{
			BlockID: id, BlockPosition: 4, BlockHash: hash, Nonce: answer,
		}, preparationProviderID, "floor-test"); err != nil {
			t.Fatal(err)
		}
		return loadRetirements(t, fixture.db, fixture.blockchainID)
	}
	if retired := retire(0); retired != "" {
		t.Fatalf("a 0 below the treasury's landed send retired %q", retired)
	}
	if retired := retire(1); retired != "3/3 by 4/1" {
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
