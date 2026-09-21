// Package tron normalizes Tron transaction observations into
// source-independent canonical events and signed exact ledger effects.
package tron

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	tronaddress "fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/chainhash"

	"github.com/google/uuid"
)

const (
	// TRC20TransferTopic is keccak256("Transfer(address,address,uint256)"),
	// identical to ERC-20's; only the address encoding differs.
	TRC20TransferTopic = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

	EventKindNativeTransfer = "tron_native_transfer"
	EventKindTRC20Transfer  = "tron_trc20_transfer"
	EventKindTransactionFee = "tron_transaction_fee"
	// EventKindNativeStake is spendable TRX moving into or out of the staking
	// system: one balance_delta on the owner, negative for a freeze and
	// positive for what the system hands back.
	EventKindNativeStake = "tron_native_stake"

	// ContractTypeTransfer is the only contract type that moves TRX through the
	// transaction's `value` field. It is NOT the only one that changes an
	// account's SPENDABLE TRX, and until 2026-09-14 this decoder read it as if it
	// were: the staking contracts below fell to the source's default arm (owner
	// and fee only), so a freeze paid with bandwidth -- fee zero -- produced no
	// effect at all, the tracked-address writer stored nothing, and the ledger's
	// native balance was SUM(transfers) - SUM(fees), which diverges from the
	// chain by exactly the staked amount.
	//
	// Measured on Nile: deposit address TZ7pVE321DbUtK9pqnSAoiahBm5NX5nFTL reported
	// 163.000000 TRX confirmed while the chain showed 0; the whole difference was
	// two FreezeBalanceV2Contract transactions of 159 + 4 TRX, both confirmed
	// SUCCESS. The sweep refused it, correctly, on headBalanceIsConsistent, which
	// is the only reason the wrong number did not become a wrong transfer.
	//
	// The staking contracts are now decoded (Observation.StakedSun/ReleasedSun ->
	// EventKindNativeStake): what each moves, and where the amount actually lives
	// on the wire, is documented on stakeAmountsOf in rpc_source.go. Delegate and
	// UnDelegateResource move already-staked TRX between resource pools and are
	// deliberately NOT stake movements: the owner's spendable balance is
	// unchanged and only the fee posts.
	//
	// The same class again, measured and closed the same day: TRX that moves
	// through a CONTRACT CALL. Two fields went unread --
	//
	//   TriggerSmartContract.call_value        TRX sent along with the call
	//   TransactionInfo.internal_transactions  TRX the callee sends on, or back
	//
	// -- so the source set ValueSun "0" on every call and the decoder refused a
	// positive value on ContractTypeTriggerSmart outright. Evidence, treasury
	// TEYN11aTrR9Vyuzzxra8fJbxotkGUFmq9o on Nile after the staking fix: fees
	// reconciled to the sun (zero per-transaction mismatches over 415),
	// transfers and stakes reconciled exactly, and the ledger sat 4547 SUN above
	// the chain -- the net of a 100 TRX call_value (tx de6562e663c3...,
	// contractRet SUCCESS, only its fee was recorded) and the callee's internal
	// transfers back, which Tronscan's address-scoped index cannot even
	// enumerate. Now call_value is a native transfer to the contract (the same
	// tron:<hash>:native:root event a TransferContract gets, gated on success),
	// and each TRX internal transaction is a native transfer keyed by its
	// position, tron:<hash>:native:internal:<index>, the way the EVM decoder
	// keys a trace. The two shipped TOGETHER on purpose: decoding call_value
	// alone records the outflow and not the refund, which is worse than neither.
	// Only a leg the TVM noted as a call, a create or a suicide is a transfer;
	// a delegate or stake note carries a value that never becomes spendable
	// (internalNoteMovesSpendableTRX in rpc_source.go -- the first acceptance
	// credited two 1 TRX delegation legs and sat exactly 2 TRX above the chain).
	ContractTypeTransfer      = "TransferContract"
	ContractTypeTriggerSmart  = "TriggerSmartContract"
	ContractTypeTransferAsset = "TransferAssetContract"

	// The staking contracts that move SPENDABLE TRX without a transfer. Stake
	// 1.0 (Freeze/Unfreeze/WithdrawBalance) still appears in history; Stake 2.0
	// is the V2 pair plus the withdraw-after-unlock and cancel-all operations.
	ContractTypeFreezeBalance          = "FreezeBalanceContract"
	ContractTypeUnfreezeBalance        = "UnfreezeBalanceContract"
	ContractTypeWithdrawBalance        = "WithdrawBalanceContract"
	ContractTypeFreezeBalanceV2        = "FreezeBalanceV2Contract"
	ContractTypeUnfreezeBalanceV2      = "UnfreezeBalanceV2Contract"
	ContractTypeWithdrawExpireUnfreeze = "WithdrawExpireUnfreezeContract"
	ContractTypeCancelAllUnfreezeV2    = "CancelAllUnfreezeV2Contract"

	// ZeroAddress is Tron's black-hole account (0x41 plus twenty zero bytes), a
	// real counterparty in burns and mints. It can never sign, so it is refused
	// only as a sender.
	ZeroAddress = "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"
)

