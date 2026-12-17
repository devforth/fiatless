package evmoutbound

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/withdrawal"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

type FeeMode string

const (
	FeeModeLegacy  FeeMode = "legacy"
	FeeModeEIP1559 FeeMode = "eip1559"
)

type LegacyFee struct {
	GasPrice *big.Int
}

type EIP1559Fee struct {
	MaxPriorityFeePerGas *big.Int
	MaxFeePerGas         *big.Int
}

// AssetContract is nil for a native transfer, else the lowercase ERC-20 contract.
type Request struct {
	ChainID       *big.Int
	Nonce         uint64
	Destination   string
	AmountAtomic  *big.Int
	GasLimit      uint64
	AssetContract *string

	LegacyFee  *LegacyFee
	EIP1559Fee *EIP1559Fee
}

type ProtocolIdentity struct {
	Nonce                uint64  `json:"nonce"`
	From                 string  `json:"from_address"`
	To                   string  `json:"to"`
	ChainID              string  `json:"chain_id"`
	FeeMode              FeeMode `json:"fee_mode"`
	AssetContract        string  `json:"asset_contract"`
	AmountAtomic         string  `json:"amount_atomic"`
	GasLimit             uint64  `json:"gas_limit"`
	GasPrice             string  `json:"gas_price,omitempty"`
	MaxPriorityFeePerGas string  `json:"max_priority_fee_per_gas,omitempty"`
	MaxFeePerGas         string  `json:"max_fee_per_gas,omitempty"`
}

// WireBytes returns a copy so callers cannot alter the persisted bytes.
type SignedTransaction struct {
	wire     []byte
	txHash   string
	digest   [sha256.Size]byte
	identity ProtocolIdentity
}

func (s SignedTransaction) WireBytes() []byte                  { return bytes.Clone(s.wire) }
func (s SignedTransaction) TxHash() string                     { return s.txHash }
func (s SignedTransaction) SHA256() [sha256.Size]byte          { return s.digest }
func (s SignedTransaction) ProtocolIdentity() ProtocolIdentity { return s.identity }

func BuildSignedTransaction(signer withdrawal.TransactionSigner, request Request) (SignedTransaction, error) {
	if err := positiveUint256("atomic amount", request.AmountAtomic); err != nil {
		return SignedTransaction{}, err
	}
	return buildSignedTransaction(signer, request)
}

// A zero-value transfer from the signer to itself: it spends only its fee, and takes its nonce.
func BuildSelfTransfer(signer withdrawal.TransactionSigner, request Request) (SignedTransaction, error) {
	if signer == nil || signer.GetAddress() == nil {
		return SignedTransaction{}, errors.New("transaction signer is required")
	}
	request.Destination, request.AmountAtomic, request.AssetContract = signer.GetAddress().Hex(), new(big.Int), nil
	return buildSignedTransaction(signer, request)
}

func buildSignedTransaction(signer withdrawal.TransactionSigner, request Request) (SignedTransaction, error) {
	if signer == nil {
		return SignedTransaction{}, errors.New("transaction signer is required")
	}

	validated, err := validateRequest(request)
	if err != nil {
		return SignedTransaction{}, err
	}

	fromPointer := signer.GetAddress()
	if fromPointer == nil || *fromPointer == (common.Address{}) {
		return SignedTransaction{}, errors.New("transaction signer returned an invalid address")
	}
	from := *fromPointer

	unsigned := validated.unsignedTransaction()
	signed, err := signer.SignTransaction(unsigned, new(big.Int).Set(validated.chainID))
	if err != nil {
		return SignedTransaction{}, fmt.Errorf("sign transaction: %w", err)
	}
	if signed == nil {
		return SignedTransaction{}, errors.New("transaction signer returned no transaction")
	}

	wire, err := signed.MarshalBinary()
	if err != nil {
		return SignedTransaction{}, fmt.Errorf("serialize signed transaction: %w", err)
	}
	return verifySignedTransaction(wire, signed.Hash(), from, validated)
}

type validatedRequest struct {
	chainID     *big.Int
	nonce       uint64
	destination common.Address
	amount      *big.Int
	gasLimit    uint64
	contract    *common.Address
	feeMode     FeeMode
	gasPrice    *big.Int
	gasTipCap   *big.Int
	gasFeeCap   *big.Int
}

