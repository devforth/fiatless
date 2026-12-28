package solanaoutbound

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The payout lane's sweep instance: the deposit's key authorises each transfer, the treasury's pays its fee.
const SweepOwner = "fiatless-solana-sweep"

// A consolidation's signatures: the treasury's as fee payer, the deposit wallet's as authority.
const sweepSignatures = 2

// How a sweep ends unsigned and uncharged; the planner plans its wallet again after its quiet period.
const (
	sweepStaleCode         = "sweep_stale"
	sourceRefusesCode      = "source_refuses_the_sweep"
	depositKeyMismatchCode = outbound.DepositKeyMismatchCode
)

// Why a sweep waits unclaimed or deferred: the treasury cannot pay its fee or rent, or cannot receive its mint.
const (
	feePayerShortCode        = "treasury_funds_insufficient"
	treasuryAccountBlockCode = "treasury_token_account_unusable"
	nodeNotReadyCode         = "node_not_ready"
)

// What the sends in flight hold of the treasury's lamports, as the payout gate counts them; network is SQL.
func HeldLamports(network string) string {
	return `(1000000000 * COALESCE((SELECT sum(hold.amount) FROM withdrawal_reservations AS hold
		                         JOIN chain_assets AS sol ON sol.id = hold.chain_asset_id AND sol.standard = 'native'
		                        WHERE hold.blockchain_id = ` + network + ` AND hold.status = 'active'), 0))`
}

// A payout or sweep took the fee payer's room between its gate and the native account lock.
var ErrFeePayerRoomTaken = errors.New("the Solana treasury's room above its rent-exempt minimum was taken")

// The gate again under the native account lock every payout's holds are written under; room nil skips it.
func RequireFeePayerRoom(tx *gorm.DB, blockchainID uuid.UUID, room *big.Int) error {
	if room == nil {
		return nil
	}
	var taken bool
	if err := tx.Raw(`SELECT `+HeldLamports("?")+` > ?::numeric`, blockchainID, room.String()).
		Row().Scan(&taken); err != nil {
		return fmt.Errorf("read what the Solana fee payer holds: %w", err)
	}
	if taken {
		return ErrFeePayerRoomTaken
	}
	return nil
}

// What the treasury can carry, read before the claim: its lamports, each mint's opening rent, and the mints that wait.
type feePayer struct {
	TreasuryBalance
	fee              int64
	rent             map[uuid.UUID]int64
	unusable, unread []uuid.UUID
}

// Why the treasury cannot carry this sweep (alias candidate), NULL if it can; integers and UUIDs only. A held payment's
// send never enters the treasury's own token accounts: only its planned fee and rent have to be there.
func (p feePayer) heldBackReason() string {
	rent := "0"
	if len(p.rent) > 0 {
		var cases strings.Builder
		cases.WriteString("CASE candidate.chain_asset_id")
		for assetID, lamports := range p.rent {
			fmt.Fprintf(&cases, " WHEN '%s'::uuid THEN %d", assetID, lamports)
		}
		rent = cases.String() + " ELSE 0 END"
	}
	return fmt.Sprintf(`CASE
	         WHEN candidate.payment_hold_id IS NULL AND %s THEN '%s'
	         WHEN candidate.payment_hold_id IS NULL AND %s THEN '%s'
	         WHEN %d::numeric - %d - CASE WHEN candidate.payment_hold_id IS NULL THEN %d + %s
	                                      ELSE candidate.max_fee_atomic END - %s < 0 THEN '%s'
	       END`,
		candidateAssetIn(p.unusable), treasuryAccountBlockCode, candidateAssetIn(p.unread), nodeNotReadyCode,
		p.Lamports, p.RentExemptLamports, p.fee, rent, "(1000000000 * "+solHolds.Held("candidate.blockchain_id")+")",
		treasuryHeldBackCode)
}

type DepositKeyResolver interface {
	Signer(ctx context.Context, key outbound.DepositKey) (DepositSigner, error)
}

type SweepWorker struct {
	store    *Store
	node     Node
	treasury SweepSigner
	deposits DepositKeyResolver
	config   WorkerConfig
}