var (
	ErrInvalidConfiguration = errors.New("invalid Tron decoder configuration")
	ErrInvalidObservation   = errors.New("invalid Tron observation")
)

// Asset identifies an allowlisted chain asset; TRX itself has 6 decimals.
type Asset struct {
	ChainAssetID uuid.UUID
	Decimals     uint8
}

// Observation is the source-neutral input for one included Tron transaction.
// Addresses may be base58check or hex. FeeSun is the total charged to the
// sender, bandwidth and energy summed by the adapter.
type Observation struct {
	TxHash           string
	BlockHash        string
	BlockNumber      uint64
	TransactionIndex uint64
	ContractType     string
	From             string
	To               *string
	ValueSun         string
	FeeSun           string
	// StakedSun is spendable TRX the owner moved INTO the staking system by
	// this transaction; ReleasedSun is spendable TRX the staking system handed
	// BACK. Unsigned, like ValueSun and FeeSun; the decoder applies the sign.
	// At most one is non-zero on any transaction.
	StakedSun   string
	ReleasedSun string
	Succeeded   bool
	Logs        []LogObservation
	// InternalTransfers are the TRX legs of the callee's internal transactions
	// on a contract call -- what the contract sent on, or back -- present only
	// on a successful TriggerSmartContract. The source surfaces TRX legs only
	// (tokenId "" on the wire; a TRC-10 id is a token, not TRX) and never a
	// rejected one.
	InternalTransfers []InternalTransfer
}

// InternalTransfer is one TRX leg below the root call. Index is the leg's
// position in the transaction info, kept sparse so the keys of surfaced legs
// do not shift when the source skips a token or a rejected leg beside them.
type InternalTransfer struct {
	Index    uint64
	From     string
	To       string
	ValueSun string
}

// LogObservation carries the fields required to identify a TRC-20 Transfer;
// LogIndex is the transaction-info-wide index.
type LogObservation struct {
	ContractAddress string
	Topics          []string
	Data            string
	LogIndex        uint64
}

// Decoder is immutable after construction and safe for concurrent use.
type Decoder struct {
	native Asset
	tokens map[string]Asset
}

// NewDecoder validates and snapshots the native asset and TRC-20 allowlist.
// Contract keys may be base58check or hex; they are stored base58check.
func NewDecoder(native Asset, tokenAllowlist map[string]Asset) (*Decoder, error) {
	if native.ChainAssetID == uuid.Nil {
		return nil, fmt.Errorf("%w: native chain asset ID is required", ErrInvalidConfiguration)
	}

	tokens := make(map[string]Asset, len(tokenAllowlist))
	assetContracts := map[uuid.UUID]string{native.ChainAssetID: "native"}
	for configuredContract, asset := range tokenAllowlist {
		contract, err := NormalizeAddress(configuredContract)
		if err != nil {
			return nil, fmt.Errorf("%w: token contract %q: %v",
				ErrInvalidConfiguration, configuredContract, err)
		}
		if asset.ChainAssetID == uuid.Nil {
			return nil, fmt.Errorf("%w: token %s chain asset ID is required",
				ErrInvalidConfiguration, contract)
		}
		if _, exists := tokens[contract]; exists {
			return nil, fmt.Errorf("%w: duplicate canonical token contract %s",
				ErrInvalidConfiguration, contract)
		}
		if other, exists := assetContracts[asset.ChainAssetID]; exists {
			return nil, fmt.Errorf("%w: chain asset %s is assigned to both %s and %s",
				ErrInvalidConfiguration, asset.ChainAssetID, other, contract)
		}
		tokens[contract] = asset
		assetContracts[asset.ChainAssetID] = contract
	}

	return &Decoder{native: native, tokens: tokens}, nil
}

