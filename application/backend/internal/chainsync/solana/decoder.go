// Package solana normalizes Solana transaction observations into
// source-independent canonical events and signed exact ledger effects. Like the
// EVM and Tron packages it contains no RPC or persistence concerns: a node
// adapter and a historical adapter must produce the same observation and
// therefore converge on the same canonical keys.
//
// # Why this decoder reads balances rather than instructions
//
// Every other account-model decoder here describes a transfer it found in the
// transaction body: a TransferContract, an ERC-20 log. Solana has no such
// single place to look. SOL moves whenever any program invokes the system
// program, from an instruction, from an inner instruction, from a CPI several
// levels deep — and rent, rent refunds and account closures move it with no
// transfer instruction at all. Parsing instructions would therefore see some
// movements and not others, which is the silent kind of wrong.
//
// meta.preBalances / meta.postBalances are the runtime's own record of what
// every account was worth before and after. Their difference is the complete
// truth about lamport movement, so that is what this file decodes. The cost is
// that a Solana transaction has no "sender -> recipient" shape: it has a fee
// payer and a set of per-account deltas, which is what the effects below carry.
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

	"github.com/google/uuid"
	"github.com/mr-tron/base58"
)

const (
	EventKindNativeTransfer = "solana_native_transfer"
	EventKindSPLTransfer    = "solana_spl_transfer"
	EventKindTransactionFee = "solana_transaction_fee"

	// nativeDecimals is fixed by the protocol: 1 SOL is 10^9 lamports. It is a
	// constant rather than configuration because a network that disagreed would
	// not be Solana, and a misconfigured 6 would credit every deposit 1000x.
	nativeDecimals = 9

	// signatureBytes is a Solana transaction signature: an ed25519 signature, not
	// a hash. It is 64 bytes, so its canonical 0x-hex spelling is 128 characters
	// wide — twice every other chain in this database. That is a property of the
	// chain, not a mistake in the normalization below.
	signatureBytes = 64
	// blockhashBytes is a Solana blockhash, which is a 32-byte SHA-256 digest.
	blockhashBytes = 32
)

var (
	ErrInvalidConfiguration = errors.New("invalid Solana decoder configuration")
	ErrInvalidObservation   = errors.New("invalid Solana observation")
)

// Asset identifies an allowlisted chain asset. Decimals is the display scale
// used to convert Solana's atomic integers into ExactAmount values. For the
// native asset it must be the protocol's 9; for an SPL mint it is whatever that
// mint declares, and it is checked against every observation.
type Asset struct {
	ChainAssetID uuid.UUID
	Decimals     uint8
}

