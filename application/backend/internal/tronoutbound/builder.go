// Package tronoutbound builds, signs and verifies exactly one Tron outbound
// transaction; the bytes it produces are stored and later broadcast unchanged.
// Tron has no nonce: replay protection is the reference block and expiration
// in the signed bytes, so two signings are two valid transactions and the
// single-send rule lives in the database.
package tronoutbound

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	chaintron "fiatless/internal/chainsync/tron"
	tronaddress "fiatless/pkg/blockchains/tron/address"
	core "fiatless/pkg/proto/tron/core"

	"github.com/ethereum/go-ethereum/crypto"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// trc20TransferSelector is the first four bytes of
// keccak256("transfer(address,uint256)").
const trc20TransferSelector = "a9059cbb"

// maxExpirationWindow mirrors Tron's ceiling and ck_tron_transaction_intents_window.
const maxExpirationWindow = 24 * time.Hour

var (
	ErrInvalidRequest = errors.New("invalid Tron transaction request")
	ErrInvalidSigner  = errors.New("invalid Tron transaction signer")
)

// Signer produces a 65-byte recoverable secp256k1 signature over a 32-byte
// digest; Address is the base58check address the signature must recover to.
type Signer interface {
	Address() string
	Sign(digest []byte) ([]byte, error)
}

// Request is everything needed to produce one signed Tron transaction; the
// signature covers all of it.
type Request struct {
	RefBlockNumber int64
	// RefBlockID is the 32-byte block id the transaction commits to.
	RefBlockID []byte
	Timestamp  time.Time
	Expiration time.Time
	// FeeLimitSun caps energy spend on a contract call. It must be zero for a
	// native transfer, which spends bandwidth instead.
	FeeLimitSun int64
	From        string
	To          string
	// Contract is nil for a native TRX transfer and the TRC-20 contract otherwise.
	Contract  *string
	AmountSun *big.Int
}

// Parameters are the signed values a caller persists alongside the bytes,
// returned rather than re-derived so row and bytes cannot disagree.
type Parameters struct {
	RefBlockNumber       int64
	RefBlockBytes        []byte
	RefBlockHash         []byte
	TransactionTimestamp time.Time
	Expiration           time.Time
	FeeLimitSun          int64
	SourceAddress        string
	DestinationAddress   string
	ContractAddress      *string
	AmountSun            string
}

// SignedTransaction is an immutable signed Tron transaction.
type SignedTransaction struct {
	wire       []byte
	txHash     string
	digest     [sha256.Size]byte
	parameters Parameters
	identity   map[string]any
}

func (s SignedTransaction) WireBytes() []byte {
	return append([]byte(nil), s.wire...)
}

func (s SignedTransaction) TxHash() string            { return s.txHash }
func (s SignedTransaction) SHA256() [sha256.Size]byte { return s.digest }
func (s SignedTransaction) Parameters() Parameters    { return s.parameters }
func (s SignedTransaction) ProtocolIdentity() map[string]any {
	copied := make(map[string]any, len(s.identity))
	for key, value := range s.identity {
		copied[key] = value
	}
	return copied
}

// BuildSignedTransaction produces one signed transaction and proves the
// signature recovers to the expected sender before returning it.
func BuildSignedTransaction(signer Signer, request Request) (SignedTransaction, error) {
	if signer == nil {
		return SignedTransaction{}, fmt.Errorf("%w: signer is required", ErrInvalidSigner)
	}
	validated, err := validate(signer, request)
	if err != nil {
		return SignedTransaction{}, err
	}

	raw, err := validated.rawTransaction()
	if err != nil {
		return SignedTransaction{}, err
	}
	rawBytes, err := proto.Marshal(raw)
	if err != nil {
		return SignedTransaction{}, fmt.Errorf("serialize Tron transaction body: %w", err)
	}
	// The transaction id is the hash of the body, which is also what is signed.
	txID := sha256.Sum256(rawBytes)

	signature, err := signer.Sign(txID[:])
	if err != nil {
		return SignedTransaction{}, fmt.Errorf("sign Tron transaction: %w", err)
	}
	if len(signature) != 65 {
		return SignedTransaction{}, fmt.Errorf(
			"%w: signature is %d bytes, want 65", ErrInvalidSigner, len(signature))
	}
	if err := verifyRecoveredSender(txID[:], signature, validated.from); err != nil {
		return SignedTransaction{}, err
	}

	transaction := &core.Transaction{RawData: raw, Signature: [][]byte{signature}}
	wire, err := proto.Marshal(transaction)
	if err != nil {
		return SignedTransaction{}, fmt.Errorf("serialize signed Tron transaction: %w", err)
	}
	return SignedTransaction{
		wire:       wire,
		txHash:     tronHash(txID[:]),
		digest:     sha256.Sum256(wire),
		parameters: validated.parameters(),
		identity:   validated.protocolIdentity(),
	}, nil
}

