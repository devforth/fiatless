package treasuryreaders

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	trongrpc "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/grpc"
	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/grpcclient"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// The node's WalletSolidity service, which java-tron serves on a port of its own, and the full node's wallet, the
// only one that answers a balance at a block.
type TronSolidity struct {
	client api.WalletSolidityClient
	wallet api.WalletClient
	conn   *grpcclient.Conn
}

// As the wallet client: plaintext unless useTLS, the API key on every call, TRON_RPS as the ceiling; inner, such as the
// account's credit pacer, next to the call.
func DialTronSolidity(
	address string, rps float64, useTLS bool, keyHeader, apiKey string, wallet api.WalletClient,
	inner ...grpc.UnaryClientInterceptor,
) (*TronSolidity, error) {
	if wallet == nil {
		return nil, errors.New("the Tron custody reader needs the full node's wallet")
	}
	creds := insecure.NewCredentials()
	if useTLS {
		creds = credentials.NewTLS(&tls.Config{})
	}
	interceptors := []grpc.UnaryClientInterceptor{grpcclient.NewRateLimitedInterceptor(rps).UnaryClientInterceptor()}
	if apiKey != "" {
		interceptors = append(interceptors, trongrpc.APIKeyInterceptor(keyHeader, apiKey))
	}
	interceptors = append(interceptors, inner...)
	conn, err := grpcclient.NewClient(address, grpc.WithTransportCredentials(creds),
		grpc.WithChainUnaryInterceptor(interceptors...))
	if err != nil {
		return nil, fmt.Errorf("dial the Tron solidity node: %w", err)
	}
	return &TronSolidity{client: api.NewWalletSolidityClient(conn), wallet: wallet, conn: conn}, nil
}

// Closes the solidity channel only; the wallet belongs to the full node's client.
func (n *TronSolidity) Close() error { return n.conn.Close() }

func (n *TronSolidity) SolidifiedHead(ctx context.Context) (scan.Head, error) {
	block, err := n.client.GetNowBlock2(ctx, &api.EmptyMessage{})
	if err != nil {
		return scan.Head{}, err
	}
	raw := block.GetBlockHeader().GetRawData()
	number := raw.GetNumber()
	if raw == nil || number < 0 {
		return scan.Head{}, errors.New("the Tron solidity node returned no block")
	}
	hash, err := chainhash.Block(chainhash.Tron, hex.EncodeToString(block.GetBlockid()))
	if err != nil {
		return scan.Head{}, fmt.Errorf("the Tron solidified block's id: %w", err)
	}
	return scan.Head{Position: uint64(number), Hash: hash}, nil
}

// Spendable from the balance history at block at, which must equal the solidified account's; unbound, the solidified
// account's, where the node gives none there. An account the chain has not created yet holds nothing. Staked is
// frozen, delegated to others or unlocking, as solidified.
func (n *TronSolidity) Account(ctx context.Context, address string, at scan.Head) (TronAccount, error) {
	owner, err := tronaddress.NewTronAddressFromBase58(address)
	if err != nil {
		return TronAccount{}, err
	}
	id, err := hex.DecodeString(at.Hash)
	if err != nil {
		return TronAccount{}, fmt.Errorf("the Tron block %d's id: %w", at.Position, err)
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
	unbound := func(reason error) (TronAccount, error) {
		return TronAccount{Spendable: big.NewInt(account.GetBalance()), Staked: staked, Unbound: reason}, nil
	}
	answer, err := n.wallet.GetAccountBalance(ctx, &core.AccountBalanceRequest{
		AccountIdentifier: &core.AccountIdentifier{Address: owner.Bytes()},
		BlockIdentifier:   &core.BlockBalanceTrace_BlockIdentifier{Hash: id, Number: int64(at.Position)}, //nolint:gosec // G115: SolidifiedHead's non-negative int64
	})
	if err != nil {
		// A read the run cut is no answer: the node may hold the balance at the block.
		if ctx.Err() != nil {
			return TronAccount{}, err
		}
		return unbound(fmt.Errorf("read the Tron balance at block %d: %w", at.Position, err))
	}
	named := answer.GetBlockIdentifier()
	since, err := chainhash.Block(chainhash.Tron, hex.EncodeToString(named.GetHash()))
	sinceNumber := named.GetNumber()
	if err != nil || sinceNumber < 0 {
		// Their shape alone: the id is the node's bytes, of any size.
		return TronAccount{}, fmt.Errorf("the Tron balance at block %d names no block: number %d, an id of %d bytes",
			at.Position, sinceNumber, len(named.GetHash()))
	}
	if answer.GetBalance() != account.GetBalance() {
		mismatch := fmt.Errorf("the Tron balance at block %d is %d sun, the solidified account's %d sun",
			at.Position, answer.GetBalance(), account.GetBalance())
		// A node without storage.balance.history.lookup answers 0 at every block.
		if answer.GetBalance() == 0 {
			return unbound(mismatch)
		}
		return TronAccount{}, mismatch
	}
	return TronAccount{
		Spendable: big.NewInt(answer.GetBalance()), Staked: staked,
		Since: scan.Head{Position: uint64(sinceNumber), Hash: since},
	}, nil
}

// Spendable TRX in the solidified state, which names no block; an account the chain has not created holds nothing.
func (n *TronSolidity) SolidifiedBalance(ctx context.Context, address string) (*big.Int, error) {
	owner, err := tronaddress.NewTronAddressFromBase58(address)
	if err != nil {
		return nil, err
	}
	account, err := n.client.GetAccount(ctx, &core.Account{Address: owner.Bytes()})
	if err != nil {
		return nil, err
	}
	if account.GetBalance() < 0 {
		return nil, fmt.Errorf("the Tron node reported a negative balance for %s", address)
	}
	return big.NewInt(account.GetBalance()), nil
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
	words := out.GetConstantResult()
	if !out.GetResult().GetResult() || len(words) != 1 || len(words[0]) != 32 {
		// Its shape alone: the call's message is the node's text.
		return nil, fmt.Errorf("the TRC-20 balanceOf call gave no balance: succeeded %t, %d result(s), %d bytes",
			out.GetResult().GetResult(), len(words), len(bytes.Join(words, nil)))
	}
	return new(big.Int).SetBytes(words[0]), nil
}