// Decode validates an observation and emits deterministic events, ordered as
// native root transfer, TRC-20 transfers by log index, then fee. A failed
// transaction emits only its fee event: Tron charges for failed energy.
func (d *Decoder) Decode(observation Observation) (scan.DecodedTransaction, error) {
	if d == nil || d.native.ChainAssetID == uuid.Nil {
		return scan.DecodedTransaction{}, fmt.Errorf(
			"%w: decoder is not initialized", ErrInvalidConfiguration)
	}

	txHash, err := normalizeTransactionHash("transaction hash", observation.TxHash)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(err)
	}
	blockHash, err := normalizeBlockHash("block hash", observation.BlockHash)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(err)
	}
	if observation.BlockNumber > math.MaxInt64 {
		return scan.DecodedTransaction{}, observationError(
			errors.New("block number exceeds persistence range"))
	}
	if observation.TransactionIndex > math.MaxInt64 {
		return scan.DecodedTransaction{}, observationError(
			errors.New("transaction index exceeds persistence range"))
	}
	if strings.TrimSpace(observation.ContractType) == "" {
		return scan.DecodedTransaction{}, observationError(
			errors.New("contract type is required"))
	}

	from, err := NormalizeAddress(observation.From)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(
			fmt.Errorf("sender address: %w", err))
	}
	if from == ZeroAddress {
		return scan.DecodedTransaction{}, observationError(
			errors.New("sender address cannot be zero"))
	}
	var to *string
	if observation.To != nil {
		normalized, normalizeErr := NormalizeAddress(*observation.To)
		if normalizeErr != nil {
			return scan.DecodedTransaction{}, observationError(
				fmt.Errorf("recipient address: %w", normalizeErr))
		}
		to = &normalized
	}

	value, err := parseAtomic("transaction value", observation.ValueSun)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(err)
	}
	fee, err := parseAtomic("transaction fee", observation.FeeSun)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(err)
	}
	// A TransferContract's amount and a TriggerSmartContract's call_value are
	// the same thing to the ledger: TRX from the signer to the recipient, where
	// the recipient of a call is the contract. Every other type cannot carry one.
	if value.Sign() > 0 && observation.ContractType != ContractTypeTransfer &&
		observation.ContractType != ContractTypeTriggerSmart {
		return scan.DecodedTransaction{}, observationError(fmt.Errorf(
			"contract type %s cannot carry a native TRX value", observation.ContractType))
	}
	if observation.Succeeded && value.Sign() > 0 && to == nil {
		return scan.DecodedTransaction{}, observationError(
			errors.New("successful positive-value transaction has no recipient"))
	}

	staked, err := parseAtomic("staked amount", observation.StakedSun)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(err)
	}
	released, err := parseAtomic("released amount", observation.ReleasedSun)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(err)
	}
	if (staked.Sign() > 0 || released.Sign() > 0) && !isStakingContract(observation.ContractType) {
		return scan.DecodedTransaction{}, observationError(fmt.Errorf(
			"contract type %s cannot move TRX through the staking system", observation.ContractType))
	}
	if staked.Sign() > 0 && released.Sign() > 0 {
		return scan.DecodedTransaction{}, observationError(
			errors.New("a transaction stakes or releases TRX, never both"))
	}

	logs, err := d.validateAndOrderLogs(observation.Logs)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	if !observation.Succeeded && len(logs) != 0 {
		return scan.DecodedTransaction{}, observationError(
			errors.New("failed transaction contains event logs"))
	}

	decoded := scan.DecodedTransaction{
		TxHash:           txHash,
		BlockHash:        blockHash,
		BlockNumber:      observation.BlockNumber,
		TransactionIndex: observation.TransactionIndex,
		SenderAddress:    from,
		RecipientAddress: to,
		Succeeded:        observation.Succeeded,
		Events:           make([]scan.Event, 0, len(logs)+2),
	}

	if observation.Succeeded && value.Sign() > 0 {
		effects, effectErr := transferEffects(d.native, from, *to, value)
		if effectErr != nil {
			return scan.DecodedTransaction{}, observationError(
				fmt.Errorf("native value: %w", effectErr))
		}
		decoded.Events = append(decoded.Events, scan.Event{
			EventKey:  "tron:" + txHash + ":native:root",
			TxID:      txHash,
			EventKind: EventKindNativeTransfer,
			Effects:   effects,
		})
	}

	// Spendable TRX crossing into or out of the staking system. One-sided by
	// construction: the counterparty is the protocol, not an address, so there
	// is nothing to credit or debit on the other end. A failed freeze names the
	// amount the owner asked for and moves nothing, hence the Succeeded gate.
	if observation.Succeeded && (staked.Sign() > 0 || released.Sign() > 0) {
		effect, effectErr := stakeEffect(d.native, from, staked, released)
		if effectErr != nil {
			return scan.DecodedTransaction{}, observationError(
				fmt.Errorf("stake movement: %w", effectErr))
		}
		decoded.Events = append(decoded.Events, scan.Event{
			EventKey:  "tron:" + txHash + ":stake",
			TxID:      txHash,
			EventKind: EventKindNativeStake,
			Effects:   []scan.Effect{effect},
		})
	}

	internal, err := d.internalTransferEvents(txHash, observation)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	decoded.Events = append(decoded.Events, internal...)

	if observation.Succeeded {
		for _, log := range logs {
			event, ok, decodeErr := d.decodeTransferLog(txHash, log)
			if decodeErr != nil {
				return scan.DecodedTransaction{}, decodeErr
			}
			if ok {
				decoded.Events = append(decoded.Events, event)
			}
		}
	}

	// The fee is KNOWN for every included transaction, zero included: an
	// account with free or staked bandwidth pays nothing, and Tron is the one
	// family here where that is ordinary. It is recorded unconditionally,
	// because chain_transactions.fee NULL means "not known yet" to both
	// settlements (the withdrawal one selects `fee IS NOT NULL`, the sweep one
	// refuses an empty fee as a conflict), and a free payout that reached the
	// chain sat unsettled forever with its holds. Only the EFFECT is gated on
	// the sign: a zero balance_delta moves nothing.
	feeAmount, amountErr := ledger.ExactAmountFromAtomic(fee, uint32(d.native.Decimals))
	if amountErr != nil {
		return scan.DecodedTransaction{}, observationError(
			fmt.Errorf("transaction fee: %w", amountErr))
	}
	rawFee := fee.String()
	decoded.Fee = &feeAmount
	decoded.RawFee = &rawFee
	if fee.Sign() > 0 {
		decoded.Events = append(decoded.Events, scan.Event{
			EventKey:  "tron:" + txHash + ":fee",
			TxID:      txHash,
			EventKind: EventKindTransactionFee,
			Effects: []scan.Effect{{
				EffectKey:    "payer:" + from,
				EffectIndex:  0,
				ChainAssetID: d.native.ChainAssetID,
				Address:      from,
				Amount:       feeAmount.Neg(),
				RawAmount:    "-" + rawFee,
				Kind:         models.ChainEffectKindFee,
			}},
		})
	}

	return decoded, nil
}

