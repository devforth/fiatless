// Package solana normalizes Solana transaction observations into
// source-independent canonical events and signed exact ledger effects.
//
// It reads meta.preBalances/postBalances rather than instructions: SOL moves
// from CPIs several levels deep, rent and account closures with no transfer
// instruction at all, so instruction parsing would see some movements and not
// others. A transaction therefore has a fee payer and per-account deltas, not a
// sender/recipient shape.
package solana

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strings"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	solanaaddress "fiatless/pkg/blockchains/solana/address"

	"github.com/btcsuite/btcd/address/v2/base58"
	"github.com/google/uuid"
)

const (
	EventKindNativeTransfer = "solana_native_transfer"
	EventKindSPLTransfer    = "solana_spl_transfer"
	EventKindTransactionFee = "solana_transaction_fee"

	// nativeDecimals is fixed by the protocol: 1 SOL is 10^9 lamports.
	nativeDecimals = 9

	// signatureBytes: a transaction signature is a 64-byte ed25519 signature,
	// not a hash, so its 0x-hex spelling is 128 characters wide.
	signatureBytes = 64
	// blockhashBytes is a Solana blockhash, which is a 32-byte SHA-256 digest.
	blockhashBytes = 32
)

var (
	ErrInvalidConfiguration = errors.New("invalid Solana decoder configuration")
	ErrInvalidObservation   = errors.New("invalid Solana observation")
)

// Asset identifies an allowlisted chain asset. Decimals must be 9 for the
// native asset; for an SPL mint it is checked against every observation.
type Asset struct {
	ChainAssetID uuid.UUID
	Decimals     uint8
}

// TokenBalance is one entry of meta.preTokenBalances / meta.postTokenBalances.
// The two lists are sparse and joined by (mint, AccountIndex). Owner is what
// the decoder credits; see splEvents.
type TokenBalance struct {
	AccountIndex uint16
	Mint         string
	Owner        *string
	// RawAmount is the unsigned base-10 atomic balance, as
	// uiTokenAmount.amount reports it.
	RawAmount string
	Decimals  uint8
}

// Observation is the source-neutral input for one included Solana transaction.
// AccountKeys must span the FULL index space the balance arrays use: static
// keys, then lookup-table addresses, writable then readonly. Indexing a v0
// transaction's balances with static keys alone attributes deltas to the
// wrong account, so Decode refuses arrays that disagree in length.
type Observation struct {
	Signature        string
	BlockHash        string
	Slot             uint64
	TransactionIndex uint64
	AccountKeys      []string
	PreBalances      []uint64
	PostBalances     []uint64
	// FeeLamports is meta.fee, charged to AccountKeys[0] and already inside its
	// balance delta.
	FeeLamports uint64
	// Succeeded is false when meta.err is non-null; a failed transaction still
	// paid its fee, so it is decoded.
	Succeeded         bool
	PreTokenBalances  []TokenBalance
	PostTokenBalances []TokenBalance
}

// Decoder is immutable after construction and safe for concurrent use.
type Decoder struct {
	native Asset
	tokens map[string]Asset
}

