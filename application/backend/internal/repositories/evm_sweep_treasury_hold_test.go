package repositories_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"
	"fiatless/internal/quarantine"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// Ethereum mainnet's answers to the treasury probe, a transfer of nothing from the treasury to itself.
const (
	usdtFrozenTreasury = "ethereum-mainnet-usdt-self-transfer-zero-from-blacklisted.json"
	usdtPaused         = "ethereum-mainnet-usdt-self-transfer-zero-paused.json"
	usdcPaused         = "ethereum-mainnet-usdc-self-transfer-zero-paused.json"
)

func (f *drainFixture) payoutLanes(payouts *evmoutbound.Worker) map[string]func(context.Context) error {
	return map[string]func(context.Context) error{
		"payout": payouts.ProcessNext, "payout-settle": payouts.SettleNext,
		"payout-reconcile": payouts.ReconcileNext, "payout-recover": payouts.RecoverExpired,
	}
}

// The probes the lane sent: the treasury's transfer of nothing to itself.
func (f *drainFixture) treasuryProbes() []drainCall {
	return f.treasuryTransfers(0)
}

// The treasury's transfers of amount to itself the lane simulated.
func (f *drainFixture) treasuryTransfers(amount int64) []drainCall {
	treasury, token := common.HexToAddress(sweepTreasuryAddress), common.HexToAddress(drainTokenContract)
	want := append(append(append([]byte{}, drainTransferSelector...), common.LeftPadBytes(treasury.Bytes(), 32)...),
		common.LeftPadBytes(big.NewInt(amount).Bytes(), 32)...)
	var probes []drainCall
	for _, simulated := range f.world.Simulated() {
		if simulated.call.From == treasury && simulated.call.To != nil && *simulated.call.To == token &&
			bytes.Equal(simulated.call.Data, want) && simulated.call.Value.Sign() == 0 {
			probes = append(probes, simulated)
		}
	}
	return probes
}

type drainTokenItem struct {
	Status   string `gorm:"column:status"`
	Attempts int    `gorm:"column:attempt_count"`
	Failure  string `gorm:"column:failure"`
	Tried    bool   `gorm:"column:tried"`
}

// The wallet's first token item, which a hold must leave queued and untried.
func (f *drainFixture) tokenItem(t *testing.T, wallet uuid.UUID) drainTokenItem {
	t.Helper()
	var item drainTokenItem
	if err := f.db.Raw(`
		SELECT status, attempt_count, COALESCE(failure_code, '') AS failure, last_attempt_at IS NOT NULL AS tried
		  FROM evm_sweep_items WHERE deposit_wallet_id = ? AND chain_asset_id = ?
		 ORDER BY created_at, id LIMIT 1`, wallet, f.asset.TokenAssetID).Scan(&item).Error; err != nil {
		t.Fatal(err)
	}
	return item
}

// The hold, as the treasury view reads it.
func (f *drainFixture) held(t *testing.T) bool {
	t.Helper()
	return f.scalar(t, `SELECT count(*) FROM treasury_transfer_refusals WHERE blockchain_id = ? AND chain_asset_id = ?`,
		f.asset.BlockchainID, f.asset.TokenAssetID) == 1
}

// Nothing was planned for the token's wallet: no leg, so no top-up, and no fee hold.
func (f *drainFixture) walletUntouched(t *testing.T, wallet uuid.UUID) error {
	t.Helper()
	if legs := f.scalar(t, `SELECT count(*) FROM evm_sweep_leg_executions AS leg
		JOIN evm_sweep_items AS item ON item.id = leg.evm_sweep_item_id
		WHERE item.deposit_wallet_id = ?`, wallet); legs != 0 {
		return fmt.Errorf("the token's wallet has %d legs", legs)
	}
	if holds := f.scalar(t, `SELECT count(*) FROM evm_sweep_fee_reservations AS hold
		JOIN evm_sweep_items AS item ON item.id = hold.evm_sweep_item_id
		WHERE item.deposit_wallet_id = ?`, wallet); holds != 0 {
		return fmt.Errorf("the token's wallet has %d fee holds", holds)
	}
	if state := testutil.SetAsideState(t, f.db, quarantine.SweepItem, wallet); state != "none" {
		return fmt.Errorf("the token's wallet is set aside: %s", state)
	}
	return nil
}

