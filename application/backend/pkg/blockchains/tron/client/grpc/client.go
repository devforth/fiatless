package grpc

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/grpcclient"
	api_tronpb "fiatless/pkg/proto/tron/api"
	core_tronpb "fiatless/pkg/proto/tron/core"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

// callTimeout bounds each helper RPC beneath the caller's own deadline, so a
// hung node can't block a withdrawal/scan goroutine indefinitely.
const callTimeout = 30 * time.Second

// apiKeyHeader is the gRPC metadata key TronGrid (and compatible authenticated
// endpoints) require for API access.
const apiKeyHeader = "TRON-PRO-API-KEY"

func (c *TronClient) GetRawClient() api_tronpb.WalletClient {
	return c.client
}

type TronClient struct {
	client api_tronpb.WalletClient
	conn   *grpc.ClientConn
}

// NewTronClient dials the Tron gRPC node. When useTLS is true the connection is
// encrypted with the system roots; otherwise it falls back to an insecure
// (plaintext) transport. Public TronGrid endpoints on :50051 are plaintext, so
// insecure remains the default for those; production deployments behind a
// TLS-terminating node should enable useTLS so signed-transaction traffic is
// not sent in the clear.
//
// A non-empty apiKey is attached to every call as the TRON-PRO-API-KEY
// metadata header, which TronGrid requires for anything beyond its unauthenticated
// rate limit. It is sent only as request metadata and never logged.
func NewTronClient(address string, rps float64, useTLS bool, apiKey string) (*TronClient, error) {
	rateLimiter := grpcclient.NewRateLimitedInterceptor(rps)

	creds := insecure.NewCredentials()
	if useTLS {
		creds = credentials.NewTLS(&tls.Config{})
	}

	// Chain the interceptors so the API key header and the rate limiter can
	// coexist (grpc.WithUnaryInterceptor allows only one).
	interceptors := make([]grpc.UnaryClientInterceptor, 0, 2)
	if apiKey != "" {
		interceptors = append(interceptors, apiKeyInterceptor(apiKey))
	}
	interceptors = append(interceptors, rateLimiter.UnaryClientInterceptor())

	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(creds), grpc.WithChainUnaryInterceptor(interceptors...))
	if err != nil {
		return nil, err
	}
	client := api_tronpb.NewWalletClient(conn)
	return &TronClient{client: client, conn: conn}, nil
}

// apiKeyInterceptor attaches the TRON-PRO-API-KEY header to every unary call.
func apiKeyInterceptor(apiKey string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		ctx = metadata.AppendToOutgoingContext(ctx, apiKeyHeader, apiKey)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

func (c *TronClient) GetAccount(ctx context.Context, in *core_tronpb.Account, opts ...grpc.CallOption) (*core_tronpb.Account, error) {
	return c.client.GetAccount(ctx, in, opts...)
}

func (c *TronClient) GetAccountResource(ctx context.Context, in *core_tronpb.Account, opts ...grpc.CallOption) (*api_tronpb.AccountResourceMessage, error) {
	return c.client.GetAccountResource(ctx, in, opts...)
}

func (c *TronClient) GetNodeInfo(ctx context.Context, in *api_tronpb.EmptyMessage, opts ...grpc.CallOption) (*core_tronpb.NodeInfo, error) {
	return c.client.GetNodeInfo(ctx, in, opts...)
}

func (c *TronClient) GetBlockByLimitNext2(ctx context.Context, in *api_tronpb.BlockLimit, opts ...grpc.CallOption) (*api_tronpb.BlockListExtention, error) {
	return c.client.GetBlockByLimitNext2(ctx, in, opts...)
}

func (c *TronClient) BroadcastTransaction(ctx context.Context, in *core_tronpb.Transaction, opts ...grpc.CallOption) (*api_tronpb.Return, error) {
	return c.client.BroadcastTransaction(ctx, in, opts...)
}

func (c *TronClient) Close() error {
	return c.conn.Close()
}

// The helpers below build one request and issue one RPC. The ...Context forms
// derive their per-call timeout from the caller, so a shutdown or a lane
// deadline reaches the node call. The ctx-less forms open a fresh background
// context and exist only for their current callers —
// pkg/blockchains/tron/client/client.go and internal/evmsweep/tron_node.go
// (which wraps TriggerContract in a goroutine it cannot abort); switch those to
// the ...Context forms rather than adding new callers here.

func (c *TronClient) Transfer(from, to *address.TronAddress, amount int64) (*api_tronpb.TransactionExtention, error) {
	return c.TransferContext(context.Background(), from, to, amount)
}

func (c *TronClient) TransferContext(ctx context.Context, from, to *address.TronAddress, amount int64) (*api_tronpb.TransactionExtention, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return c.client.CreateTransaction2(ctx, &core_tronpb.TransferContract{
		OwnerAddress: from.Bytes(),
		ToAddress:    to.Bytes(),
		Amount:       amount,
	})
}

func (c *TronClient) TriggerContract(owner, contract *address.TronAddress, data string, feeLimit, callValue int64, tokenId int64) (*api_tronpb.TransactionExtention, error) {
	return c.TriggerContractContext(context.Background(), owner, contract, data, feeLimit, callValue, tokenId)
}

func (c *TronClient) TriggerContractContext(ctx context.Context, owner, contract *address.TronAddress, data string, feeLimit, callValue int64, tokenId int64) (*api_tronpb.TransactionExtention, error) {
	dataBytes, _ := hex.DecodeString(data)
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return c.client.TriggerContract(ctx, &core_tronpb.TriggerSmartContract{
		OwnerAddress:    owner.Bytes(),
		ContractAddress: contract.Bytes(),
		Data:            dataBytes,
		CallValue:       callValue,
		TokenId:         tokenId,
	})
}

func (c *TronClient) GetNowBlock() *api_tronpb.BlockExtention {
	block, err := c.GetNowBlockContext(context.Background())
	if err != nil {
		return nil
	}
	return block
}

func (c *TronClient) GetNowBlockContext(ctx context.Context) (*api_tronpb.BlockExtention, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return c.client.GetNowBlock2(ctx, &api_tronpb.EmptyMessage{})
}

func (c *TronClient) GetBlockByNum(num int64) *api_tronpb.BlockExtention {
	block, err := c.GetBlockByNumContext(context.Background(), num)
	if err != nil {
		return nil
	}
	return block
}

func (c *TronClient) GetBlockByNumContext(ctx context.Context, num int64) (*api_tronpb.BlockExtention, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return c.client.GetBlockByNum2(ctx, &api_tronpb.NumberMessage{Num: num})
}

func SignTx(tx *core_tronpb.Transaction, key *ecdsa.PrivateKey) (*core_tronpb.Transaction, error) {
	rawData, err := proto.Marshal(tx.GetRawData())
	if err != nil {
		return nil, err
	}
	h256 := sha256.New()
	h256.Write(rawData)
	hash := h256.Sum(nil)

	signature, err := crypto.Sign(hash, key)
	if err != nil {
		return nil, err
	}
	tx.Signature = append(tx.Signature, signature)
	return tx, nil
}