type validatedLog struct {
	contract string
	topics   []string
	data     string
	logIndex uint64
}

func (d *Decoder) validateAndOrderLogs(logs []LogObservation) ([]validatedLog, error) {
	ordered := make([]validatedLog, 0, len(logs))
	seen := make(map[uint64]struct{}, len(logs))
	for _, log := range logs {
		contract, err := NormalizeAddress(log.ContractAddress)
		if err != nil {
			return nil, observationError(fmt.Errorf("log contract address: %w", err))
		}
		if _, duplicate := seen[log.LogIndex]; duplicate {
			return nil, observationError(fmt.Errorf("duplicate log index %d", log.LogIndex))
		}
		seen[log.LogIndex] = struct{}{}
		topics := make([]string, 0, len(log.Topics))
		for index, topic := range log.Topics {
			normalized, _, topicErr := normalizeFixedHex(
				fmt.Sprintf("log topic %d", index), topic, 32)
			if topicErr != nil {
				return nil, observationError(topicErr)
			}
			topics = append(topics, normalized)
		}
		if err := validateHexBytes("log data", log.Data); err != nil {
			return nil, observationError(err)
		}
		ordered = append(ordered, validatedLog{
			contract: contract, topics: topics,
			data: strings.ToLower(strings.TrimSpace(log.Data)), logIndex: log.LogIndex,
		})
	}
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].logIndex < ordered[j].logIndex
	})
	return ordered, nil
}