type validatedRequest struct {
	request       Request
	from          string
	to            string
	contract      *string
	refBlockBytes []byte
	refBlockHash  []byte
	amount        *big.Int
}

func validate(signer Signer, request Request) (validatedRequest, error) {
	from, err := chaintron.NormalizeAddress(signer.Address())
	if err != nil {
		return validatedRequest{}, fmt.Errorf("%w: signer address: %v", ErrInvalidSigner, err)
	}
	if requested, err := chaintron.NormalizeAddress(request.From); err != nil ||
		requested != from {
		return validatedRequest{}, fmt.Errorf(
			"%w: requested sender is not the signer's address", ErrInvalidRequest)
	}
	to, err := chaintron.NormalizeAddress(request.To)
	if err != nil {
		return validatedRequest{}, fmt.Errorf("%w: recipient: %v", ErrInvalidRequest, err)
	}
	if to == chaintron.ZeroAddress {
		return validatedRequest{}, fmt.Errorf(
			"%w: recipient is the burn address", ErrInvalidRequest)
	}
	if to == from {
		return validatedRequest{}, fmt.Errorf(
			"%w: recipient must differ from the sender", ErrInvalidRequest)
	}

	var contract *string
	if request.Contract != nil {
		normalized, contractErr := chaintron.NormalizeAddress(*request.Contract)
		if contractErr != nil {
			return validatedRequest{}, fmt.Errorf(
				"%w: contract: %v", ErrInvalidRequest, contractErr)
		}
		if normalized == chaintron.ZeroAddress {
			return validatedRequest{}, fmt.Errorf(
				"%w: contract is the burn address", ErrInvalidRequest)
		}
		if normalized == from {
			return validatedRequest{}, fmt.Errorf(
				"%w: contract must differ from the sender", ErrInvalidRequest)
		}
		contract = &normalized
	}

	if request.AmountSun == nil || request.AmountSun.Sign() <= 0 {
		return validatedRequest{}, fmt.Errorf("%w: amount must be positive", ErrInvalidRequest)
	}
	if request.AmountSun.BitLen() > 256 {
		return validatedRequest{}, fmt.Errorf("%w: amount exceeds one word", ErrInvalidRequest)
	}
	// The protobuf amount is int64; an oversized value would be silently truncated.
	if contract == nil && !request.AmountSun.IsInt64() {
		return validatedRequest{}, fmt.Errorf(
			"%w: native amount exceeds the protocol's 64-bit field", ErrInvalidRequest)
	}

	if len(request.RefBlockID) != 32 {
		return validatedRequest{}, fmt.Errorf(
			"%w: reference block id must be 32 bytes", ErrInvalidRequest)
	}
	if request.RefBlockNumber < 0 {
		return validatedRequest{}, fmt.Errorf(
			"%w: reference block number cannot be negative", ErrInvalidRequest)
	}
	if request.Timestamp.IsZero() || request.Expiration.IsZero() {
		return validatedRequest{}, fmt.Errorf(
			"%w: timestamp and expiration are required", ErrInvalidRequest)
	}
	if !request.Expiration.After(request.Timestamp) {
		return validatedRequest{}, fmt.Errorf(
			"%w: expiration must follow the timestamp", ErrInvalidRequest)
	}
	if request.Expiration.Sub(request.Timestamp) > maxExpirationWindow {
		return validatedRequest{}, fmt.Errorf(
			"%w: expiration window exceeds %s", ErrInvalidRequest, maxExpirationWindow)
	}
	if request.FeeLimitSun < 0 {
		return validatedRequest{}, fmt.Errorf(
			"%w: fee limit cannot be negative", ErrInvalidRequest)
	}
	if contract == nil && request.FeeLimitSun != 0 {
		return validatedRequest{}, fmt.Errorf(
			"%w: a native transfer spends bandwidth and takes no fee limit", ErrInvalidRequest)
	}
	if contract != nil && request.FeeLimitSun == 0 {
		return validatedRequest{}, fmt.Errorf(
			"%w: a contract call requires a positive fee limit", ErrInvalidRequest)
	}

	// ref_block_bytes is the low two bytes of the height; ref_block_hash is
	// bytes 8..16 of the block id. The pair binds a send to one fork.
	height := make([]byte, 8)
	binary.BigEndian.PutUint64(height, uint64(request.RefBlockNumber))
	return validatedRequest{
		request: request, from: from, to: to, contract: contract,
		refBlockBytes: height[6:8],
		refBlockHash:  append([]byte(nil), request.RefBlockID[8:16]...),
		amount:        new(big.Int).Set(request.AmountSun),
	}, nil
}

