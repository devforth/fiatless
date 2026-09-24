package treasuryreaders

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"

	"fiatless/internal/chainsync/scan"
	tronaddress "fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/chainhash"
	"fiatless/pkg/grpcclient"
	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// The node's WalletSolidity service, which java-tron serves on a port of its own.
type TronSolidity struct {
	client api.WalletSolidityClient
}

// As the wallet client: plaintext unless useTLS, the API key on every call, TRON_RPS as the ceiling.
func DialTronSolidity(address string, rps float64, useTLS bool, apiKey string) (*TronSolidity, error) {
	creds := insecure.NewCredentials()
	if useTLS {
		creds = credentials.NewTLS(&tls.Config{})
	}
	interceptors := []grpc.UnaryClientInterceptor{grpcclient.NewRateLimitedInterceptor(rps).UnaryClientInterceptor()}
	if apiKey != "" {
		interceptors = append(interceptors, func(ctx context.Context, method string, req, reply any,
			cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			return invoker(metadata.AppendToOutgoingContext(ctx, "TRON-PRO-API-KEY", apiKey), method, req, reply, cc,
				opts...)
		})
	}
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(creds),
		grpc.WithChainUnaryInterceptor(interceptors...))
	if err != nil {
		return nil, fmt.Errorf("dial the Tron solidity node: %w", err)
	}
	return &TronSolidity{client: api.NewWalletSolidityClient(conn)}, nil
}

func (n *TronSolidity) SolidifiedHead(ctx context.Context) (scan.Head, error) {
	block, err := n.client.GetNowBlock2(ctx, &api.EmptyMessage{})
	if err != nil {
		return scan.Head{}, err
	}
	raw := block.GetBlockHeader().GetRawData()
	if raw == nil || raw.GetNumber() < 0 {
		return scan.Head{}, errors.New("the Tron solidity node returned no block")
	}
	hash, err := chainhash.Block(chainhash.Tron, hex.EncodeToString(block.GetBlockid()))
	if err != nil {
		return scan.Head{}, fmt.Errorf("the Tron solidified block's id: %w", err)
	}
	return scan.Head{Position: uint64(raw.GetNumber()), Hash: hash}, nil
}

// An account the chain has not created yet holds nothing. Staked is frozen, delegated to others or unlocking.
func (n *TronSolidity) Account(ctx context.Context, address string) (TronAccount, error) {
	owner, err := tronaddress.NewTronAddressFromBase58(address)
	if err != nil {
		return TronAccount{}, err
	}
	account, err := n.client.GetAccount(ctx, &core.Account{Address: owner.Bytes()})
	if err != nil {
		return TronAccount{}, err
	}
	resource := account.GetAccountResource()
	stake := []int64{
		account.GetDelegatedFrozenV2BalanceForBandwidth(), resource.GetDelegatedFrozenV2BalanceForEnergy(),
		account.GetDelegatedFrozenBalanceForBandwidth(), resource.GetDelegatedFrozenBalanceForEnergy(),
		resource.GetFrozenBalanceForEnergy().GetFrozenBalance(), account.GetTronPower().GetFrozenBalance(),
	}
	for _, frozen := range account.GetFrozenV2() {
		stake = append(stake, frozen.GetAmount())
	}
	for _, unfreezing := range account.GetUnfrozenV2() {
		stake = append(stake, unfreezing.GetUnfreezeAmount())
	}
	for _, frozen := range account.GetFrozen() {
		stake = append(stake, frozen.GetFrozenBalance())
	}
	staked := new(big.Int)
	for _, sun := range stake {
		if sun < 0 {
			return TronAccount{}, fmt.Errorf("the Tron node reported a negative stake for %s: %d", address, sun)
		}
		staked.Add(staked, big.NewInt(sun))
	}
	return TronAccount{Spendable: big.NewInt(account.GetBalance()), Staked: staked}, nil
}

func (n *TronSolidity) TRC20Balance(ctx context.Context, contract, holder string) (*big.Int, error) {
	token, err := tronaddress.NewTronAddressFromBase58(contract)
	if err != nil {
		return nil, err
	}
	owner, err := tronaddress.NewTronAddressFromBase58(holder)
	if err != nil {
		return nil, err
	}
	// balanceOf(address): the word holds the 20 bytes after the 0x41 prefix.
	data := append([]byte{0x70, 0xa0, 0x82, 0x31}, make([]byte, 12)...)
	out, err := n.client.TriggerConstantContract(ctx, &core.TriggerSmartContract{
		OwnerAddress: owner.Bytes(), ContractAddress: token.Bytes(), Data: append(data, owner.Bytes()[1:]...),
	})
	if err != nil {
		return nil, err
	}
	// A reverted call still returns data, and anything but one word would invent a balance.
	if !out.GetResult().GetResult() || len(out.GetConstantResult()) != 1 || len(out.GetConstantResult()[0]) != 32 {
		return nil, fmt.Errorf("the TRC-20 balanceOf call gave no balance: %q", out.GetResult().GetMessage())
	}
	return new(big.Int).SetBytes(out.GetConstantResult()[0]), nil
}