func validateRequest(request Request) (validatedRequest, error) {
	if err := positiveUint256("chain ID", request.ChainID); err != nil {
		return validatedRequest{}, err
	}
	destination, err := canonicalDestination(request.Destination)
	if err != nil {
		return validatedRequest{}, err
	}
	if request.AmountAtomic == nil || request.AmountAtomic.Sign() < 0 || request.AmountAtomic.BitLen() > 256 {
		return validatedRequest{}, errors.New("atomic amount must be a uint256")
	}
	if request.GasLimit == 0 {
		return validatedRequest{}, errors.New("gas limit must be positive")
	}
	if (request.LegacyFee == nil) == (request.EIP1559Fee == nil) {
		return validatedRequest{}, errors.New("exactly one fee mode is required")
	}

	validated := validatedRequest{
		chainID: new(big.Int).Set(request.ChainID), nonce: request.Nonce,
		destination: destination, amount: new(big.Int).Set(request.AmountAtomic), gasLimit: request.GasLimit,
	}
	if request.AssetContract != nil {
		contract, contractErr := canonicalContract(*request.AssetContract)
		if contractErr != nil {
			return validatedRequest{}, contractErr
		}
		validated.contract = &contract
	}

	if request.LegacyFee != nil {
		if err := positiveUint256("gas price", request.LegacyFee.GasPrice); err != nil {
			return validatedRequest{}, err
		}
		validated.feeMode = FeeModeLegacy
		validated.gasPrice = new(big.Int).Set(request.LegacyFee.GasPrice)
		return validated, nil
	}

	if err := positiveUint256("maximum priority fee per gas", request.EIP1559Fee.MaxPriorityFeePerGas); err != nil {
		return validatedRequest{}, err
	}
	if err := positiveUint256("maximum fee per gas", request.EIP1559Fee.MaxFeePerGas); err != nil {
		return validatedRequest{}, err
	}
	if request.EIP1559Fee.MaxFeePerGas.Cmp(request.EIP1559Fee.MaxPriorityFeePerGas) < 0 {
		return validatedRequest{}, errors.New("maximum fee per gas must be at least the maximum priority fee per gas")
	}
	validated.feeMode = FeeModeEIP1559
	validated.gasTipCap = new(big.Int).Set(request.EIP1559Fee.MaxPriorityFeePerGas)
	validated.gasFeeCap = new(big.Int).Set(request.EIP1559Fee.MaxFeePerGas)
	return validated, nil
}

func positiveUint256(name string, value *big.Int) error {
	if value == nil || value.Sign() <= 0 {
		return fmt.Errorf("%s must be positive", name)
	}
	if value.BitLen() > 256 {
		return fmt.Errorf("%s exceeds 256 bits", name)
	}
	return nil
}

func canonicalDestination(input string) (common.Address, error) {
	if len(input) != 42 || !strings.HasPrefix(input, "0x") || !common.IsHexAddress(input) {
		return common.Address{}, errors.New("destination must be a canonical EIP-55 address")
	}
	address := common.HexToAddress(input)
	if address == (common.Address{}) {
		return common.Address{}, errors.New("destination must not be the zero address")
	}
	if input != address.Hex() {
		return common.Address{}, errors.New("destination must be a canonical EIP-55 address")
	}
	return address, nil
}

func canonicalContract(input string) (common.Address, error) {
	if len(input) != 42 || !strings.HasPrefix(input, "0x") || !common.IsHexAddress(input) {
		return common.Address{}, errors.New("asset contract must be a canonical lowercase EVM address")
	}
	address := common.HexToAddress(input)
	if address == (common.Address{}) {
		return common.Address{}, errors.New("asset contract must not be the zero address")
	}
	if input != strings.ToLower(address.Hex()) {
		return common.Address{}, errors.New("asset contract must be a canonical lowercase EVM address")
	}
	return address, nil
}

func (request validatedRequest) unsignedTransaction() *types.Transaction {
	to := request.destination
	value := new(big.Int).Set(request.amount)
	var data []byte
	if request.contract != nil {
		to = *request.contract
		value.SetInt64(0)
		data = erc20TransferData(request.destination, request.amount)
	}

	if request.feeMode == FeeModeLegacy {
		return types.NewTx(&types.LegacyTx{
			Nonce: request.nonce, To: &to, Value: value, Gas: request.gasLimit,
			GasPrice: new(big.Int).Set(request.gasPrice), Data: data,
		})
	}
	return types.NewTx(&types.DynamicFeeTx{
		ChainID: new(big.Int).Set(request.chainID), Nonce: request.nonce,
		GasTipCap: new(big.Int).Set(request.gasTipCap), GasFeeCap: new(big.Int).Set(request.gasFeeCap),
		Gas: request.gasLimit, To: &to, Value: value, Data: data,
	})
}

