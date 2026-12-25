package evmoutbound

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	ethaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/address"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/wallet"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	testDestination = "0x52908400098527886E0F7030069857D2E4169EE7"
	testContract    = "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"
)

func TestBuildSignedTransactionRejectsInvalidRequests(t *testing.T) {
	t.Parallel()
	signer := testWallet(t, strings.Repeat("1", 64))
	tooLarge := new(big.Int).Lsh(big.NewInt(1), 256)

	tests := []struct {
		name   string
		mutate func(*Request)
		want   string
	}{
		{"missing chain ID", func(r *Request) { r.ChainID = nil }, "chain ID must be positive"},
		{"zero chain ID", func(r *Request) { r.ChainID.SetInt64(0) }, "chain ID must be positive"},
		{"negative chain ID", func(r *Request) { r.ChainID.SetInt64(-1) }, "chain ID must be positive"},
		{"oversized chain ID", func(r *Request) { r.ChainID.Set(tooLarge) }, "chain ID exceeds 256 bits"},
		{"invalid destination", func(r *Request) { r.Destination = "0xnot-an-address" }, "canonical EIP-55"},
		{"noncanonical destination", func(r *Request) { r.Destination = strings.ToLower(testDestination) }, "canonical EIP-55"},
		{"zero destination", func(r *Request) { r.Destination = "0x0000000000000000000000000000000000000000" }, "zero address"},
		{"missing amount", func(r *Request) { r.AmountAtomic = nil }, "atomic amount must be positive"},
		{"zero amount", func(r *Request) { r.AmountAtomic.SetInt64(0) }, "atomic amount must be positive"},
		{"negative amount", func(r *Request) { r.AmountAtomic.SetInt64(-1) }, "atomic amount must be positive"},
		{"oversized amount", func(r *Request) { r.AmountAtomic.Set(tooLarge) }, "atomic amount exceeds 256 bits"},
		{"zero gas limit", func(r *Request) { r.GasLimit = 0 }, "gas limit must be positive"},
		{"missing fee mode", func(r *Request) { r.LegacyFee = nil }, "exactly one fee mode"},
		{"two fee modes", func(r *Request) { r.EIP1559Fee = validDynamicFee() }, "exactly one fee mode"},
		{"missing gas price", func(r *Request) { r.LegacyFee.GasPrice = nil }, "gas price must be positive"},
		{"zero gas price", func(r *Request) { r.LegacyFee.GasPrice.SetInt64(0) }, "gas price must be positive"},
		{"negative gas price", func(r *Request) { r.LegacyFee.GasPrice.SetInt64(-1) }, "gas price must be positive"},
		{"oversized gas price", func(r *Request) { r.LegacyFee.GasPrice.Set(tooLarge) }, "gas price exceeds 256 bits"},
		{"empty asset contract", func(r *Request) { r.AssetContract = new("") }, "asset contract"},
		{"noncanonical asset contract", func(r *Request) { r.AssetContract = new(common.HexToAddress(testContract).Hex()) }, "canonical lowercase"},
		{"zero asset contract", func(r *Request) { r.AssetContract = new("0x0000000000000000000000000000000000000000") }, "zero address"},
		{"missing priority fee", func(r *Request) {
			r.LegacyFee = nil
			r.EIP1559Fee = validDynamicFee()
			r.EIP1559Fee.MaxPriorityFeePerGas = nil
		}, "maximum priority fee per gas must be positive"},
		{"zero priority fee", func(r *Request) {
			r.LegacyFee = nil
			r.EIP1559Fee = validDynamicFee()
			r.EIP1559Fee.MaxPriorityFeePerGas.SetInt64(0)
		}, "maximum priority fee per gas must be positive"},
		{"missing maximum fee", func(r *Request) {
			r.LegacyFee = nil
			r.EIP1559Fee = validDynamicFee()
			r.EIP1559Fee.MaxFeePerGas = nil
		}, "maximum fee per gas must be positive"},
		{"zero maximum fee", func(r *Request) {
			r.LegacyFee = nil
			r.EIP1559Fee = validDynamicFee()
			r.EIP1559Fee.MaxFeePerGas.SetInt64(0)
		}, "maximum fee per gas must be positive"},
		{"maximum fee below priority fee", func(r *Request) {
			r.LegacyFee = nil
			r.EIP1559Fee = &EIP1559Fee{MaxPriorityFeePerGas: big.NewInt(3), MaxFeePerGas: big.NewInt(2)}
		}, "must be at least"},
		{"oversized priority fee", func(r *Request) {
			r.LegacyFee = nil
			r.EIP1559Fee = validDynamicFee()
			r.EIP1559Fee.MaxPriorityFeePerGas.Set(tooLarge)
		}, "exceeds 256 bits"},
		{"oversized maximum fee", func(r *Request) {
			r.LegacyFee = nil
			r.EIP1559Fee = validDynamicFee()
			r.EIP1559Fee.MaxFeePerGas.Set(tooLarge)
		}, "exceeds 256 bits"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := validLegacyRequest()
			test.mutate(&request)
			_, err := BuildSignedTransaction(signer, request)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("BuildSignedTransaction() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestBuildSignedTransactionRejectsSignerAndWireTampering(t *testing.T) {
	t.Parallel()
	first := testWallet(t, strings.Repeat("1", 64))
	second := testWallet(t, strings.Repeat("2", 64))
	request := validLegacyRequest()

	tests := []struct {
		name   string
		signer signerStub
		want   string
	}{
		{
			name:   "nil signer address",
			signer: signerStub{sign: first.SignTransaction},
			want:   "invalid address",
		},
		{
			name:   "zero signer address",
			signer: signerStub{address: new(common.Address{}), sign: first.SignTransaction},
			want:   "invalid address",
		},
		{
			name: "signing error",
			signer: signerStub{address: first.GetAddress(), sign: func(*types.Transaction, *big.Int) (*types.Transaction, error) {
				return nil, errors.New("unavailable")
			}},
			want: "sign transaction",
		},
		{
			name: "nil signed transaction",
			signer: signerStub{address: first.GetAddress(), sign: func(*types.Transaction, *big.Int) (*types.Transaction, error) {
				return nil, nil
			}},
			want: "no transaction",
		},
		{
			name: "changed nonce",
			signer: signerStub{address: first.GetAddress(), sign: func(transaction *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
				to := *transaction.To()
				tampered := types.NewTx(&types.LegacyTx{
					Nonce: transaction.Nonce() + 1, GasPrice: transaction.GasPrice(), Gas: transaction.Gas(),
					To: &to, Value: transaction.Value(), Data: transaction.Data(),
				})
				return first.SignTransaction(tampered, chainID)
			}},
			want: "protocol fields",
		},
		{
			name:   "wrong signing key",
			signer: signerStub{address: first.GetAddress(), sign: second.SignTransaction},
			want:   "sender does not match",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := BuildSignedTransaction(test.signer, request)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("BuildSignedTransaction() error = %v, want %q", err, test.want)
			}
		})
	}

	validated, err := validateRequest(request)
	if err != nil {
		t.Fatalf("validate fixture: %v", err)
	}
	signed, err := first.SignTransaction(validated.unsignedTransaction(), validated.chainID)
	if err != nil {
		t.Fatalf("sign fixture: %v", err)
	}
	wire, err := signed.MarshalBinary()
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	wire[len(wire)-1] ^= 0x01
	if _, err := verifySignedTransaction(wire, signed.Hash(), *first.GetAddress(), validated); err == nil {
		t.Fatal("tampered wire bytes were accepted")
	}
}

type signerStub struct {
	address *ethaddress.EthereumAddress
	sign    func(*types.Transaction, *big.Int) (*types.Transaction, error)
}

func (s signerStub) GetAddress() *ethaddress.EthereumAddress { return s.address }

func (s signerStub) SignTransaction(transaction *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
	return s.sign(transaction, chainID)
}

func validLegacyRequest() Request {
	return Request{
		ChainID: big.NewInt(1), Nonce: 7, Destination: testDestination,
		AmountAtomic: big.NewInt(12345), GasLimit: 21_000,
		LegacyFee: &LegacyFee{GasPrice: big.NewInt(1_000_000_000)},
	}
}

func validDynamicFee() *EIP1559Fee {
	return &EIP1559Fee{MaxPriorityFeePerGas: big.NewInt(1), MaxFeePerGas: big.NewInt(2)}
}

func testWallet(t *testing.T, privateKeyHex string) *wallet.BaseEthereumWallet {
	t.Helper()
	privateKey, err := crypto.HexToECDSA(privateKeyHex)
	if err != nil {
		t.Fatalf("parse private key fixture: %v", err)
	}
	return wallet.NewBaseEthereumWallet(privateKey)
}

// The signed bytes are the payment: no log or JSON answer prints them, by value or by pointer.
func TestASignedTransactionPrintsNoneOfItself(t *testing.T) {
	t.Parallel()
	const marker = "prebroadcast-wire-must-not-escape"
	wire := []byte(marker)
	transaction := SignedTransaction{wire: wire, txHash: marker, digest: sha256.Sum256(wire),
		identity: ProtocolIdentity{From: marker}}
	for name, value := range map[string]any{"value": transaction, "pointer": &transaction} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		printed := fmt.Sprintf("%v %+v %#v %s", value, value, value, encoded)
		for _, secret := range []string{marker, fmt.Sprintf("%v", wire), fmt.Sprintf("%#v", wire), hex.EncodeToString(wire)} {
			if strings.Contains(printed, secret) {
				t.Fatalf("%s printed %q in %q", name, secret, printed)
			}
		}
	}
}