// Home's "Ready to pay out" for the token, as the treasury view reads it.
func (f *drainFixture) tokenPayable(t *testing.T, payouts *evmoutbound.Worker) string {
	t.Helper()
	return f.tokenOverview(t, payouts).Payable
}

// The token's row of the treasury view, which the route serves as the spec says.
func (f *drainFixture) tokenOverview(t *testing.T, payouts *evmoutbound.Worker) treasurycustody.AssetOverview {
	t.Helper()
	networks, err := treasurycustody.Overview(t.Context(), f.db, payouts.PayoutCeilings())
	if err != nil {
		t.Fatal(err)
	}
	requireTreasurySpec(t, networks)
	for _, network := range networks {
		for _, asset := range network.Assets {
			if asset.AssetID == f.asset.TokenAssetID {
				return asset
			}
		}
	}
	t.Fatal("the treasury view does not list the token")
	return treasurycustody.AssetOverview{}
}

func requireTreasurySpec(t *testing.T, networks []treasurycustody.NetworkOverview) {
	t.Helper()
	doc, err := testutil.LoadOpenAPIDocument("api/fiatless-operator.yaml")
	if err != nil {
		t.Fatal(err)
	}
	schema, err := doc.Resolve(map[string]any{"$ref": "#/components/schemas/TreasuryOverview"})
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{"networks": networks})
	if err != nil {
		t.Fatal(err)
	}
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatal(err)
	}
	if problems := doc.Validate(value, schema, "$"); len(problems) > 0 {
		t.Fatalf("the treasury view breaks the spec:\n%s\n%s", strings.Join(problems, "\n"), body)
	}
}

// When the token's refusal row was written, by the database's clock.
func (f *drainFixture) refusedAt(t *testing.T) time.Time {
	t.Helper()
	var at time.Time
	if err := f.db.Raw(`SELECT refused_at FROM treasury_transfer_refusals WHERE blockchain_id = ? AND chain_asset_id = ?`,
		f.asset.BlockchainID, f.asset.TokenAssetID).Scan(&at).Error; err != nil || at.IsZero() {
		t.Fatalf("read the token's refusal: %v", err)
	}
	return at
}

// 3 of the token on the project's ledger, and the treasury read at 10 of it and 10 ETH.
func (f *drainFixture) readTreasury(t *testing.T) {
	t.Helper()
	var account models.ProjectAssetAccount
	if err := f.db.Where("chain_asset_id = ?", f.asset.TokenAssetID).Take(&account).Error; err != nil {
		t.Fatal(err)
	}
	creditOutboundAccount(t, f.db, account, testutil.MustParseExactAmount("3"))
	for asset, balance := range map[uuid.UUID]string{f.asset.NativeAssetID: "10", f.asset.TokenAssetID: "10"} {
		if err := treasurycustody.Record(t.Context(), f.db, treasurycustody.Reading{
			BlockchainID: f.asset.BlockchainID, ChainAssetID: asset, Position: drainChainLength,
			Source: treasurycustody.SourceNode, TreasuryBalance: balance,
		}); err != nil {
			t.Fatalf("record the treasury's custody: %v", err)
		}
	}
}