// NewDecoder validates and snapshots the native asset and the SPL mint
// allowlist. Mint keys are never case-folded: base58 is case-significant.
func NewDecoder(native Asset, mintAllowlist map[string]Asset) (*Decoder, error) {
	if native.ChainAssetID == uuid.Nil {
		return nil, fmt.Errorf("%w: native chain asset ID is required", ErrInvalidConfiguration)
	}
	if native.Decimals != nativeDecimals {
		return nil, fmt.Errorf("%w: native asset declares %d decimals, but SOL has %d",
			ErrInvalidConfiguration, native.Decimals, nativeDecimals)
	}

	tokens := make(map[string]Asset, len(mintAllowlist))
	assetMints := map[uuid.UUID]string{native.ChainAssetID: "native"}
	for configuredMint, asset := range mintAllowlist {
		mint, err := NormalizeAddress(configuredMint)
		if err != nil {
			return nil, fmt.Errorf("%w: mint %q: %v", ErrInvalidConfiguration, configuredMint, err)
		}
		if asset.ChainAssetID == uuid.Nil {
			return nil, fmt.Errorf("%w: mint %s chain asset ID is required",
				ErrInvalidConfiguration, mint)
		}
		if _, exists := tokens[mint]; exists {
			return nil, fmt.Errorf("%w: duplicate canonical mint %s", ErrInvalidConfiguration, mint)
		}
		if other, exists := assetMints[asset.ChainAssetID]; exists {
			return nil, fmt.Errorf("%w: chain asset %s is assigned to both %s and %s",
				ErrInvalidConfiguration, asset.ChainAssetID, other, mint)
		}
		tokens[mint] = asset
		assetMints[asset.ChainAssetID] = mint
	}
	return &Decoder{native: native, tokens: tokens}, nil
}

// Decode validates an observation and emits deterministic events, ordered as
// native balance deltas, SPL transfers by mint, then fee.
func (d *Decoder) Decode(observation Observation) (scan.DecodedTransaction, error) {
	if d == nil || d.native.ChainAssetID == uuid.Nil {
		return scan.DecodedTransaction{}, fmt.Errorf(
			"%w: decoder is not initialized", ErrInvalidConfiguration)
	}

	txHash, err := normalizeHash("transaction signature", observation.Signature, signatureBytes)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	blockHash, err := normalizeHash("block hash", observation.BlockHash, blockhashBytes)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	if observation.Slot > math.MaxInt64 {
		return scan.DecodedTransaction{}, observationError("slot exceeds persistence range")
	}
	if observation.TransactionIndex > math.MaxInt64 {
		return scan.DecodedTransaction{}, observationError(
			"transaction index exceeds persistence range")
	}

	accounts, err := d.accounts(observation)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}

	decoded := scan.DecodedTransaction{
		TxHash:           txHash,
		BlockHash:        blockHash,
		BlockNumber:      observation.Slot,
		TransactionIndex: observation.TransactionIndex,
		// The fee payer is message account 0.
		SenderAddress: accounts[0],
		// A Solana transaction names no recipient; a guess would land in a
		// column other code treats as authoritative.
		RecipientAddress: nil,
		Succeeded:        observation.Succeeded,
	}

	nativeEvent, ok, err := d.nativeEvent(txHash, accounts, observation)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	if ok {
		decoded.Events = append(decoded.Events, nativeEvent)
	}

	splEvents, err := d.splEvents(txHash, accounts, observation)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	decoded.Events = append(decoded.Events, splEvents...)

	if observation.FeeLamports > 0 {
		fee := new(big.Int).SetUint64(observation.FeeLamports)
		feeAmount, amountErr := ledger.ExactAmountFromAtomic(fee, nativeDecimals)
		if amountErr != nil {
			return scan.DecodedTransaction{}, observationError(
				fmt.Sprintf("transaction fee: %v", amountErr))
		}
		rawFee := fee.String()
		decoded.Fee = &feeAmount
		decoded.RawFee = &rawFee
		decoded.Events = append(decoded.Events, scan.Event{
			EventKey:  "solana:" + txHash + ":fee",
			TxID:      txHash,
			EventKind: EventKindTransactionFee,
			Effects: []scan.Effect{{
				EffectKey:    "payer:" + accounts[0],
				EffectIndex:  0,
				ChainAssetID: d.native.ChainAssetID,
				Address:      accounts[0],
				Amount:       feeAmount.Neg(),
				RawAmount:    "-" + rawFee,
				Kind:         models.ChainEffectKindFee,
			}},
		})
	}

	return decoded, nil
}