func NewSweepWorker(
	store *Store, node Node, treasury SweepSigner, deposits DepositKeyResolver, config WorkerConfig,
) (*SweepWorker, error) {
	config, err := config.checked()
	if store == nil || node == nil || treasury == nil || deposits == nil || err != nil {
		return nil, ErrInvalidWorker
	}
	return &SweepWorker{store: store, node: node, treasury: treasury, deposits: deposits, config: config}, nil
}

// One claimed sweep: the deposit is the source, the treasury the fee payer and the destination.
type SweepExecution struct {
	Execution
	Key      outbound.DepositKey
	Treasury string
	// A held payment's send: its destination is the address the shop named, not the treasury.
	HeldPayment bool
	// Every lamport the sweep may hold for its fee and rent, as the planner priced it.
	MaxFee int64
}

func (w *SweepWorker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	due, err := w.store.hasDueWithdrawal(ctx, w.config.NetworkIDs, true)
	if err != nil || !due {
		return err
	}
	// Before the claim, so the gate holds back what the fee payer cannot carry; an unanswered read spends nothing.
	treasury, err := w.node.Treasury(ctx, w.treasury.Address())
	if err != nil {
		return err
	}
	payer, err := w.feePayer(ctx, treasury)
	if err != nil {
		return err
	}
	execution, err := w.store.claimSweep(ctx, w.config, payer)
	if errors.Is(err, ErrNoWork) {
		return w.store.markWaiting(ctx, w.config.NetworkIDs, payer.heldBackReason(),
			outbound.ClaimedKinds("candidate", true, false))
	}
	if err != nil {
		return err
	}
	lease := execution.Lease
	rent := payer.rent[lease.ChainAssetID]
	if execution.HeldPayment {
		rent, err = openingRent(ctx, w.node, execution.Execution, treasury)
		switch {
		case errors.Is(err, ErrDestinationAccountUnusable):
			applog.L().Warn("the address a held payment goes to cannot receive its token; the send ends unsigned",
				"withdrawal_id", lease.WithdrawalID, "network_id", lease.BlockchainID, "error", err)
			return w.store.FailUnsignedClaim(ctx, lease, destinationUnusableCode,
				"the address cannot receive this token, so the transfer was not signed and paid no fee")
		case err != nil:
			return errors.Join(err, w.deferClaim(ctx, lease, destinationUnknownCode))
		}
	}
	if payer.fee+rent > execution.MaxFee {
		return w.store.FailUnsignedClaim(ctx, lease, sweepStaleCode,
			"the sweep's fee and rent are above the ceiling it was planned under; the planner plans it again")
	}
	source, err := w.deposits.Signer(ctx, execution.Key)
	if errors.Is(err, outbound.ErrDepositKeyMismatch) {
		return w.setAside(ctx, *execution)
	}
	if err != nil {
		return errors.Join(err, w.deferClaim(ctx, lease, outbound.SigningInterruptedCode))
	}
	plan := SweepPlan{
		Treasury: execution.Treasury, Source: execution.SourceAddress, Destination: execution.DestinationAddress,
		Amount: execution.AmountAtomic, Mint: execution.Mint,
		Decimals: uint8(execution.AssetDecimals), //nolint:gosec // G115: chain_assets holds 0..255
	}
	if passed, err := w.dryRun(ctx, *execution, plan); !passed {
		return err
	}
	window, err := ScannedWindow(ctx, w.store.db, lease.BlockchainID)
	if errors.Is(err, ErrBlockhashUnscanned) {
		applog.L().Info("a sweep waits for the scanner's next block to sign under", "lane", "solana",
			"network_id", lease.BlockchainID, "reason", err)
		return w.deferClaim(ctx, lease, "blockhash_unavailable")
	}
	if err != nil {
		return errors.Join(fmt.Errorf("read a Solana blockhash window: %w", err),
			w.deferClaim(ctx, lease, "blockhash_unavailable"))
	}
	// What every send in flight may hold beside this one: the treasury keeps its floor once all of them land.
	room := new(big.Int).SetUint64(treasury.Lamports)
	room.Sub(room, new(big.Int).SetUint64(treasury.RentExemptLamports)).Sub(room, big.NewInt(payer.fee+rent))
	prepared, err := w.store.PrepareSignedSweep(ctx, lease, w.treasury, source, SweepRequest{
		Window: window, FeeLamports: payer.fee, RentLamports: rent, ProviderID: w.config.ProviderID, Room: room,
	})
	if err != nil {
		return w.unsigned(ctx, lease, err)
	}
	_, err = w.store.Broadcast(ctx, prepared, w.node.Send)
	return err
}