func erc20TransferData(destination common.Address, amount *big.Int) []byte {
	data := make([]byte, 4+32+32)
	copy(data[:4], crypto.Keccak256([]byte("transfer(address,uint256)"))[:4])
	copy(data[4+12:4+32], destination[:])
	amount.FillBytes(data[4+32:])
	return data
}

func verifySignedTransaction(
	wire []byte,
	signedHash common.Hash,
	from common.Address,
	request validatedRequest,
) (SignedTransaction, error) {
	var decoded types.Transaction
	if err := decoded.UnmarshalBinary(wire); err != nil {
		return SignedTransaction{}, fmt.Errorf("decode signed transaction: %w", err)
	}
	reencoded, err := decoded.MarshalBinary()
	if err != nil || !bytes.Equal(reencoded, wire) {
		return SignedTransaction{}, errors.New("signed transaction does not have a canonical wire encoding")
	}
	if decoded.Hash() != signedHash {
		return SignedTransaction{}, errors.New("signed transaction hash changed during serialization")
	}
	if decoded.ChainId().Cmp(request.chainID) != 0 || decoded.Nonce() != request.nonce || decoded.Gas() != request.gasLimit {
		return SignedTransaction{}, errors.New("signed transaction protocol fields do not match the request")
	}

	envelopeTo := request.destination
	expectedValue := request.amount
	var expectedData []byte
	if request.contract != nil {
		envelopeTo = *request.contract
		expectedValue = new(big.Int)
		expectedData = erc20TransferData(request.destination, request.amount)
	}
	if decoded.To() == nil || *decoded.To() != envelopeTo || decoded.Value().Cmp(expectedValue) != 0 ||
		!bytes.Equal(decoded.Data(), expectedData) || len(decoded.AccessList()) != 0 {
		return SignedTransaction{}, errors.New("signed transaction transfer fields do not match the request")
	}

	switch request.feeMode {
	case FeeModeLegacy:
		if decoded.Type() != types.LegacyTxType || decoded.GasPrice().Cmp(request.gasPrice) != 0 {
			return SignedTransaction{}, errors.New("signed transaction legacy fee fields do not match the request")
		}
	case FeeModeEIP1559:
		if decoded.Type() != types.DynamicFeeTxType || decoded.GasTipCap().Cmp(request.gasTipCap) != 0 ||
			decoded.GasFeeCap().Cmp(request.gasFeeCap) != 0 {
			return SignedTransaction{}, errors.New("signed transaction EIP-1559 fee fields do not match the request")
		}
	default:
		return SignedTransaction{}, errors.New("signed transaction has an unsupported fee mode")
	}

	sender, err := types.Sender(types.LatestSignerForChainID(request.chainID), &decoded)
	if err != nil {
		return SignedTransaction{}, fmt.Errorf("recover signed transaction sender: %w", err)
	}
	if sender != from {
		return SignedTransaction{}, errors.New("signed transaction sender does not match the signer address")
	}

	identity := ProtocolIdentity{
		Nonce: request.nonce, From: canonicalAddress(sender), To: canonicalAddress(request.destination),
		ChainID: request.chainID.String(), FeeMode: request.feeMode,
		AmountAtomic: request.amount.String(), GasLimit: request.gasLimit,
	}
	if request.contract != nil {
		identity.AssetContract = canonicalAddress(*request.contract)
	}
	if request.feeMode == FeeModeLegacy {
		identity.GasPrice = request.gasPrice.String()
	} else {
		identity.MaxPriorityFeePerGas = request.gasTipCap.String()
		identity.MaxFeePerGas = request.gasFeeCap.String()
	}

	digest := sha256.Sum256(wire)
	return SignedTransaction{
		wire: bytes.Clone(wire), txHash: strings.ToLower(decoded.Hash().Hex()), digest: digest, identity: identity,
	}, nil
}

func canonicalAddress(address common.Address) string { return strings.ToLower(address.Hex()) }

func GetFunctionSelector(signature string) []byte {
	return crypto.Keccak256([]byte(signature))[:4]
}