func (v validatedRequest) rawTransaction() (*core.TransactionRaw, error) {
	contract, err := v.contractMessage()
	if err != nil {
		return nil, err
	}
	raw := &core.TransactionRaw{
		RefBlockBytes: append([]byte(nil), v.refBlockBytes...),
		RefBlockHash:  append([]byte(nil), v.refBlockHash...),
		Expiration:    v.request.Expiration.UnixMilli(),
		Timestamp:     v.request.Timestamp.UnixMilli(),
		Contract:      []*core.Transaction_Contract{contract},
	}
	if v.contract != nil {
		raw.FeeLimit = v.request.FeeLimitSun
	}
	return raw, nil
}

func (v validatedRequest) contractMessage() (*core.Transaction_Contract, error) {
	fromRaw, err := rawAddress(v.from)
	if err != nil {
		return nil, err
	}
	if v.contract == nil {
		toRaw, toErr := rawAddress(v.to)
		if toErr != nil {
			return nil, toErr
		}
		// anypb.New, never a bare Any{Value}: the node unpacks the parameter
		// by its type_url (java-tron TransactionCapsule.getOwner -> Any.unpack),
		// and without one it finds no owner and answers SIGERROR. Every Tron
		// withdrawal and sweep on Nile was refused that way on 2026-09-14.
		parameter, marshalErr := anypb.New(&core.TransferContract{
			OwnerAddress: fromRaw, ToAddress: toRaw, Amount: v.amount.Int64(),
		})
		if marshalErr != nil {
			return nil, fmt.Errorf("serialize Tron transfer contract: %w", marshalErr)
		}
		return &core.Transaction_Contract{
			Type:      core.Transaction_Contract_TransferContract,
			Parameter: parameter,
		}, nil
	}

	contractRaw, err := rawAddress(*v.contract)
	if err != nil {
		return nil, err
	}
	data, err := trc20TransferData(v.to, v.amount)
	if err != nil {
		return nil, err
	}
	parameter, err := anypb.New(&core.TriggerSmartContract{
		OwnerAddress: fromRaw, ContractAddress: contractRaw, Data: data,
	})
	if err != nil {
		return nil, fmt.Errorf("serialize Tron trigger contract: %w", err)
	}
	return &core.Transaction_Contract{
		Type:      core.Transaction_Contract_TriggerSmartContract,
		Parameter: parameter,
	}, nil
}