// decodeTransferLog reports (event, true, nil) for an allowlisted TRC-20
// Transfer and (_, false, nil) for anything else.
func (d *Decoder) decodeTransferLog(txHash string, log validatedLog) (scan.Event, bool, error) {
	asset, allowlisted := d.tokens[log.contract]
	if !allowlisted {
		return scan.Event{}, false, nil
	}
	if len(log.topics) != 3 || log.topics[0] != TRC20TransferTopic {
		return scan.Event{}, false, nil
	}
	from, err := AddressFromTopic(log.topics[1])
	if err != nil {
		return scan.Event{}, false, observationError(fmt.Errorf("log sender: %w", err))
	}
	to, err := AddressFromTopic(log.topics[2])
	if err != nil {
		return scan.Event{}, false, observationError(fmt.Errorf("log recipient: %w", err))
	}
	value, err := parseHexAtomic("log value", log.data)
	if err != nil {
		return scan.Event{}, false, observationError(err)
	}
	if value.Sign() == 0 || from == to {
		// A self-transfer moves nothing, and TRC-20 contracts log it all the same.
		return scan.Event{}, false, nil
	}
	effects, err := transferEffects(asset, from, to, value)
	if err != nil {
		return scan.Event{}, false, observationError(fmt.Errorf("token value: %w", err))
	}
	contract := log.contract
	logIndex := log.logIndex
	return scan.Event{
		EventKey:        fmt.Sprintf("tron:%s:log:%d", txHash, log.logIndex),
		TxID:            txHash,
		EventKind:       EventKindTRC20Transfer,
		ContractAddress: &contract,
		LogIndex:        &logIndex,
		Effects:         effects,
	}, true, nil
}

// internalTransferEvents turns the callee's TRX legs into native transfers, one
// event per leg keyed by its position -- the shape the EVM decoder gives a
// trace (evm:<hash>:native:trace:<path>), so the ledger reads the same either
// side of the chain boundary.
//
// Two deliberate divergences from a blind mirror of the EVM rules. A leg that
// moves nothing -- zero value, or a contract paying itself -- is skipped
// rather than refused: it changes no balance, and a decoder that fails the
// block on valid traffic freezes the chain, which this repository has met
// before. Everything that could put a wrong number in the ledger is still
// refused: a leg on a reverted call (rolled back on chain; the source must not
// surface it), a leg on a type that cannot make a call, a duplicate position,
// a zero-address sender, a signed value.
func (d *Decoder) internalTransferEvents(txHash string, observation Observation) ([]scan.Event, error) {
	if len(observation.InternalTransfers) == 0 {
		return nil, nil
	}
	if observation.ContractType != ContractTypeTriggerSmart {
		return nil, observationError(fmt.Errorf(
			"contract type %s cannot carry internal transfers", observation.ContractType))
	}
	if !observation.Succeeded {
		return nil, observationError(errors.New("reverted transaction contains internal transfers"))
	}
	events := make([]scan.Event, 0, len(observation.InternalTransfers))
	seen := make(map[uint64]struct{}, len(observation.InternalTransfers))
	for _, leg := range observation.InternalTransfers {
		if _, duplicate := seen[leg.Index]; duplicate {
			return nil, observationError(fmt.Errorf("duplicate internal transfer position %d", leg.Index))
		}
		seen[leg.Index] = struct{}{}
		from, err := NormalizeAddress(leg.From)
		if err != nil {
			return nil, observationError(fmt.Errorf("internal transfer %d sender: %w", leg.Index, err))
		}
		if from == ZeroAddress {
			return nil, observationError(fmt.Errorf("internal transfer %d sender cannot be zero", leg.Index))
		}
		to, err := NormalizeAddress(leg.To)
		if err != nil {
			return nil, observationError(fmt.Errorf("internal transfer %d recipient: %w", leg.Index, err))
		}
		value, err := parseAtomic(fmt.Sprintf("internal transfer %d value", leg.Index), leg.ValueSun)
		if err != nil {
			return nil, observationError(err)
		}
		if value.Sign() == 0 || from == to {
			continue
		}
		effects, err := transferEffects(d.native, from, to, value)
		if err != nil {
			return nil, observationError(fmt.Errorf("internal transfer %d: %w", leg.Index, err))
		}
		events = append(events, scan.Event{
			EventKey:  "tron:" + txHash + ":native:internal:" + strconv.FormatUint(leg.Index, 10),
			TxID:      txHash,
			EventKind: EventKindNativeTransfer,
			Effects:   effects,
		})
	}
	return events, nil
}