// TokenBalance is one entry of meta.preTokenBalances / meta.postTokenBalances.
//
// The two lists are SPARSE and not index-aligned with each other: a token
// account created by the transaction appears only in the post list, one closed
// by it only in the pre list. AccountIndex is what joins them.
//
// Owner is the wallet that controls the token account, and it is what this
// decoder credits — see the comment on splEvents for why crediting the token
// account instead would make every SPL deposit invisible.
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
//
// AccountKeys must span the FULL account index space the balance arrays are
// indexed by: the message's static keys followed by the address-lookup-table
// addresses, writable then readonly. A v0 transaction's balance arrays are
// longer than its static key list, and indexing them with static keys alone
// attributes deltas to the wrong account — a real bug that exists in this
// repository's legacy Solana block scanner today. Decode refuses any
// observation whose three arrays disagree in length rather than trusting a
// prefix of them.
//
// Signature and BlockHash may be supplied base58 (as every Solana RPC reports
// them) or already-0x-prefixed hex; both normalize to 0x-hex.
type Observation struct {
	Signature        string
	BlockHash        string
	Slot             uint64
	TransactionIndex uint64
	AccountKeys      []string
	PreBalances      []uint64
	PostBalances     []uint64
	// FeeLamports is meta.fee. It is charged to AccountKeys[0] and is ALREADY
	// included in that account's balance delta.
	FeeLamports uint64
	// Succeeded is false when meta.err is non-null. A failed Solana transaction
	// still paid its fee, so it is decoded, not discarded.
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
// allowlist. Mint keys are base58 and are stored exactly as decoded — never
// case-folded, because base58 is case-significant and a folded key matches no
// real mint at all.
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
//
// Every path returns a complete DecodedTransaction or an error: there is no arm
// that returns a transaction with some effects quietly dropped, because a
// dropped effect is money this system never learns about.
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
		// The fee payer is message account 0 and is the transaction's only
		// unambiguous party.
		SenderAddress: accounts[0],
		// DELIBERATELY nil. A Solana transaction touches a set of accounts and
		// names no recipient; picking the largest credit would put a guess in a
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
//
// Strict equality of the three lengths is the guard that makes a v0 transaction
// safe to decode. A shorter key list would silently drop the deltas of every
// lookup-table account; a longer one would mean the source assembled an index
// space the node never used.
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
// for a reason other than the fee.
//
// The fee is subtracted out of account 0's delta and re-emitted as its own
// fee-kind effect. Both are needed and neither may be double counted: the sum
// of every effect this decoder emits for an address is that address's true
// on-chain balance change, which is the convention the account-model decoders
// already follow and which downstream balance reconstruction depends on.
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
		// A failed transaction is NOT special-cased to zero here. Solana rolls
		// back everything but the fee, so the arithmetic already yields no
		// residual; asserting that instead would halt ingestion on a chain
		// behaviour this code cannot prove is impossible, and would lose the fee
		// record with it.
		if delta.Sign() == 0 {
			continue
		}
		amount, err := ledger.ExactAmountFromAtomic(delta, nativeDecimals)
		if err != nil {
			return scan.Event{}, false, observationError(
				fmt.Sprintf("account %d lamport delta: %v", index, err))
		}
		effects = append(effects, scan.Effect{
			// Keyed by account index, not address: the index is unique within the
			// transaction by construction, so this key cannot collide even if a
			// source ever presents one address in two slots.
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
// balance-delta effect per token account.
//
// The effect Address is the token account's OWNER, not the token account. A
// deposit wallet on this system is an ed25519 pubkey; its USDC arrives in an
// associated token account whose address that wallet's pubkey never equals.
// Crediting the token account would produce effects no deposit predicate can
// ever match — the deposits would simply never be seen.
//
// An unallowlisted mint is ignored, exactly as the Tron decoder ignores an
// unallowlisted contract: the allowlist is what makes an asset canonical.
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
			// Old ledger data omits owner. Without it the credit cannot be
			// attributed to anybody, and posting it to the token account would be
			// posting it to an address no wallet equals.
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
			// The mint is the contract identity of an SPL asset. The token program
			// that owns it is part of the asset key, not of this event: two mints
			// under one program are two different assets.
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
// account). Two entries for the same pair would make the delta ambiguous, and
// an ambiguous delta silently picks one of two different amounts of money.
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
	// A mint's scale is what converts an integer into money. If the node and the
	// allowlist disagree, one of them is describing a different asset, and using
	// either would be off by a power of ten.
	if balance.Decimals != asset.Decimals {
		return nil, observationError(fmt.Sprintf(
			"mint %s reports %d decimals but the allowlist declares %d",
			slot.mint, balance.Decimals, asset.Decimals))
	}
	return parseAtomic(
		fmt.Sprintf("mint %s account %d balance", slot.mint, slot.accountIndex), balance.RawAmount)
}

// NormalizeAddress validates a Solana address and returns its canonical base58
// spelling.
//
// It deliberately does NOT fold case. base58 is case-significant: lowering an
// address produces a string no valid address equals, so every predicate over it
// silently matches nothing. Deposit wallets are stored with exactly this
// encoder, so a decoded deposit and its wallet compare equal byte for byte.
func NormalizeAddress(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", errors.New("address is required")
	}
	parsed, err := solanaaddress.NewSolanaAddressFromBase58(trimmed)
	if err != nil {
		return "", err
	}
	// THE ALL-ZERO KEY IS NOT INVALID — it is the System Program
	// ("11111111111111111111111111111111"), and it appears as an account key in
	// every single SOL transfer.
	//
	// Rejecting it here made accounts() fail on every transfer, and a decode
	// failure stops the scanner without advancing its cursor: Solana ingestion
	// would have halted on its first native transfer and stayed halted. It
	// needs no special handling as a balance holder either — a program's
	// lamport delta in a transfer is zero, and zero deltas already emit no
	// effect.
	return parsed.String(), nil
}

// normalizeHash puts a Solana identifier into this deployment's single 0x-hex
// spelling.
//
// Solana's RPC reports signatures and blockhashes in base58; every hash in this
// database is 0x-prefixed lowercase hex. Storing base58 here would give one
// transaction two identities, and a row written base58 could never join the
// ones written hex. Both spellings are accepted on the way in and exactly one
// comes out — the lengths cannot collide, since base58 of 32 bytes is at most
// 44 characters and of 64 bytes at most 88, both far short of the 64 and 128
// hex characters those byte counts require.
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
	raw, err := base58.Decode(value)
	if err != nil {
		return nil, fmt.Errorf("value is neither %d-byte hex nor base58: %v", byteLength, err)
	}
	if len(raw) != byteLength {
		return nil, fmt.Errorf("base58 value decodes to %d bytes, want %d", len(raw), byteLength)
	}
	return raw, nil
}

func parseAtomic(field, value string) (*big.Int, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		// Not treated as zero: an empty amount means the node reported a token
		// balance without a value, and reading that as "nothing moved" would hide
		// a real movement of an allowlisted asset.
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

// NormalizeSignature puts a Solana transaction signature into this deployment's
// single 0x-hex spelling, accepting either base58 or hex on the way in.
//
// Exported because the OUTBOUND lane must produce the identical spelling: it
// signs a transaction and records its signature, and settlement later joins that
// against what ingestion wrote. Two independent normalisations that could drift
// would mean a settled withdrawal never matching its own transaction — so there
// is one implementation and both callers use it.
func NormalizeSignature(value string) (string, error) {
	return normalizeHash("transaction signature", value, signatureBytes)
}