// The positive case first, so a gate that always holds fails here: the token accepts the treasury's own transfer,
// asked once a pass at the block the plan then reads, and its wallet is planned. Each pilot ERC-20's recorded answer
// to a holder's transfer of nothing to itself passes, Ethereum USDT's empty return included.
func TestATokenThatAcceptsTheTreasuryIsProbedAtThePlansBlockThenPlanned(t *testing.T) {
	t.Parallel()
	for _, recorded := range []string{
		"ethereum-mainnet-usdt-self-transfer-zero-from-holder.json",
		"ethereum-mainnet-usdc-self-transfer-zero-from-holder.json",
		"bsc-mainnet-usdt-self-transfer-zero-from-holder.json",
		"bsc-mainnet-usdc-self-transfer-zero-from-holder.json",
	} {
		t.Run(recorded, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR UPDATE")
			f.world.treasuryAnswer = testutil.RecordedEthCallOutput(t, recorded)
			requireProbedThenPlanned(t, f)
		})
	}
}

func requireProbedThenPlanned(t *testing.T, f *drainFixture) {
	t.Helper()
	ctx := context.Background()
	f.planAll(t)
	passes := 0
	for ; passes < 20 && f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID) == "queued"; passes++ {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatalf("pass %d: %v", passes, err)
		}
	}
	if status := f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID); status != "reserved" {
		t.Fatalf("the token whose treasury may send is %s after %d passes, want reserved:\n%s",
			status, passes, f.sweepReport(t))
	}
	probes := f.treasuryProbes()
	if len(probes) != passes {
		t.Fatalf("%d treasury probes in %d passes with the token queued, want one a pass", len(probes), passes)
	}
	var observed string
	if err := f.db.Raw(`
		SELECT observation.block_hash FROM evm_sweep_erc20_balance_observations AS observation
		  JOIN evm_sweep_items AS item ON item.id = observation.evm_sweep_item_id
		 WHERE item.deposit_wallet_id = ? ORDER BY observation.observed_at LIMIT 1`,
		f.tokenWallet.ID).Scan(&observed).Error; err != nil || observed == "" {
		t.Fatalf("read the token's observation: %q %v", observed, err)
	}
	for _, probe := range probes {
		if strings.ToLower(probe.hash.Hex()) != observed {
			t.Fatalf("the probe asked at %s, the plan's observation read %s", probe.hash.Hex(), observed)
		}
	}
	if f.held(t) {
		t.Fatal("a token that accepts the treasury's transfer is held")
	}
}

