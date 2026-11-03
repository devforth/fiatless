package grpc

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/grpcclient"
	api_tronpb "fiatless/pkg/proto/tron/api"
	core_tronpb "fiatless/pkg/proto/tron/core"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

const callTimeout = 30 * time.Second

// TronGrid's key header; another provider names its own (TRON_API_KEY_HEADER).
const DefaultAPIKeyHeader = "TRON-PRO-API-KEY"

func (c *TronClient) GetRawClient() api_tronpb.WalletClient {
	return c.client
}

type TronClient struct {
	client api_tronpb.WalletClient
	conn   *grpcclient.Conn
}

// Plaintext unless useTLS (TronGrid's TLS is :443; its :50051 is plaintext); the API key is never logged.
func NewTronClient(address string, rps float64, useTLS bool, keyHeader, apiKey string) (*TronClient, error) {
	rateLimiter := grpcclient.NewRateLimitedInterceptor(rps)

	creds := insecure.NewCredentials()
	if useTLS {
		creds = credentials.NewTLS(&tls.Config{})
	}

	// grpc.WithUnaryInterceptor allows only one, so the two are chained.
	interceptors := make([]grpc.UnaryClientInterceptor, 0, 2)
	if apiKey != "" {
		interceptors = append(interceptors, APIKeyInterceptor(keyHeader, apiKey))
	}
	interceptors = append(interceptors, rateLimiter.UnaryClientInterceptor())

	conn, err := grpcclient.NewClient(address, grpc.WithTransportCredentials(creds),
		grpc.WithChainUnaryInterceptor(interceptors...))
	if err != nil {
		return nil, err
	}
	client := api_tronpb.NewWalletClient(conn)
	return &TronClient{client: client, conn: conn}, nil
}

// An empty header sends the key as DefaultAPIKeyHeader.
func APIKeyInterceptor(header, apiKey string) grpc.UnaryClientInterceptor {
	if header == "" {
		header = DefaultAPIKeyHeader
	}
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		ctx = metadata.AppendToOutgoingContext(ctx, header, apiKey)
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

// Each helper derives its timeout from the caller's context; do not add context-less forms.

func (c *TronClient) TransferContext(ctx context.Context, from, to *address.TronAddress, amount int64) (*api_tronpb.TransactionExtention, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return c.client.CreateTransaction2(ctx, &core_tronpb.TransferContract{
		OwnerAddress: from.Bytes(),
		ToAddress:    to.Bytes(),
		Amount:       amount,
	})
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

// Estimates and reads must use this: TriggerContract only assembles a transaction and reports energy_used 0.
func (c *TronClient) TriggerConstantContractContext(ctx context.Context, owner, contract *address.TronAddress, data string) (*api_tronpb.TransactionExtention, error) {
	dataBytes, _ := hex.DecodeString(data)
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return c.client.TriggerConstantContract(ctx, &core_tronpb.TriggerSmartContract{
		OwnerAddress:    owner.Bytes(),
		ContractAddress: contract.Bytes(),
		Data:            dataBytes,
	})
}

func (c *TronClient) GetNowBlockContext(ctx context.Context) (*api_tronpb.BlockExtention, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return c.client.GetNowBlock2(ctx, &api_tronpb.EmptyMessage{})
}

func (c *TronClient) GetBlockByNumContext(ctx context.Context, num int64) (*api_tronpb.BlockExtention, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return c.client.GetBlockByNum2(ctx, &api_tronpb.NumberMessage{Num: num})
}