// Each due mint's opening rent as the planner priced it (only the treasury can empty that address), or why it waits.
func (w *SweepWorker) feePayer(ctx context.Context, treasury TreasuryBalance) (feePayer, error) {
	payer := feePayer{TreasuryBalance: treasury, fee: sweepSignatures * w.config.FeeLamports, rent: map[uuid.UUID]int64{}}
	due, err := w.store.dueSPLAssets(ctx, w.config.NetworkIDs, true)
	if err != nil {
		return feePayer{}, err
	}
	for _, asset := range due {
		mint, err := chainsolana.NormalizeAddress(asset.Mint)
		if err != nil {
			// Its claim parks it as unloadable.
			continue
		}
		rent, missing, err := w.node.DestinationAccountRent(ctx, w.treasury.Address(), mint)
		switch {
		case errors.Is(err, ErrDestinationAccountUnusable):
			applog.L().Warn("the Solana treasury's token account cannot receive a mint: its sweeps wait",
				"mint", mint, "error", err)
			payer.unusable = append(payer.unusable, asset.ChainAssetID)
		case err != nil:
			applog.L().Warn("the Solana treasury's token account was not read; that mint's sweeps wait",
				"mint", mint, "error", err)
			payer.unread = append(payer.unread, asset.ChainAssetID)
		case missing && rent > 0:
			payer.rent[asset.ChainAssetID] = rent
		}
	}
	return payer, nil
}

// A refused sweep would burn the treasury's fee; the answer never touches the treasury's own refusal record.
func (w *SweepWorker) dryRun(ctx context.Context, execution SweepExecution, plan SweepPlan) (bool, error) {
	lease := execution.Lease
	// Any blockhash: the node runs it under a fresh one.
	plan.Blockhash = solana.Hash{}.String()
	wire, err := UnsignedSweep(plan)
	if err != nil {
		return false, errors.Join(err, w.release(ctx, lease, "signing_failed"))
	}
	failure, err := w.node.Simulate(ctx, wire)
	if errors.Is(err, errNoDryRun) {
		applog.L().Warn("the Solana node will not run the dry run; the sweep goes to the send unchecked", "error", err)
		return true, nil
	}
	if err != nil {
		return false, errors.Join(fmt.Errorf("simulate the Solana sweep: %w", err),
			w.deferClaim(ctx, lease, "rpc_estimate_failed"))
	}
	// The transfer from the deposit follows the creation of the destination's token account in a token sweep.
	transfer := 0
	if plan.Mint != "" {
		transfer = 1
	}
	switch judgeDryRun(failure, transfer) {
	case dryRunPasses:
		return true, nil
	case dryRunNotNow:
		return false, errors.Join(fmt.Errorf("Solana simulateTransaction answered %v; the sweep waits", failure),
			w.store.lane.DeferUnsignedClaim(ctx, lease, outbound.NotNowRetryDelay, "rpc_estimate_failed"))
	case dryRunShortOfSOL:
		// The fee payer's lamports, never the deposit's: the treasury caused it, so the sweep waits, refunded.
		return false, w.store.lane.DeferUnsignedClaim(ctx, lease, outbound.NotNowRetryDelay, feePayerShortCode)
	case dryRunShortOfTokens:
		return false, w.store.FailUnsignedClaim(ctx, lease, sweepStaleCode,
			"the deposit wallet no longer holds what the sweep moves; the planner plans it again")
	}
	// Account 1 is the deposit wallet: what arrived there since the plan is too little to stay by itself.
	if execution.HeldPayment && shortOfRent(failure, 1) {
		return false, w.store.FailUnsignedClaim(ctx, lease, sweepStaleCode,
			"the deposit wallet would keep less than the rent-exempt minimum; the planner plans it again")
	}
	answer, _ := json.Marshal(failure)
	applog.L().Warn("the node refuses a sweep from its deposit wallet; it fails unsigned",
		"withdrawal_id", lease.WithdrawalID, "network_id", lease.BlockchainID, "answer", string(answer))
	if execution.HeldPayment {
		return false, w.store.FailUnsignedClaim(ctx, lease, treasurycustody.NodeRefusesTransfer,
			"the network's node would refuse the transfer to this address, so it was not signed and paid no fee")
	}
	return false, w.store.FailUnsignedClaim(ctx, lease, sourceRefusesCode,
		"the network's node would refuse this sweep from its deposit wallet, so it was not signed and paid no fee")
}

