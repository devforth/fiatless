package client

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

type outboundRPCService struct {
	wantWire string
	wantHash common.Hash
	gotWire  string
	returned common.Hash
	sendErr  error
}

func (s *outboundRPCService) GetTransactionCount(_ context.Context, _ common.Address, block string) (hexutil.Uint64, error) {
	if block != "pending" {
		return 0, errors.New("expected pending block tag")
	}
	return hexutil.Uint64(17), nil
}

func (s *outboundRPCService) EstimateGas(_ context.Context, _ map[string]any) (hexutil.Uint64, error) {
	return hexutil.Uint64(45_000), nil
}

func (s *outboundRPCService) GasPrice(context.Context) (hexutil.Big, error) {
	return hexutil.Big(*big.NewInt(20_000_000_000)), nil
}

func (s *outboundRPCService) MaxPriorityFeePerGas(context.Context) (hexutil.Big, error) {
	return hexutil.Big(*big.NewInt(2_000_000_000)), nil
}

func (s *outboundRPCService) SendRawTransaction(_ context.Context, wire string) (common.Hash, error) {
	s.gotWire = wire
	if s.sendErr != nil {
		return common.Hash{}, s.sendErr
	}
	if wire != s.wantWire {
		return common.Hash{}, errors.New("wire bytes changed")
	}
	if s.returned != (common.Hash{}) {
		return s.returned, nil
	}
	return s.wantHash, nil
}

func TestOutboundRPCReadsAndSendsExactCanonicalBytes(t *testing.T) {
	wire, hash := signedOutboundTestTransaction(t)
	service := &outboundRPCService{wantWire: hexutil.Encode(wire), wantHash: hash}
	client := newOutboundInProcessClient(t, service)
	ctx := context.Background()

	nonce, err := client.PendingNonceAt(ctx, common.HexToAddress("0x1000000000000000000000000000000000000001"))
	if err != nil || nonce != 17 {
		t.Fatalf("PendingNonceAt = %d, %v", nonce, err)
	}
	gas, err := client.EstimateGas(ctx, ethereum.CallMsg{To: addressPointerForOutboundTest()})
	if err != nil || gas != 45_000 {
		t.Fatalf("EstimateGas = %d, %v", gas, err)
	}
	price, err := client.SuggestGasPrice(ctx)
	if err != nil || price.Cmp(big.NewInt(20_000_000_000)) != 0 {
		t.Fatalf("SuggestGasPrice = %v, %v", price, err)
	}
	tip, err := client.SuggestGasTipCap(ctx)
	if err != nil || tip.Cmp(big.NewInt(2_000_000_000)) != 0 {
		t.Fatalf("SuggestGasTipCap = %v, %v", tip, err)
	}

	got, err := client.SendRawTransaction(ctx, wire)
	if err != nil || got != hash {
		t.Fatalf("SendRawTransaction = %s, %v", got, err)
	}
	if service.gotWire != hexutil.Encode(wire) {
		t.Fatalf("sent wire = %q, want exact canonical bytes", service.gotWire)
	}
}

func TestSendRawTransactionRejectsInvalidAndAmbiguousResultsSafely(t *testing.T) {
	wire, hash := signedOutboundTestTransaction(t)
	tests := []struct {
		name    string
		wire    []byte
		service *outboundRPCService
		want    error
	}{
		{name: "empty", want: ErrInvalidOutboundTransaction},
		{name: "malformed", wire: []byte{0xff}, want: ErrInvalidOutboundTransaction},
		{
			name: "provider error", wire: wire,
			service: &outboundRPCService{wantWire: hexutil.Encode(wire), wantHash: hash, sendErr: errors.New("provider-secret signed-wire-secret")},
		},
		{
			name: "hash mismatch", wire: wire,
			service: &outboundRPCService{wantWire: hexutil.Encode(wire), wantHash: hash, returned: common.HexToHash("0x1234")},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := test.service
			if service == nil {
				service = &outboundRPCService{}
			}
			client := newOutboundInProcessClient(t, service)
			_, err := client.SendRawTransaction(context.Background(), test.wire)
			if test.want != nil {
				if !errors.Is(err, test.want) {
					t.Fatalf("error = %v, want %v", err, test.want)
				}
				return
			}
			var outboundError *OutboundRPCError
			if !errors.As(err, &outboundError) {
				t.Fatalf("error = %T %v, want OutboundRPCError", err, err)
			}
			for _, forbidden := range []string{"provider-secret", "signed-wire-secret", hexutil.Encode(wire)} {
				if strings.Contains(err.Error(), forbidden) {
					t.Fatalf("outbound error leaked %q: %v", forbidden, err)
				}
			}
		})
	}
}

func TestOutboundRPCMethodsRejectNilClient(t *testing.T) {
	var client *EthereumClient
	ctx := context.Background()
	if _, err := client.PendingNonceAt(ctx, common.Address{}); !errors.Is(err, ErrUninitialized) {
		t.Fatalf("PendingNonceAt error = %v", err)
	}
	if _, err := client.EstimateGas(ctx, ethereum.CallMsg{}); !errors.Is(err, ErrUninitialized) {
		t.Fatalf("EstimateGas error = %v", err)
	}
	if _, err := client.SuggestGasPrice(ctx); !errors.Is(err, ErrUninitialized) {
		t.Fatalf("SuggestGasPrice error = %v", err)
	}
	if _, err := client.SuggestGasTipCap(ctx); !errors.Is(err, ErrUninitialized) {
		t.Fatalf("SuggestGasTipCap error = %v", err)
	}
	if _, err := client.SendRawTransaction(ctx, []byte{1}); !errors.Is(err, ErrUninitialized) {
		t.Fatalf("SendRawTransaction error = %v", err)
	}
}

func newOutboundInProcessClient(t *testing.T, service *outboundRPCService) *EthereumClient {
	t.Helper()
	server := gethrpc.NewServer()
	if err := server.RegisterName("eth", service); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	rpcClient := gethrpc.DialInProc(server)
	t.Cleanup(rpcClient.Close)
	return &EthereumClient{rpcClient: rpcClient, ethClient: ethclient.NewClient(rpcClient)}
}

func signedOutboundTestTransaction(t *testing.T) ([]byte, common.Hash) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	to := common.HexToAddress("0x2000000000000000000000000000000000000002")
	transaction := types.NewTx(&types.DynamicFeeTx{
		ChainID: big.NewInt(8453), Nonce: 17,
		GasTipCap: big.NewInt(2_000_000_000), GasFeeCap: big.NewInt(30_000_000_000),
		Gas: 21_000, To: &to, Value: big.NewInt(1),
	})
	signed, err := types.SignTx(transaction, types.LatestSignerForChainID(big.NewInt(8453)), key)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := signed.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return wire, signed.Hash()
}

func addressPointerForOutboundTest() *common.Address {
	address := common.HexToAddress("0x2000000000000000000000000000000000000002")
	return &address
}