// USDT checks only the sender, so a wallet's sweep into a frozen treasury would land and freeze there. The probe
// finds the freeze first: the token waits uncharged and named, while ETH sweeps and payouts go on; once the
// issuer lifts it, the token sweeps by itself, once.
func TestAFrozenUSDTTreasuryHoldsItsSweepsAndNothingElse(t *testing.T) {
	logs := captureSweepLaneLog(t)
	f := newDrainFixture(t, 100*time.Millisecond, "FOR NO KEY UPDATE")
	payouts := f.payoutWorker(t)
	f.readTreasury(t)
	if got := f.tokenPayable(t, payouts); got != "3" {
		t.Fatalf("premise: the token's payable is %s, want its 3 deposited", got)
	}
	payout := f.queuePayout(t, "0.05")
	f.world.refuseTransfers(refusedSender(sweepTreasuryAddress, testutil.RecordedEthCallError(t, usdtFrozenTreasury)))
	nativeSettled := func() bool {
		return f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE status = 'settled'
			AND deposit_wallet_id = ? AND chain_asset_id = ?`, f.nativeWallet.ID, f.asset.NativeAssetID) == 1
	}

	f.scanner.start()
	tally := f.run(2*time.Minute, f.payoutLanes(payouts), func() bool {
		return f.held(t) && nativeSettled() && f.payoutConfirmed(t, payout.ID)
	})
	// Many more passes while held: none may charge the token's wallet.
	tally = f.run(3*time.Second, f.payoutLanes(payouts), func() bool { return false })
	report := fmt.Sprintf("%s\n%s\ntask errors:\n%s", f.sweepReport(t), f.payoutReport(t, payout.ID), tally)
	if !f.held(t) {
		t.Fatalf("the frozen treasury holds nothing:\n%s", report)
	}
	if item := f.tokenItem(t, f.tokenWallet.ID); item.Status != "queued" || item.Attempts != 0 ||
		item.Failure != "" || item.Tried {
		t.Fatalf("the held token's item is %+v, want queued and never charged:\n%s", item, report)
	}
	if err := f.walletUntouched(t, f.tokenWallet.ID); err != nil {
		t.Fatalf("%v:\n%s", err, report)
	}
	if !nativeSettled() || !f.payoutConfirmed(t, payout.ID) {
		t.Fatalf("the token's hold held back the ETH sweep or the payout:\n%s", report)
	}
	if sends := len(f.world.Sent()); sends != 2 {
		t.Fatalf("%d sends while frozen, want the ETH sweep and the payout:\n%s", sends, report)
	}
	// Home says why beside its 0: the token refuses the treasury, since the row was written.
	if got := f.tokenOverview(t, payouts); got.Payable != "0" || got.TransferRefusal == nil ||
		got.TransferRefusal.Code != treasurycustody.TokenRefusesTreasury || !got.TransferRefusal.Since.Equal(f.refusedAt(t)) {
		t.Fatalf("the frozen token reads %s beside %+v, want 0 beside the token's refusal since %s:\n%s",
			got.Payable, got.TransferRefusal, f.refusedAt(t), report)
	}

	f.world.refuseTransfers(nil)
	tokenSettled := func() bool { return f.tokenItem(t, f.tokenWallet.ID).Status == "settled" }
	tally = f.run(2*time.Minute, f.payoutLanes(payouts), tokenSettled)
	f.scanner.halt()
	report = fmt.Sprintf("%s\ntask errors:\n%s", f.sweepReport(t), tally)
	if !tokenSettled() || f.held(t) {
		t.Fatalf("the token did not sweep by itself once the freeze lifted:\n%s", report)
	}
	requireEachSentOnce(t, f, 4, report)
	if got := f.tokenOverview(t, payouts); got.Payable != "3" || got.TransferRefusal != nil {
		t.Fatalf("once the freeze lifted the token reads %s beside %+v, want 3 again and no refusal:\n%s",
			got.Payable, got.TransferRefusal, report)
	}
	requireHoldLoggedOnce(t, logs.String())
}

// The payout lane asks the token at the head and writes the refusal it saw there; the sweep's probe asks at the
// plan's block, confirmations behind. A block from before the row cannot lift it: the token waits, uncharged and
// unlogged, until the plan's block is newer than the refusal, and only then does a passing probe lift it.
func TestASweepProbeAtABlockOlderThanTheRefusalDoesNotLiftIt(t *testing.T) {
	logs := captureSweepLaneLog(t)
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	ctx := context.Background()
	f.planAll(t)
	// The world refuses nothing: the freeze the payout lane saw is above every block the plan has read.
	if _, _, err := treasurycustody.TokenRefusal(ctx, f.db, f.asset.BlockchainID, f.asset.TokenAssetID, true); err != nil {
		t.Fatal(err)
	}
	refused := f.refusedAt(t)
	reserve := func(passes int) {
		for pass := 0; pass < passes && f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID) == "queued"; pass++ {
			if err := f.sweeps.ReserveNext(ctx); err != nil {
				t.Fatalf("pass %d: %v", pass, err)
			}
		}
	}
	lifted := func() bool {
		return strings.Contains(logs.String(), "the token accepts the treasury's own transfer again")
	}
	reserve(5)
	if !f.held(t) || lifted() || f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID) != "queued" {
		t.Fatalf("a probe at a block older than the payout lane's refusal lifted it: held=%t lift logged=%t item %s",
			f.held(t), lifted(), f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID))
	}

	// Blocks produced after the refusal, until the plan reads one of them.
	time.Sleep(time.Until(refused.Truncate(time.Second).Add(time.Second)))
	for range drainRequired + 1 {
		f.scanner.step(time.Millisecond, 0)
	}
	if _, _, failures := f.scanner.counts(); len(failures) > 0 {
		t.Fatalf("the scanner failed: %v", failures)
	}
	reserve(20)
	if f.held(t) || !lifted() || f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID) != "reserved" {
		t.Fatalf("a block newer than the refusal accepts the treasury's transfer, yet held=%t lift logged=%t item %s:\n%s",
			f.held(t), lifted(), f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID), f.sweepReport(t))
	}
}

// unlock-fix-2's residual: a re-freeze the payout lane sees at the head while the row from an earlier freeze still
// stands moves refused_at forward, so a probe at a block made between the unfreeze and the re-freeze, where the token
// accepted the transfer, does not lift it. A refusal never moves refused_at back.
func TestARefreezeSeenAtTheHeadIsNotLiftedByABlockOlderThanIt(t *testing.T) {
	logs := captureSweepLaneLog(t)
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	ctx := context.Background()
	f.planAll(t)
	refuse := func() {
		t.Helper()
		if _, _, err := treasurycustody.TokenRefusal(ctx, f.db, f.asset.BlockchainID, f.asset.TokenAssetID,
			true); err != nil {
			t.Fatal(err)
		}
	}
	refuse()
	first := f.refusedAt(t)
	// The issuer unfreezes: blocks are made after the first refusal, none of them probed.
	time.Sleep(time.Until(first.Truncate(time.Second).Add(time.Second)))
	for range drainRequired + 1 {
		f.scanner.step(time.Millisecond, 0)
	}
	if _, _, failures := f.scanner.counts(); len(failures) > 0 {
		t.Fatalf("the scanner failed: %v", failures)
	}
	// The re-freeze lands at the head and the payout lane records it there.
	time.Sleep(1100 * time.Millisecond)
	refuse()
	second := f.refusedAt(t)
	if !second.After(first) {
		t.Fatalf("the re-freeze left refused_at at %s, want it past the first refusal's %s", second, first)
	}
	for pass := 0; pass < 20 && f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID) == "queued"; pass++ {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}
	if !f.held(t) || strings.Contains(logs.String(), "the token accepts the treasury's own transfer again") ||
		f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID) != "queued" {
		t.Fatalf("a probe at a block older than the re-freeze lifted it: held=%t item %s:\n%s", f.held(t),
			f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID), logs.String())
	}
	testutil.MustExec(t, f.db, `
		UPDATE treasury_transfer_refusals SET refused_at = refused_at + interval '1 hour'
		 WHERE blockchain_id = ? AND chain_asset_id = ?`, f.asset.BlockchainID, f.asset.TokenAssetID)
	ahead := f.refusedAt(t)
	refuse()
	if again := f.refusedAt(t); !again.Equal(ahead) {
		t.Fatalf("a refusal moved refused_at back from %s to %s", ahead, again)
	}
}

// Ethereum's BNB ERC-20 reverts any transfer of nothing (code 3, live) and moves any other amount. The treasury's
// transfer of 1 unit tells that from a freeze: the token is not held, sweeps as before and stays payable.
func TestATokenThatRefusesOnlyATransferOfNothingIsNotHeld(t *testing.T) {
	logs := captureSweepLaneLog(t)
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	payouts := f.payoutWorker(t)
	f.readTreasury(t)
	nothing := testutil.RecordedRPCError{Code: 3, Message: "execution reverted"}
	f.world.refuseTransfers(func(call ethereum.CallMsg) error {
		if len(call.Data) == 68 && new(big.Int).SetBytes(call.Data[36:]).Sign() == 0 {
			return nothing
		}
		return nil
	})
	requireProbedThenPlanned(t, f)
	ones := f.treasuryTransfers(1)
	if len(ones) != len(f.treasuryProbes()) || ones[0].hash != f.treasuryProbes()[0].hash {
		t.Fatalf("%d transfers of 1 unit for %d refused transfers of nothing, want one each at the plan's block",
			len(ones), len(f.treasuryProbes()))
	}
	if got := f.tokenOverview(t, payouts); got.Payable != "3" || got.TransferRefusal != nil {
		t.Fatalf("the token reads %s beside %+v, want its 3 and no refusal", got.Payable, got.TransferRefusal)
	}
	if strings.Contains(logs.String(), "refuses the treasury's own transfer") {
		t.Fatalf("the log blames the treasury:\n%s", logs.String())
	}
}

// The hold and its lift are each logged once, the hold by its cause, its token, the treasury and what to do.
func requireHoldLoggedOnce(t *testing.T, logs string) {
	t.Helper()
	var holds, lifts []string
	for _, line := range strings.Split(logs, "\n") {
		switch {
		case strings.Contains(line, "the token refuses the treasury's own transfer"):
			holds = append(holds, line)
		case strings.Contains(line, "the token accepts the treasury's own transfer again"):
			lifts = append(lifts, line)
		}
	}
	if len(holds) != 1 || len(lifts) != 1 {
		t.Fatalf("%d hold and %d lift lines, want one of each:\n%s", len(holds), len(lifts), logs)
	}
	for _, named := range []string{"level=WARN", drainTokenContract, sweepTreasuryAddress, "cause=", "freeze",
		"pause", treasurycustody.TokenRefusesTreasury, "next_step=", "lane-backlog-alerts.md"} {
		if !strings.Contains(strings.ToLower(holds[0]), strings.ToLower(named)) {
			t.Fatalf("the hold's log line does not name %q:\n%s", named, holds[0])
		}
	}
}

// A pause refuses every transfer, the treasury's own included: each of the token's wallets waits with no attempt
// spent, and the first pass after the unpause sweeps each, once, with no operator.
func TestAPausedTokenWaitsUnchargedAndSweepsOnceItResumes(t *testing.T) {
	t.Parallel()
	for _, recorded := range []string{usdtPaused, usdcPaused} {
		t.Run(recorded, func(t *testing.T) {
			t.Parallel()
			f := newDrainFixture(t, 100*time.Millisecond, "FOR NO KEY UPDATE")
			second := newSweepDepositWallet(t, f.db, f.asset)
			f.seedDeposit(t, second, f.asset.TokenAssetID, 6, "2")
			wallets := []uuid.UUID{f.tokenWallet.ID, second.ID}
			payouts := f.payoutWorker(t)
			payout := f.queuePayout(t, "0.05")
			paused := testutil.RecordedEthCallError(t, recorded)
			f.world.refuseTransfers(func(ethereum.CallMsg) error { return paused })
			nativeSettled := func() bool {
				return f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE status = 'settled'
					AND deposit_wallet_id = ? AND chain_asset_id = ?`,
					f.nativeWallet.ID, f.asset.NativeAssetID) == 1
			}

			f.scanner.start()
			tally := f.run(2*time.Minute, f.payoutLanes(payouts), func() bool {
				return f.held(t) && nativeSettled() && f.payoutConfirmed(t, payout.ID)
			})
			tally = f.run(3*time.Second, f.payoutLanes(payouts), func() bool { return false })
			report := fmt.Sprintf("%s\n%s\ntask errors:\n%s", f.sweepReport(t), f.payoutReport(t, payout.ID), tally)
			if !f.held(t) {
				t.Fatalf("the paused token is not held:\n%s", report)
			}
			for _, wallet := range wallets {
				if item := f.tokenItem(t, wallet); item.Status != "queued" || item.Attempts != 0 || item.Tried {
					t.Fatalf("a paused wallet's item is %+v, want queued and never charged:\n%s", item, report)
				}
				if err := f.walletUntouched(t, wallet); err != nil {
					t.Fatalf("%v:\n%s", err, report)
				}
			}
			if !nativeSettled() || !f.payoutConfirmed(t, payout.ID) || len(f.world.Sent()) != 2 {
				t.Fatalf("the pause of one token held back the ETH sweep or the payout:\n%s", report)
			}

			f.world.refuseTransfers(nil)
			swept := func() bool {
				return f.tokenItem(t, wallets[0]).Status == "settled" && f.tokenItem(t, wallets[1]).Status == "settled"
			}
			tally = f.run(2*time.Minute, f.payoutLanes(payouts), swept)
			f.scanner.halt()
			report = fmt.Sprintf("%s\ntask errors:\n%s", f.sweepReport(t), tally)
			if !swept() || f.held(t) || f.tokenItem(t, wallets[0]).Attempts != 0 ||
				f.tokenItem(t, wallets[1]).Attempts != 0 {
				t.Fatalf("the token's wallets did not sweep by themselves, uncharged, after the unpause:\n%s", report)
			}
			// The ETH sweep and the payout, then each token wallet's top-up and transfer.
			requireEachSentOnce(t, f, 6, report)
		})
	}
}