// A key deriving another address does so on every retry: its wallet's asset is set aside at once.
func (w *SweepWorker) setAside(ctx context.Context, execution SweepExecution) error {
	lease := execution.Lease
	applog.L().Error("a deposit wallet's key derives another address than the one recorded: its asset is set aside",
		"network_id", lease.BlockchainID, "deposit_wallet_id", execution.Key.WalletID, "asset_id", lease.ChainAssetID)
	if err := quarantine.SetAside(w.store.db.WithContext(ctx), quarantine.Item{
		Lane: quarantine.SweepItem, ID: execution.Key.WalletID, BlockchainID: lease.BlockchainID,
		ChainAssetID: &lease.ChainAssetID,
	}, depositKeyMismatchCode); err != nil {
		return err
	}
	return w.store.FailUnsignedClaim(ctx, lease, depositKeyMismatchCode,
		"the deposit wallet's key derives another address than the one recorded, so the sweep was not signed")
}

// A signing that committed nothing goes back, or ends, by why.
func (w *SweepWorker) unsigned(ctx context.Context, lease Lease, err error) error {
	switch {
	case outbound.IsInsufficientBalance(err):
		// A precondition, not a delivery: the ledger's native funds cannot hold the fee.
		return w.store.FailUnsignedClaim(ctx, lease, "insufficient_balance",
			"insufficient confirmed balance for the sweep's fee")
	case outbound.IsCheckpointUnavailable(err):
		return errors.Join(err, w.deferClaim(ctx, lease, outbound.CheckpointUnavailableCode))
	case outbound.IsSameSignedBytes(err):
		return w.deferClaim(ctx, lease, "blockhash_unavailable")
	case errors.Is(err, ErrFeePayerRoomTaken):
		// Another send took the fee payer's room since the gate, which names the wait next cycle.
		return w.deferClaim(ctx, lease, feePayerShortCode)
	}
	return errors.Join(err, w.release(ctx, lease, "signing_failed"))
}

func (w *SweepWorker) release(ctx context.Context, lease Lease, code string) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the sweep claim after %s: %w", code, err)
	}
	return nil
}

// Back-pressure: nothing was sent, so the claim goes back with its attempt refunded.
func (w *SweepWorker) deferClaim(ctx context.Context, lease Lease, code string) error {
	if err := w.store.lane.DeferUnsignedClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("defer the sweep claim after %s: %w", code, err)
	}
	return nil
}

// A sweep the fee payer can carry; the gate is the fee payer's, the kinds and refused tokens the core's.
func (s *Store) claimSweep(ctx context.Context, config WorkerConfig, payer feePayer) (*SweepExecution, error) {
	if s == nil || s.lane == nil {
		return nil, ErrInvalidStore
	}
	var execution SweepExecution
	if _, err := s.lane.Claim(ctx, config.Owner, config.NetworkIDs, config.LeaseDuration, outbound.ClaimOptions{
		Sweeps: true, ParkUnloadable: true,
		CandidateFilter: `
			          AND ` + payer.heldBackReason() + ` IS NULL`,
	}, func(tx *gorm.DB, lease Lease) error {
		loaded, err := loadSweepExecution(tx, lease)
		if err != nil {
			return err
		}
		execution = loaded
		return nil
	}); err != nil {
		return nil, err
	}
	return &execution, nil
}