// accounts validates the three parallel arrays and returns the canonical
// address of every account slot.
func (d *Decoder) accounts(observation Observation) ([]string, error) {
	keyCount := len(observation.AccountKeys)
	if keyCount == 0 {
		return nil, observationError("transaction has no account keys")
	}
	if len(observation.PreBalances) != keyCount || len(observation.PostBalances) != keyCount {
		return nil, observationError(fmt.Sprintf(
			"balance arrays (%d pre, %d post) do not span the %d account keys",
			len(observation.PreBalances), len(observation.PostBalances), keyCount))
	}
	accounts := make([]string, 0, keyCount)
	for index, key := range observation.AccountKeys {
		address, err := NormalizeAddress(key)
		if err != nil {
			return nil, observationError(fmt.Sprintf("account key %d: %v", index, err))
		}
		accounts = append(accounts, address)
	}
	return accounts, nil
}

// nativeEvent emits one balance-delta effect per account whose lamports moved
// for a reason other than the fee. The fee is subtracted out of account 0's
// delta and re-emitted as a fee effect, so the sum of an address's effects is
// its true on-chain balance change.
func (d *Decoder) nativeEvent(
	txHash string, accounts []string, observation Observation,
) (scan.Event, bool, error) {
	effects := make([]scan.Effect, 0, len(accounts))
	for index := range accounts {
		delta := new(big.Int).Sub(
			new(big.Int).SetUint64(observation.PostBalances[index]),
			new(big.Int).SetUint64(observation.PreBalances[index]),
		)
		if index == 0 {
			delta.Add(delta, new(big.Int).SetUint64(observation.FeeLamports))
		}
		// A failed transaction is not special-cased: Solana rolls back everything
		// but the fee, so the arithmetic already yields no residual.
		if delta.Sign() == 0 {
			continue
		}
		amount, err := ledger.ExactAmountFromAtomic(delta, nativeDecimals)
		if err != nil {
			return scan.Event{}, false, observationError(
				fmt.Sprintf("account %d lamport delta: %v", index, err))
		}
		effects = append(effects, scan.Effect{
			// Keyed by account index, which cannot collide even if a source
			// presents one address in two slots.
			EffectKey:    fmt.Sprintf("acct:%d", index),
			EffectIndex:  len(effects),
			ChainAssetID: d.native.ChainAssetID,
			Address:      accounts[index],
			Amount:       amount,
			RawAmount:    delta.String(),
			Kind:         models.ChainEffectKindBalanceDelta,
		})
	}
	if len(effects) == 0 {
		return scan.Event{}, false, nil
	}
	return scan.Event{
		EventKey:  "solana:" + txHash + ":lamports",
		TxID:      txHash,
		EventKind: EventKindNativeTransfer,
		Effects:   effects,
	}, true, nil
}

// tokenDelta is one account slot's movement in a single mint.
type tokenDelta struct {
	accountIndex uint16
	owner        string
	delta        *big.Int
}