// A probe the node does not answer records no refusal: the native sweep goes on, the token's wallet waits uncharged
// rather than plan unprobed, and once the node answers it is swept, each send once.
func TestATreasuryProbeTheNodeDoesNotAnswerHoldsNothing(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, 100*time.Millisecond, "FOR NO KEY UPDATE")
	f.world.refuseTransfers(refusedSender(sweepTreasuryAddress, errors.New("dial tcp: connection refused")))
	nativeSettled := func() bool { return f.itemStatus(t, f.nativeWallet.ID, f.asset.NativeAssetID) == "settled" }
	f.scanner.start()
	tally := f.run(time.Minute, nil, nativeSettled)
	report := fmt.Sprintf("%s\ntask errors:\n%s", f.sweepReport(t), tally)
	if len(f.treasuryProbes()) == 0 {
		t.Fatalf("the treasury was never probed, so this proves nothing:\n%s", report)
	}
	item := f.tokenItem(t, f.tokenWallet.ID)
	if !nativeSettled() || f.held(t) || item.Status != "queued" || item.Attempts != 0 || item.Tried {
		t.Fatalf("unanswered, the token is held=%t with item %+v; want the native sweep settled and the token's "+
			"wallet queued, uncharged, with no refusal recorded:\n%s", f.held(t), item, report)
	}
	if err := f.walletUntouched(t, f.tokenWallet.ID); err != nil {
		t.Fatalf("%v:\n%s", err, report)
	}
	// Left out of each pass, not observed and asked again: waiting wallets would crowd the lane's candidates.
	if observed := f.observedAt(t); len(observed) != 0 {
		t.Fatalf("the token's wallet was observed at %v while its treasury went unanswered:\n%s", observed, report)
	}
	f.world.refuseTransfers(nil)
	tally = f.run(2*time.Minute, nil, func() bool { return f.sweepsSettled(t) })
	f.scanner.halt()
	report = fmt.Sprintf("%s\ntask errors:\n%s", f.sweepReport(t), tally)
	if !f.sweepsSettled(t) || f.held(t) {
		t.Fatalf("answered, the token was not swept (held=%t):\n%s", f.held(t), report)
	}
	requireEachSentOnce(t, f, 3, report)
}

func requireEachSentOnce(t *testing.T, f *drainFixture, want int, report string) {
	t.Helper()
	sent := f.world.Sent()
	seen := map[common.Hash]bool{}
	for _, transaction := range sent {
		if seen[transaction.Hash()] {
			t.Fatalf("transaction %s was sent twice:\n%s", transaction.Hash().Hex(), report)
		}
		seen[transaction.Hash()] = true
	}
	if len(sent) != want || len(f.world.Refused()) != 0 {
		t.Fatalf("%d sends and %v refused, want %d, each once:\n%s", len(sent), f.world.Refused(), want, report)
	}
}