// isStakingContract reports whether a contract type may carry a stake movement
// at all; every other type carrying one is a source bug, not a transaction.
func isStakingContract(contractType string) bool {
	switch contractType {
	case ContractTypeFreezeBalance, ContractTypeUnfreezeBalance, ContractTypeWithdrawBalance,
		ContractTypeFreezeBalanceV2, ContractTypeUnfreezeBalanceV2,
		ContractTypeWithdrawExpireUnfreeze, ContractTypeCancelAllUnfreezeV2:
		return true
	}
	return false
}

// stakeEffect is the single balance delta a stake movement posts on the owner:
// negative for TRX that left spendable, positive for TRX handed back. Exactly
// one of the two is positive; the caller has already refused the other shapes.
func stakeEffect(asset Asset, owner string, staked, released *big.Int) (scan.Effect, error) {
	unsigned, sign := released, ""
	if staked.Sign() > 0 {
		unsigned, sign = staked, "-"
	}
	amount, err := ledger.ExactAmountFromAtomic(unsigned, uint32(asset.Decimals))
	if err != nil {
		return scan.Effect{}, err
	}
	if sign == "-" {
		amount = amount.Neg()
	}
	return scan.Effect{
		EffectKey:    "staker:" + owner,
		EffectIndex:  0,
		ChainAssetID: asset.ChainAssetID,
		Address:      owner,
		Amount:       amount,
		RawAmount:    sign + unsigned.String(),
		Kind:         models.ChainEffectKindBalanceDelta,
	}, nil
}

func transferEffects(asset Asset, from, to string, unsignedAtomic *big.Int) ([]scan.Effect, error) {
	if unsignedAtomic == nil || unsignedAtomic.Sign() <= 0 {
		return nil, errors.New("transfer value must be positive")
	}
	if from == to {
		return nil, errors.New("transfer sender and recipient must differ")
	}
	amount, err := ledger.ExactAmountFromAtomic(unsignedAtomic, uint32(asset.Decimals))
	if err != nil {
		return nil, err
	}
	raw := unsignedAtomic.String()
	return []scan.Effect{
		{
			EffectKey:    "from:" + from,
			EffectIndex:  0,
			ChainAssetID: asset.ChainAssetID,
			Address:      from,
			Amount:       amount.Neg(),
			RawAmount:    "-" + raw,
			Kind:         models.ChainEffectKindBalanceDelta,
		},
		{
			EffectKey:    "to:" + to,
			EffectIndex:  1,
			ChainAssetID: asset.ChainAssetID,
			Address:      to,
			Amount:       amount,
			RawAmount:    raw,
			Kind:         models.ChainEffectKindBalanceDelta,
		},
	}, nil
}

// NormalizeAddress converts any accepted Tron address encoding to base58check
// with checksum (TronAddress.String()), the form deposit wallets are stored
// in. The all-zero account normalizes to ZeroAddress like any other: a burn
// observed on chain must be read, and refusing it here would halt the chain.
func NormalizeAddress(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("address is required")
	}
	if !strings.HasPrefix(value, "0x") && !isHexString(value) {
		parsed, err := tronaddress.NewTronAddressFromBase58(value)
		if err != nil {
			return "", fmt.Errorf("invalid base58check address: %w", err)
		}
		return parsed.String(), nil
	}

	trimmed := strings.TrimPrefix(strings.ToLower(value), "0x")
	raw, err := hex.DecodeString(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid hex address: %w", err)
	}
	switch len(raw) {
	case 21:
		if raw[0] != 0x41 {
			return "", errors.New("21-byte address must start with the 0x41 mainnet prefix")
		}
	case 20:
		// TVM log topics carry bare 20-byte addresses.
		raw = append([]byte{0x41}, raw...)
	default:
		return "", fmt.Errorf("hex address must be 20 or 21 bytes, got %d", len(raw))
	}
	parsed, err := tronaddress.NewTronAddressFromBytes(raw)
	if err != nil {
		return "", err
	}
	return parsed.String(), nil
}