// splEvents emits one event per allowlisted mint that moved, holding one
// balance-delta effect per token account. The effect Address is the token
// account's OWNER: a deposit wallet's pubkey never equals its associated token
// account, so crediting the account would make every SPL deposit invisible.
func (d *Decoder) splEvents(
	txHash string, accounts []string, observation Observation,
) ([]scan.Event, error) {
	if len(d.tokens) == 0 ||
		(len(observation.PreTokenBalances) == 0 && len(observation.PostTokenBalances) == 0) {
		return nil, nil
	}

	pre, err := indexTokenBalances(observation.PreTokenBalances)
	if err != nil {
		return nil, err
	}
	post, err := indexTokenBalances(observation.PostTokenBalances)
	if err != nil {
		return nil, err
	}

	slots := make(map[balanceKey]struct{}, len(pre)+len(post))
	for slot := range pre {
		slots[slot] = struct{}{}
	}
	for slot := range post {
		slots[slot] = struct{}{}
	}

	byMint := make(map[string][]tokenDelta, len(slots))
	for slot := range slots {
		asset, allowlisted := d.tokens[slot.mint]
		if !allowlisted {
			continue
		}
		before, hasBefore := pre[slot]
		after, hasAfter := post[slot]

		beforeAmount, err := tokenAmount(slot, before, hasBefore, asset)
		if err != nil {
			return nil, err
		}
		afterAmount, err := tokenAmount(slot, after, hasAfter, asset)
		if err != nil {
			return nil, err
		}
		delta := new(big.Int).Sub(afterAmount, beforeAmount)
		if delta.Sign() == 0 {
			continue
		}

		if int(slot.accountIndex) >= len(accounts) {
			return nil, observationError(fmt.Sprintf(
				"mint %s token balance names account %d but the transaction has %d accounts",
				slot.mint, slot.accountIndex, len(accounts)))
		}
		owner := after.Owner
		if owner == nil {
			owner = before.Owner
		}
		if owner == nil {
			// Old ledger data omits owner; without it the credit has nobody.
			return nil, observationError(fmt.Sprintf(
				"mint %s moved in account %d with no recorded owner",
				slot.mint, slot.accountIndex))
		}
		ownerAddress, err := NormalizeAddress(*owner)
		if err != nil {
			return nil, observationError(fmt.Sprintf(
				"mint %s token account %d owner: %v", slot.mint, slot.accountIndex, err))
		}
		byMint[slot.mint] = append(byMint[slot.mint], tokenDelta{
			accountIndex: slot.accountIndex, owner: ownerAddress, delta: delta,
		})
	}

	mints := make([]string, 0, len(byMint))
	for mint := range byMint {
		mints = append(mints, mint)
	}
	sort.Strings(mints)

	events := make([]scan.Event, 0, len(mints))
	for _, mint := range mints {
		asset := d.tokens[mint]
		deltas := byMint[mint]
		sort.Slice(deltas, func(i, j int) bool {
			return deltas[i].accountIndex < deltas[j].accountIndex
		})
		effects := make([]scan.Effect, 0, len(deltas))
		for _, moved := range deltas {
			amount, err := ledger.ExactAmountFromAtomic(moved.delta, uint32(asset.Decimals))
			if err != nil {
				return nil, observationError(fmt.Sprintf(
					"mint %s account %d delta: %v", mint, moved.accountIndex, err))
			}
			effects = append(effects, scan.Effect{
				EffectKey:    fmt.Sprintf("acct:%d", moved.accountIndex),
				EffectIndex:  len(effects),
				ChainAssetID: asset.ChainAssetID,
				Address:      moved.owner,
				Amount:       amount,
				RawAmount:    moved.delta.String(),
				Kind:         models.ChainEffectKindBalanceDelta,
			})
		}
		contract := mint
		events = append(events, scan.Event{
			// The mint is the contract identity of an SPL asset.
			EventKey:        "solana:" + txHash + ":spl:" + mint,
			TxID:            txHash,
			EventKind:       EventKindSPLTransfer,
			ContractAddress: &contract,
			Effects:         effects,
		})
	}
	return events, nil
}

type balanceKey struct {
	mint         string
	accountIndex uint16
}

// indexTokenBalances keys one side of the token-balance lists by (mint,
// account); a duplicate pair would make the delta ambiguous.
func indexTokenBalances(balances []TokenBalance) (map[balanceKey]TokenBalance, error) {
	indexed := make(map[balanceKey]TokenBalance, len(balances))
	for _, balance := range balances {
		mint, err := NormalizeAddress(balance.Mint)
		if err != nil {
			return nil, observationError(fmt.Sprintf(
				"token balance for account %d has an invalid mint: %v", balance.AccountIndex, err))
		}
		key := balanceKey{mint: mint, accountIndex: balance.AccountIndex}
		if _, duplicate := indexed[key]; duplicate {
			return nil, observationError(fmt.Sprintf(
				"mint %s is reported twice for account %d", mint, balance.AccountIndex))
		}
		balance.Mint = mint
		indexed[key] = balance
	}
	return indexed, nil
}