// The deposit's key by its recorded path, and a sweep only to the bound treasury, or a held payment's to its address.
func loadSweepExecution(tx *gorm.DB, lease Lease) (SweepExecution, error) {
	var row struct {
		Shared         executionRow `gorm:"embedded"`
		Treasury       string       `gorm:"column:treasury"`
		SourceWalletID uuid.UUID    `gorm:"column:source_wallet_id"`
		DerivationPath *string      `gorm:"column:derivation_path"`
		MaxFee         string       `gorm:"column:max_fee"`
		HeldPayment    bool         `gorm:"column:held_payment"`
	}
	result := tx.Raw(executionColumns+`,
		       withdrawal.source_address, withdrawal.source_wallet_id,
		       withdrawal.max_fee_atomic::text AS max_fee, signer.main_address AS treasury,
		       withdrawal.payment_hold_id IS NOT NULL AS held_payment,
		       (SELECT key.derivation_path
		          FROM deposit_wallets AS deposit JOIN wallets AS key ON key.id = deposit.wallet_id
		         WHERE deposit.id = withdrawal.source_wallet_id AND deposit.blockchain_id = withdrawal.blockchain_id
		           AND deposit.status = 'active' AND deposit.address = withdrawal.source_address) AS derivation_path`+
		outbound.ExecutionSource(`
		   AND withdrawal.kind = 'sweep'`+solanaAssets),
		outbound.ExecutionArgs(lease)...).Scan(&row)
	if result.Error != nil {
		return SweepExecution{}, fmt.Errorf("load Solana sweep execution: %w", result.Error)
	}
	// Compared exactly: base58 is case significant.
	if result.RowsAffected != 1 || row.DerivationPath == nil ||
		row.Treasury != row.Shared.DestinationAddress && !row.HeldPayment {
		return SweepExecution{}, ErrNotAdmitted
	}
	maxFee, err := strconv.ParseInt(row.MaxFee, 10, 64)
	if err != nil || maxFee <= 0 {
		return SweepExecution{}, fmt.Errorf("%w: the sweep's fee ceiling %q is not a lamport amount",
			ErrNotAdmitted, row.MaxFee)
	}
	execution, err := row.Shared.execution(lease)
	if err != nil {
		return SweepExecution{}, err
	}
	return SweepExecution{
		Execution: execution, MaxFee: maxFee, Treasury: row.Treasury, HeldPayment: row.HeldPayment,
		Key: outbound.DepositKey{WalletID: row.SourceWalletID, DerivationPath: *row.DerivationPath,
			Address: execution.SourceAddress},
	}, nil
}

type SweepRequest struct {
	Window                    BlockhashWindow
	FeeLamports, RentLamports int64
	ProviderID                string
	// What every other send in flight may hold of the fee payer's lamports; checked under the native account lock.
	Room *big.Int
}

