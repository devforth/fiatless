package evmoutbound

import (
	"context"
	"errors"
	"maps"
	"math/big"
	"strings"
	"testing"
	"time"

	ethwallet "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/wallet"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	keywallet "github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A native sweep from its lane through the real scanner, confirmations and settlement. The scanner
// links the sweep's own transaction, the confirmations post its legs and fee from chain effects (InternalMoveLeg),
// and only then does settlement end it: no settlement posting, its one fee hold released, the deposit debited the
// amount and the fee and the treasury credited the amount, each once; re-running the late work posts nothing new.
func TestANativeSweepFromItsLaneThroughTheScannerToSettlement(t *testing.T) {
	t.Parallel()
	f := seedSweepLifecycleFixture(t)
	source := f.source(t, 31)
	sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
	fee, moves := f.sweepToSettlement(t, sweepID)
	want := map[string]string{
		source.lower():              "-" + weiText(new(big.Int).Add(ether("1"), fee)),
		strings.ToLower(f.treasury): "1",
	}
	if !maps.Equal(moves, want) {
		t.Fatalf("the sweep posted %v by address, want %v", moves, want)
	}
}

// Sends the queued sweep from its lane and takes it through the scanner, the confirmations and its settlement: its
// network fee, and what its transaction posted by address, the same after the late work ran again.
func (f *sweepFixture) sweepToSettlement(t *testing.T, sweepID uuid.UUID) (*big.Int, map[string]string) {
	t.Helper()
	ctx := context.Background()
	node := sweepNode(ether("2"), nil)
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, sweepID); state != "broadcast/1/-/1/1/-" || len(node.sent) != 1 {
		t.Fatalf("the sweep is %s with %d sent, want it broadcast under its fee hold", state, len(node.sent))
	}
	var signed types.Transaction
	if err := signed.UnmarshalBinary(node.sent[0]); err != nil {
		t.Fatal(err)
	}

	rpc := newOutboundLifecycleRPC(t, &signed)
	source2, err := chainevm.NewRPCSource(rpc, chainevm.RPCSourceConfig{ChainID: big.NewInt(8453)})
	if err != nil {
		t.Fatal(err)
	}
	decoder, err := chainevm.NewDecoder(chainevm.Asset{ChainAssetID: f.nativeAssetID, Decimals: 18}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(f.db, canonical.WithAddressMode(f.blockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	scanner, err := scan.NewScanner(f.db, scan.Envelopes(source2), decoder,
		writer, scan.Config{
			Stream: chainevm.Stream, BlockchainID: f.blockchainID, AllowlistRevision: outboundLifecycleRevision,
			Owner: "sweep-lifecycle-scanner", Provider: "test:node-rpc", LeaseDuration: time.Minute, MaxReorgDepth: 8,
			AddressMode: canonical.AddressCaseInsensitive,
		})
	if err != nil {
		t.Fatal(err)
	}
	if result, err := scanner.Provision(ctx); err != nil || result.Outcome != scan.OutcomeProvisioned {
		t.Fatalf("provision the scanner: %+v %v", result, err)
	}
	processor, err := confirmationworker.NewProcessor(f.db, "sweep-lifecycle-confirmations")
	if err != nil {
		t.Fatal(err)
	}
	// Each block: the scanner, the confirmations, then the lane's settlement, as their loops interleave.
	var settled CanonicalSettlementResult
	for height := outboundLifecycleAnchor + 1; height <= outboundLifecycleAnchor+2; height++ {
		rpc.head = height
		if result, err := scanner.RunOnce(ctx); err != nil || result.Outcome != scan.OutcomeBlock {
			t.Fatalf("ingest block %d: %+v %v", height, result, err)
		}
		for range 3 {
			if err := processor.ProcessNext(ctx, f.blockchainID, chainevm.Stream); err != nil &&
				!errors.Is(err, confirmationworker.ErrNoTransaction) {
				t.Fatalf("confirm block %d: %v", height, err)
			}
			result, err := f.store.processNextCanonicalWithdrawalAllNetworks(ctx, "sweep-lifecycle-settlement")
			if err != nil && !errors.Is(err, ErrNoCanonicalWithdrawal) {
				t.Fatalf("settle at block %d: %v", height, err)
			}
			if result.Settled {
				settled = result
			}
		}
	}
	if !settled.Settled || settled.Status != models.WithdrawalStatusConfirmed || settled.WithdrawalID != sweepID {
		t.Fatalf("the sweep settled %+v, want confirmed", settled)
	}
	var landed uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND lower(tx_hash) = ?`,
		f.blockchainID, strings.ToLower(signed.Hash().Hex())).Row().Scan(&landed); err != nil {
		t.Fatal(err)
	}
	if trail := f.ledgerTrail(t, sweepID, landed); trail != "0/network_fee:released:posted_from_chain_effects/deposit,sweep" {
		t.Fatalf("the settled sweep left %s, want no settlement posting, its hold released and both its roles", trail)
	}
	moves := func() map[string]string {
		var rows []struct {
			Address string `gorm:"column:address"`
			Amount  string `gorm:"column:amount"`
		}
		if err := f.db.Raw(`
			SELECT lower(effect.address) AS address,
			       trim_scale(sum(CASE posting.direction WHEN 'debit' THEN -posting.amount ELSE posting.amount END))::text
			           AS amount
			  FROM ledger_postings AS posting
			  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
			  JOIN chain_events AS event ON event.id = effect.event_id
			 WHERE event.chain_transaction_id = ?
			 GROUP BY lower(effect.address)`, landed).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, row := range rows {
			got[row.Address] = row.Amount
		}
		return got
	}
	posted := moves()
	if err := processor.ProcessNext(ctx, f.blockchainID, chainevm.Stream); err != nil &&
		!errors.Is(err, confirmationworker.ErrNoTransaction) {
		t.Fatal(err)
	}
	if again := moves(); !maps.Equal(again, posted) {
		t.Fatalf("late work posted again: %v after %v", again, posted)
	}
	return new(big.Int).Mul(big.NewInt(21_000), signed.GasPrice()), posted
}

// Wei as ether, exact.
func weiText(wei *big.Int) string {
	whole, fraction := new(big.Int).QuoRem(wei, ether("1"), new(big.Int))
	if fraction.Sign() == 0 {
		return whole.String()
	}
	digits := strings.TrimRight(strings.Repeat("0", 18-len(fraction.String()))+fraction.String(), "0")
	return whole.String() + "." + digits
}

// The outbound lifecycle network, its scanner's anchor and the confirmed block below it, swept by policy, its native
// account funded and deposit keys derived from the test mnemonic.
func seedSweepLifecycleFixture(t *testing.T) *sweepFixture {
	t.Helper()
	f := &sweepFixture{preparationFixture: seedOutboundLifecycleFixture(t)}
	anchor := outboundLifecycleAnchorHeader()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, status, block_time)
		VALUES (gen_random_uuid(), ?, ?, ?, ?, 'canonical', now())`, f.blockchainID, outboundLifecycleAnchor-1,
		strings.ToLower(anchor.ParentHash.Hex()), strings.ToLower(common.HexToHash("0x0fff").Hex()))
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_sweep_policies (
			chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount, changed_by, change_reason
		) VALUES (?, ?, 1, 0, 'evm-sweep-test', 'fixture')`, f.nativeAssetID, f.blockchainID)
	fundPreparationAccount(t, f.preparationFixture, f.nativeAssetID, "5")
	// EIP-55, as composition binds every EVM treasury: a sweep pays exactly the bound address, in canonical form.
	f.treasury = common.HexToAddress(f.signerAddress).Hex()
	testutil.WithTriggersDisabled(t, f.db, "chain_signer_bindings", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_signer_bindings SET main_address = ? WHERE blockchain_id = ?`,
			f.treasury, f.blockchainID)
	})
	f.generator = keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, "")
	f.wallets = &sweepWallets{blockchainID: f.blockchainID, wallets: map[string]*ethwallet.EthereumWallet{}}
	keys, err := NewDepositKeys(f.wallets, f.generator, 60)
	if err != nil {
		t.Fatal(err)
	}
	f.keys, f.metaID = keys, uuid.New()
	testutil.SeedCustodyRoot(t, f.db, f.metaID, f.blockchainID, f.treasury)
	return f
}