// TRC20TransferData ABI-encodes transfer(address,uint256). Exported so the
// sweep lane prices the same bytes this package signs. The recipient is the
// bare 20-byte address: including the 0x41 prefix shifts the word and sends
// the tokens to a well-formed address nobody controls, with no error.
func TRC20TransferData(to string, amount *big.Int) ([]byte, error) {
	// Guarded here too: FillBytes panics on an oversized value and encodes the
	// absolute value of a negative one.
	if amount == nil || amount.Sign() <= 0 {
		return nil, fmt.Errorf("%w: TRC-20 transfer needs a positive amount", ErrInvalidRequest)
	}
	if amount.BitLen() > 256 {
		return nil, fmt.Errorf(
			"%w: TRC-20 amount needs %d bits, want at most 256",
			ErrInvalidRequest, amount.BitLen(),
		)
	}
	toRaw, err := rawAddress(to)
	if err != nil {
		return nil, err
	}
	selector, err := hex.DecodeString(trc20TransferSelector)
	if err != nil {
		return nil, err
	}
	data := make([]byte, 0, 4+64)
	data = append(data, selector...)
	recipient := make([]byte, 32)
	copy(recipient[12:], toRaw[1:])
	data = append(data, recipient...)
	value := make([]byte, 32)
	amount.FillBytes(value)
	return append(data, value...), nil
}

func trc20TransferData(to string, amount *big.Int) ([]byte, error) {
	return TRC20TransferData(to, amount)
}

func rawAddress(base58 string) ([]byte, error) {
	parsed, err := tronaddress.NewTronAddressFromBase58(base58)
	if err != nil {
		return nil, fmt.Errorf("decode Tron address %s: %w", base58, err)
	}
	raw := parsed.Bytes()
	if len(raw) != 21 || raw[0] != 0x41 {
		return nil, fmt.Errorf("Tron address %s has an unexpected encoding", base58)
	}
	return append([]byte(nil), raw...), nil
}

// verifyRecoveredSender proves the signature belongs to the account the ledger
// believes it is spending from.
func verifyRecoveredSender(digest, signature []byte, expected string) error {
	publicKey, err := crypto.Ecrecover(digest, signature)
	if err != nil {
		return fmt.Errorf("%w: signature does not recover: %v", ErrInvalidSigner, err)
	}
	if len(publicKey) != 65 {
		return fmt.Errorf("%w: recovered key is malformed", ErrInvalidSigner)
	}
	digested := crypto.Keccak256(publicKey[1:])
	recovered, err := tronaddress.NewTronAddressFromBytes(
		append([]byte{0x41}, digested[len(digested)-20:]...))
	if err != nil {
		return fmt.Errorf("%w: recovered address is invalid: %v", ErrInvalidSigner, err)
	}
	if !strings.EqualFold(recovered.String(), expected) {
		return fmt.Errorf(
			"%w: signature recovers to %s, expected %s",
			ErrInvalidSigner, recovered.String(), expected)
	}
	return nil
}

func (v validatedRequest) parameters() Parameters {
	return Parameters{
		RefBlockNumber:       v.request.RefBlockNumber,
		RefBlockBytes:        append([]byte(nil), v.refBlockBytes...),
		RefBlockHash:         append([]byte(nil), v.refBlockHash...),
		TransactionTimestamp: v.request.Timestamp.UTC(),
		Expiration:           v.request.Expiration.UTC(),
		FeeLimitSun:          v.request.FeeLimitSun,
		SourceAddress:        v.from,
		DestinationAddress:   v.to,
		ContractAddress:      v.contract,
		AmountSun:            v.amount.String(),
	}
}

func (v validatedRequest) protocolIdentity() map[string]any {
	identity := map[string]any{
		"from_address":     v.from,
		"to":               v.to,
		"amount_atomic":    v.amount.String(),
		"ref_block_number": v.request.RefBlockNumber,
		"expiration_ms":    v.request.Expiration.UnixMilli(),
		"asset_contract":   "",
	}
	if v.contract != nil {
		identity["asset_contract"] = *v.contract
	}
	return identity
}