// tokenAmount reads one side of a token balance. An absent entry is a genuine
// zero — the token account did not exist yet, or no longer does.
func tokenAmount(
	slot balanceKey, balance TokenBalance, present bool, asset Asset,
) (*big.Int, error) {
	if !present {
		return big.NewInt(0), nil
	}
	// If the node and the allowlist disagree on scale, one of them describes a
	// different asset.
	if balance.Decimals != asset.Decimals {
		return nil, observationError(fmt.Sprintf(
			"mint %s reports %d decimals but the allowlist declares %d",
			slot.mint, balance.Decimals, asset.Decimals))
	}
	return parseAtomic(
		fmt.Sprintf("mint %s account %d balance", slot.mint, slot.accountIndex), balance.RawAmount)
}

// NormalizeAddress validates a Solana address and returns its canonical base58
// spelling without folding case: base58 is case-significant, and a lowered
// address silently matches nothing.
func NormalizeAddress(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", errors.New("address is required")
	}
	parsed, err := solanaaddress.NewSolanaAddressFromBase58(trimmed)
	if err != nil {
		return "", err
	}
	// The all-zero key is the System Program ("11111111111111111111111111111111")
	// and appears in every SOL transfer; rejecting it would halt ingestion on
	// the first native transfer.
	return parsed.String(), nil
}

// normalizeHash puts a base58 or 0x-hex Solana identifier into the 0x-hex
// spelling every hash in this database uses. The spellings cannot collide:
// base58 of 32 or 64 bytes is shorter than the 64 or 128 hex characters.
func normalizeHash(label, value string, byteLength int) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", observationError(label + " is empty")
	}
	raw, err := decodeHash(trimmed, byteLength)
	if err != nil {
		return "", observationError(fmt.Sprintf("%s: %v", label, err))
	}
	if allZero(raw) {
		return "", observationError(label + " is the zero value")
	}
	return "0x" + hex.EncodeToString(raw), nil
}

func decodeHash(value string, byteLength int) ([]byte, error) {
	candidate := strings.TrimPrefix(value, "0x")
	if len(candidate) == byteLength*2 {
		if raw, err := hex.DecodeString(strings.ToLower(candidate)); err == nil {
			return raw, nil
		}
	}
	if strings.HasPrefix(value, "0x") {
		return nil, fmt.Errorf("0x-prefixed value is not %d hexadecimal bytes", byteLength)
	}
	// btcd's Decode reports an out-of-alphabet string as an empty result.
	raw := base58.Decode(value)
	if len(raw) == 0 {
		return nil, fmt.Errorf("value is neither %d-byte hex nor base58", byteLength)
	}
	if len(raw) != byteLength {
		return nil, fmt.Errorf("base58 value decodes to %d bytes, want %d", len(raw), byteLength)
	}
	return raw, nil
}

func parseAtomic(field, value string) (*big.Int, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		// Not zero: a balance without a value would hide a real movement.
		return nil, observationError(field + " is empty")
	}
	if strings.HasPrefix(trimmed, "+") || strings.HasPrefix(trimmed, "-") {
		return nil, observationError(field + " must be an unsigned integer")
	}
	if len(trimmed) > 1 && strings.HasPrefix(trimmed, "0") {
		return nil, observationError(field + " must not have leading zeros")
	}
	parsed, ok := new(big.Int).SetString(trimmed, 10)
	if !ok {
		return nil, observationError(field + " is not a base-10 integer")
	}
	return parsed, nil
}

func observationError(message string) error {
	return fmt.Errorf("%w: %s", ErrInvalidObservation, message)
}

func allZero(value []byte) bool {
	for _, singleByte := range value {
		if singleByte != 0 {
			return false
		}
	}
	return true
}

// NormalizeSignature puts a base58 or hex Solana transaction signature into the
// 0x-hex spelling. The outbound lane uses it too, so settlement joins against
// exactly what ingestion wrote.
func NormalizeSignature(value string) (string, error) {
	return normalizeHash("transaction signature", value, signatureBytes)
}