// Only fee and rent are held: the amount leaves the deposit, not the ledger. The treasury signs as fee payer.
func (s *Store) PrepareSignedSweep(
	ctx context.Context, lease Lease, treasury SweepSigner, source DepositSigner, request SweepRequest,
) (PreparedTransaction, error) {
	if s == nil || s.lane == nil || ctx == nil || treasury == nil || source.KeySigner == nil || request.Room == nil {
		return PreparedTransaction{}, ErrInvalidStore
	}
	if request.FeeLamports <= 0 || request.RentLamports < 0 {
		return PreparedTransaction{}, fmt.Errorf("%w: a positive fee and no negative rent are required", ErrInvalidStore)
	}
	window := request.Window
	if err := checkWindow(window); err != nil {
		return PreparedTransaction{}, err
	}
	var wire []byte
	prepared, err := s.lane.Prepare(ctx, lease, outbound.PrepareOptions{
		// One active hold per purpose (uq_withdrawal_reservations_active): release the prior attempt's first.
		ReleasePriorHoldsReason: "resigned_after_blockhash_expiry",
		ProviderID:              request.ProviderID,
		LedgerFee:               big.NewInt(request.FeeLamports + request.RentLamports),
	}, func(tx *gorm.DB, _ time.Time) (outbound.Signed, error) {
		execution, err := loadSweepExecution(tx, lease)
		if err != nil {
			return outbound.Signed{}, err
		}
		if treasury.Address() != execution.Treasury || source.Address() != execution.SourceAddress {
			return outbound.Signed{}, fmt.Errorf("%w: the keys hold %q and %q, the sweep leaves %q and %q pays its fee",
				ErrNotAdmitted, source.Address(), treasury.Address(), execution.SourceAddress, execution.Treasury)
		}
		if request.RentLamports > 0 && execution.Mint == "" {
			return outbound.Signed{}, fmt.Errorf("%w: a native Solana sweep opens no token account", ErrInvalidStore)
		}
		accounts, err := outbound.LockAccounts(tx, lease, execution.NativeChainAssetID)
		if err != nil {
			return outbound.Signed{}, err
		}
		if err := RequireFeePayerRoom(tx, lease.BlockchainID, request.Room); err != nil {
			return outbound.Signed{}, err
		}
		account, ok := accounts[execution.NativeChainAssetID]
		if !ok {
			return outbound.Signed{}, fmt.Errorf(
				"%w: ledger native fee account is unavailable", outbound.ErrInsufficientBalance)
		}
		signed, err := BuildSignedSweep(treasury, source, SweepPlan{
			Treasury: execution.Treasury, Source: execution.SourceAddress, Destination: execution.DestinationAddress,
			Amount: execution.AmountAtomic, Blockhash: window.Blockhash, LastValidBlockHeight: window.LastValidBlockHeight,
			Mint: execution.Mint, Decimals: uint8(execution.AssetDecimals), //nolint:gosec // G115: chain_assets holds 0..255
		})
		if err == nil {
			// The bytes persisted and sent, read back: the treasury pays, the deposit authorises, the window is pinned.
			_, err = VerifyPersistedSweep(PersistedSweepEvidence{
				WireBytes: signed.WireBytes(), TxHash: signed.TxHash(), SHA256: signed.SHA256(),
				FeePayer: execution.Treasury, Source: execution.SourceAddress,
				Blockhash: window.Blockhash, LastValidBlockHeight: window.LastValidBlockHeight,
			})
		}
		if err != nil {
			return outbound.Signed{}, fmt.Errorf("%w: %v", ErrSigningFailed, err)
		}
		fee, err := ledger.ExactAmountFromAtomic(big.NewInt(request.FeeLamports), uint32(execution.NativeDecimals)) //nolint:gosec // G115: chain_assets holds 0..255
		if err != nil || fee.IsZero() {
			return outbound.Signed{}, errors.New("invalid durable Solana sweep fee")
		}
		held := outbound.Signed{
			Wire: signed.WireBytes(), TxHash: signed.TxHash(), Identity: signed.ProtocolIdentity(),
			Fee: outbound.Hold{
				Purpose: "network_fee", AccountID: account, AssetID: execution.NativeChainAssetID, Amount: fee,
			},
			KeyReference: outbound.KeyReference(source, lease.BlockchainID),
		}
		if request.RentLamports > 0 {
			rent, err := ledger.ExactAmountFromAtomic(
				big.NewInt(request.RentLamports), uint32(execution.NativeDecimals)) //nolint:gosec // G115: chain_assets holds 0..255
			if err != nil || rent.IsZero() {
				return outbound.Signed{}, errors.New("invalid durable Solana account rent")
			}
			held.Extra = []outbound.Hold{{
				Purpose: "account_rent", AccountID: account, AssetID: execution.NativeChainAssetID, Amount: rent,
			}}
		}
		held.Columns = intentColumns(window, request.RentLamports)
		wire = signed.WireBytes()
		return held, nil
	})
	if err != nil {
		return PreparedTransaction{}, err
	}
	result := PreparedTransaction{
		Prepared:  prepared,
		Blockhash: window.Blockhash, LastValidBlockHeight: window.LastValidBlockHeight,
		FeeLamports: request.FeeLamports, RentLamports: request.RentLamports,
		encoded: base64.StdEncoding.EncodeToString(wire),
	}
	if len(prepared.ExtraReservationIDs) == 1 {
		rentReservationID := prepared.ExtraReservationIDs[0]
		result.RentReservationID = &rentReservationID
	}
	return result, nil
}

func (config TaskConfig) SweepWorkerConfig(networkID uuid.UUID) WorkerConfig {
	worker := config.WorkerConfig(networkID)
	worker.Owner = SweepOwner
	return worker
}

// Named apart from the treasury instance's, so both can run; recovery and settlement serve every kind of the network.
func (w *SweepWorker) Tasks(config TaskConfig) []tasks.Task {
	if w == nil {
		return nil
	}
	return outbound.Tasks(outbound.Loops{
		Chain:            "solana-sweep",
		BroadcastTimeout: LeaseDuration,
		PollInterval:     cmp.Or(config.PollInterval, pollInterval),
		ProcessNext:      w.ProcessNext, Recover: w.RecoverExpired, Settle: w.SettleNext,
	})
}

func (w *SweepWorker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	return w.store.recover(ctx, w.config)
}

func (w *SweepWorker) SettleNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	err := w.store.SettleNext(ctx, w.config.Owner)
	if errors.Is(err, ErrStillLive) {
		return nil
	}
	return err
}
