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

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
)

const (
	// keccak256("Transfer(address,address,uint256)"), as ERC-20; only the address encoding differs.
	TRC20TransferTopic = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

	EventKindNativeTransfer = "tron_native_transfer"
	EventKindTRC20Transfer  = "tron_trc20_transfer"
	EventKindTransactionFee = "tron_transaction_fee"
	// Spendable TRX into or out of staking: one owner delta, negative to freeze, positive on release.
	EventKindNativeStake = "tron_native_stake"

	// TransferContract is not the only way spendable TRX moves: staking contracts and a call's
	// call_value plus internal legs do too. Decode those two together, or refunds are lost.
	ContractTypeTransfer      = "TransferContract"
	ContractTypeTriggerSmart  = "TriggerSmartContract"
	ContractTypeCreateSmart   = "CreateSmartContract"
	ContractTypeTransferAsset = "TransferAssetContract"

	// Staking contracts that move spendable TRX; Stake 1.0 types still appear in history.
	ContractTypeFreezeBalance          = "FreezeBalanceContract"
	ContractTypeUnfreezeBalance        = "UnfreezeBalanceContract"
	ContractTypeWithdrawBalance        = "WithdrawBalanceContract"
	ContractTypeFreezeBalanceV2        = "FreezeBalanceV2Contract"
	ContractTypeUnfreezeBalanceV2      = "UnfreezeBalanceV2Contract"
	ContractTypeWithdrawExpireUnfreeze = "WithdrawExpireUnfreezeContract"
	ContractTypeCancelAllUnfreezeV2    = "CancelAllUnfreezeV2Contract"

	// The black-hole account: a real counterparty in burns and mints, refused only as a sender.
	ZeroAddress = "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"
)

var (
	ErrInvalidConfiguration = errors.New("invalid Tron decoder configuration")
	ErrInvalidObservation   = errors.New("invalid Tron observation")
)

type Asset struct {
	ChainAssetID uuid.UUID
	Decimals     uint8
}

// Addresses may be base58check or hex; FeeSun is bandwidth plus energy, summed by the adapter.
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
	// Unsigned (the decoder applies the sign); at most one is non-zero.
	StakedSun   string
	ReleasedSun string
	Succeeded   bool
	Logs        []LogObservation
	// TRX legs only (a TRC-10 tokenId is a token), never rejected ones; only on a successful call.
	InternalTransfers []InternalTransfer
}

// Index stays sparse so keys do not shift when the source skips a token or rejected leg.
type InternalTransfer struct {
	Index    uint64
	From     string
	To       string
	ValueSun string
}

// LogIndex is the transaction-info-wide index.
type LogObservation struct {
	ContractAddress string
	Topics          []string
	Data            string
	LogIndex        uint64
}

type Decoder struct {
	native Asset
	tokens map[string]Asset
}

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

// A failed transaction emits only its fee event: Tron charges for failed energy.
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
	// call_value is a transfer to the contract, like a TransferContract amount; no other type has one.
	if value.Sign() > 0 && observation.ContractType != ContractTypeTransfer && !isTVMCall(observation.ContractType) {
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

	// One-sided (the counterparty is the protocol); a failed freeze names an amount but moves nothing.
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

	// Record the fee even when zero: NULL means "not known yet" to both settlements, and a free
	// payout would sit unsettled with its holds. Only the effect is skipped for zero.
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

// A leg that moves nothing (zero, or a contract paying itself) is skipped, not refused: failing
// on valid traffic freezes the chain. Anything that could misstate the ledger is still refused.
func (d *Decoder) internalTransferEvents(txHash string, observation Observation) ([]scan.Event, error) {
	if len(observation.InternalTransfers) == 0 {
		return nil, nil
	}
	if !isTVMCall(observation.ContractType) {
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

// The two types java-tron runs in the VM; a constructor pays like any called code.
func isTVMCall(contractType string) bool {
	return contractType == ContractTypeTriggerSmart || contractType == ContractTypeCreateSmart
}

func isStakingContract(contractType string) bool {
	switch contractType {
	case ContractTypeFreezeBalance, ContractTypeUnfreezeBalance, ContractTypeWithdrawBalance,
		ContractTypeFreezeBalanceV2, ContractTypeUnfreezeBalanceV2,
		ContractTypeWithdrawExpireUnfreeze, ContractTypeCancelAllUnfreezeV2:
		return true
	}
	return false
}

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

// Base58check, as wallets are stored; the zero account too, since refusing a burn halts the chain.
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

// Tron hashes are stored bare lowercase hex (internal/chainhash, as the DB CHECK); 0x input is accepted.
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