// AddressFromTopic reads the low 20 bytes of a 32-byte topic word.
func AddressFromTopic(topic string) (string, error) {
	raw, err := hex.DecodeString(strings.TrimPrefix(topic, "0x"))
	if err != nil || len(raw) != 32 {
		return "", errors.New("topic is not a 32-byte word")
	}
	if !allZero(raw[:12]) {
		return "", errors.New("topic is not a left-padded address")
	}
	return NormalizeAddress(hex.EncodeToString(raw[12:]))
}

func parseAtomic(field, value string) (*big.Int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		value = "0"
	}
	if strings.HasPrefix(value, "+") || strings.HasPrefix(value, "-") {
		return nil, fmt.Errorf("%s must be an unsigned integer", field)
	}
	if len(value) > 1 && strings.HasPrefix(value, "0") {
		return nil, fmt.Errorf("%s must not have leading zeros", field)
	}
	parsed, ok := new(big.Int).SetString(value, 10)
	if !ok {
		return nil, fmt.Errorf("%s is not a base-10 integer", field)
	}
	return parsed, nil
}

func parseHexAtomic(field, value string) (*big.Int, error) {
	trimmed := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "0x")
	if trimmed == "" {
		return big.NewInt(0), nil
	}
	if len(trimmed)%2 != 0 {
		return nil, fmt.Errorf("%s must contain whole bytes", field)
	}
	raw, err := hex.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%s is not hexadecimal", field)
	}
	if len(raw) > 32 {
		return nil, fmt.Errorf("%s exceeds one 32-byte word", field)
	}
	return new(big.Int).SetBytes(raw), nil
}

// normalizeTransactionHash and normalizeBlockHash spell a hash the way Tron
// itself does: bare lowercase hex, which is what the node returns, what
// Tronscan addresses a transaction by, and what an operator pastes into a
// ticket. pkg/chainhash owns that decision for every family, and the database
// CHECK is built from the same rule, so the writer and the constraint cannot
// disagree -- which is the way this went wrong before: a CHECK demanding bare
// hex against a trigger comparing an 0x-prefixed hash left a sweep exit
// permanently unreachable.
//
// Both accept an 0x prefix on the way in. Tron's own API does not send one, but
// a caller replaying older evidence might, and parsing liberally while emitting
// exactly is what keeps one transaction from being stored under two identities.
func normalizeTransactionHash(field, value string) (string, error) {
	normalized, err := chainhash.Transaction(chainhash.Tron, value)
	if err != nil {
		return "", fmt.Errorf("%s: %w", field, err)
	}
	return normalized, nil
}

func normalizeBlockHash(field, value string) (string, error) {
	normalized, err := chainhash.Block(chainhash.Tron, value)
	if err != nil {
		return "", fmt.Errorf("%s: %w", field, err)
	}
	return normalized, nil
}

func normalizeFixedHex(field, value string, byteLength int) (string, []byte, error) {
	trimmed := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "0x")
	raw, err := hex.DecodeString(trimmed)
	if err != nil || len(raw) != byteLength {
		return "", nil, fmt.Errorf("%s must be %d hexadecimal bytes", field, byteLength)
	}
	return "0x" + trimmed, raw, nil
}

func validateHexBytes(field, value string) error {
	trimmed := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "0x")
	if trimmed == "" {
		return nil
	}
	if _, err := hex.DecodeString(trimmed); err != nil {
		return fmt.Errorf("%s is not hexadecimal", field)
	}
	return nil
}

func isHexString(value string) bool {
	trimmed := strings.TrimPrefix(strings.ToLower(value), "0x")
	if trimmed == "" || len(trimmed)%2 != 0 {
		return false
	}
	_, err := hex.DecodeString(trimmed)
	return err == nil
}

func observationError(err error) error {
	return fmt.Errorf("%w: %v", ErrInvalidObservation, err)
}

func allZero(value []byte) bool {
	for _, singleByte := range value {
		if singleByte != 0 {
			return false
		}
	}
	return true
}
