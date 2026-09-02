// Package tronoutbound builds, signs and verifies exactly one Tron outbound
// transaction. It contains no persistence or network concerns: the bytes it
// produces are the bytes that get stored and, later, broadcast unchanged.
//
// Tron has no nonce. A transaction's replay protection is the reference block
// and expiration baked into its signed bytes, and its id is the hash of those
// bytes. Two signings therefore produce two independently valid transactions,
// which is why the durable single-send rule lives in the database (migration
// 32) rather than being a property of the chain.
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
	"golang.org/x/crypto/sha3"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// trc20TransferSelector is the first four bytes of
// keccak256("transfer(address,uint256)").
const trc20TransferSelector = "a9059cbb"

// maxExpirationWindow mirrors Tron's own ceiling and migration 32's CHECK. A
// longer window would leave a signed transaction spendable for longer than the
// protocol permits.
const maxExpirationWindow = 24 * time.Hour

var (
	ErrInvalidRequest = errors.New("invalid Tron transaction request")
	ErrInvalidSigner  = errors.New("invalid Tron transaction signer")
)

// Signer produces a 65-byte recoverable secp256k1 signature over a 32-byte
// digest. Address is the base58check address the signature must recover to;
// returning one that does not is a signer misconfiguration and is caught here
// rather than by the network.
type Signer interface {
	Address() string
	Sign(digest []byte) ([]byte, error)
}

// Request is everything needed to produce one signed Tron transaction. Every
// field is pinned before signing: nothing may be renegotiated afterwards,
// because the signature covers all of it.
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
	// Contract is nil for a native TRX transfer and the TRC-20 contract
	// otherwise.
	Contract  *string
	AmountSun *big.Int
}

// Parameters are the signed values a caller must persist alongside the bytes.
// They are returned rather than re-derived so the durable row and the signed
// transaction can never disagree.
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
// signature recovers to the expected sender before returning it. A signature
// that recovers to another key would spend an account the ledger does not
// control, so it is refused here rather than discovered on the network.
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
	// A Tron transaction id is the hash of its body, which is also what gets
	// signed.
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
		txHash:     "0x" + hex.EncodeToString(txID[:]),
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
	// A native transfer's amount is an int64 field in the protobuf, so an
	// amount that does not fit would be silently truncated by the encoder.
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

	// ref_block_bytes is the low two bytes of the block height; ref_block_hash
	// is bytes 8..16 of the block id. Tron rejects a transaction whose pair
	// does not match a block on the node's chain, which is what binds a send to
	// one fork.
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
		body, marshalErr := proto.Marshal(&core.TransferContract{
			OwnerAddress: fromRaw, ToAddress: toRaw, Amount: v.amount.Int64(),
		})
		if marshalErr != nil {
			return nil, fmt.Errorf("serialize Tron transfer contract: %w", marshalErr)
		}
		return &core.Transaction_Contract{
			Type:      core.Transaction_Contract_TransferContract,
			Parameter: &anypb.Any{Value: body},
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
	body, err := proto.Marshal(&core.TriggerSmartContract{
		OwnerAddress: fromRaw, ContractAddress: contractRaw, Data: data,
	})
	if err != nil {
		return nil, fmt.Errorf("serialize Tron trigger contract: %w", err)
	}
	return &core.Transaction_Contract{
		Type:      core.Transaction_Contract_TriggerSmartContract,
		Parameter: &anypb.Any{Value: body},
	}, nil
}

// TRC20TransferData ABI-encodes transfer(address,uint256).
//
// It is exported because the sweep lane must encode the SAME bytes when it
// prices a TRC-20 transfer as this package does when it signs one. A second
// implementation would let a plan pin a calldata_digest describing bytes that
// were never sent, and nothing downstream compares the two.
//
// The recipient is the bare 20-byte address: a Tron address is 21 bytes with a
// 0x41 prefix and the TVM word carries no network prefix. Including it shifts
// the word by one byte and sends the tokens to a different, well-formed address
// that nobody controls -- on chain the transaction succeeds, so nothing reports
// an error and the funds are simply gone.
func TRC20TransferData(to string, amount *big.Int) ([]byte, error) {
	// These two guards duplicate BuildSignedTransaction's, deliberately. This is
	// now an exported leaf that a caller can reach without going through the
	// builder, and FillBytes below PANICS on an oversized value and silently
	// encodes the ABSOLUTE value of a negative one. Neither failure mode should
	// depend on the caller having checked first.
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
	hash := sha3.NewLegacyKeccak256()
	hash.Write(publicKey[1:])
	digested := hash.Sum(nil)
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
