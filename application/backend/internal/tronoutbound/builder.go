// Package tronoutbound signs Tron withdrawals; with no nonce, the single-send rule lives in the database.
package tronoutbound

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"strings"
	"time"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"github.com/ethereum/go-ethereum/crypto"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// keccak256("transfer(address,uint256)")[:4].
const trc20TransferSelector = "a9059cbb"

// maxExpirationWindow mirrors Tron's ceiling and the day validate_new_tron_transaction_intent allows.
const maxExpirationWindow = 24 * time.Hour

// The bandwidth Tron bills a transaction: its bytes plus 64 for the result, above the largest this builder signs.
const (
	NativeTransferBandwidthBytes = 320
	TRC20TransferBandwidthBytes  = 400
)

var (
	ErrInvalidRequest = errors.New("invalid Tron transaction request")
	ErrInvalidSigner  = errors.New("invalid Tron transaction signer")
)

// Sign returns a 65-byte recoverable secp256k1 signature over a 32-byte digest.
type Signer interface {
	Address() string
	Sign(digest []byte) ([]byte, error)
}

type Request struct {
	RefBlockNumber int64
	RefBlockID     []byte
	Timestamp      time.Time
	Expiration     time.Time
	// Zero for a native transfer, which spends bandwidth, not energy.
	FeeLimitSun int64
	From        string
	To          string
	// Nil for native TRX; the TRC-20 contract otherwise.
	Contract  *string
	AmountSun *big.Int
}

// Returned rather than re-derived, so the row and the bytes cannot disagree.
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
	maps.Copy(copied, s.identity)
	return copied
}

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

	// ref_block_bytes is the height's low two bytes, ref_block_hash block id bytes 8..16: they pin one fork.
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
		// anypb.New, never a bare Any{Value}: the node unpacks by type_url and answers SIGERROR without one.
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

// The recipient is the bare 20-byte address: keeping the 0x41 prefix pays an address nobody controls.
func TRC20TransferData(to string, amount *big.Int) ([]byte, error) {
	// FillBytes panics on an oversized value and encodes a negative one's absolute value.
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

// Bare lowercase hex, as Tron spells it; internal/chainhash also backs the database CHECK's regex.
func tronHash(raw []byte) string {
	normalized, err := chainhash.Transaction(chainhash.Tron, hex.EncodeToString(raw))
	if err != nil {
		// Unreachable for a sha256 digest; an empty id fails every comparison instead of being stored.
		return ""
	}
	return normalized
}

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
