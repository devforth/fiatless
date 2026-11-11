// Package solanaoutbound signs Solana withdrawals; with no nonce, a failed send waits out its blockhash.
package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"fiatless/internal/outbound"

	bin "github.com/gagliardetto/binary"
	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/token"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
	"github.com/google/uuid"
)

type SendOutcome = outbound.SendOutcome

const (
	SendAccepted  = outbound.SendAccepted
	SendRejected  = outbound.SendRejected
	SendAmbiguous = outbound.SendAmbiguous
)

type RPC interface {
	GetLatestBlockhash(
		ctx context.Context, commitment solanarpc.CommitmentType,
	) (*solanarpc.GetLatestBlockhashResult, error)
	GetBlockHeight(ctx context.Context, commitment solanarpc.CommitmentType) (uint64, error)
	GetBlockWithOpts(
		ctx context.Context, slot uint64, opts *solanarpc.GetBlockOpts,
	) (*solanarpc.GetBlockResult, error)
	SendEncodedTransaction(ctx context.Context, encoded string) (solana.Signature, error)
	GetAccountInfoWithOpts(
		ctx context.Context, account solana.PublicKey, opts *solanarpc.GetAccountInfoOpts,
	) (*solanarpc.GetAccountInfoResult, error)
	GetMinimumBalanceForRentExemption(
		ctx context.Context, size uint64, commitment solanarpc.CommitmentType,
	) (uint64, error)
	GetBalance(
		ctx context.Context, account solana.PublicKey, commitment solanarpc.CommitmentType,
	) (*solanarpc.GetBalanceResult, error)
	SimulateRawTransactionWithOpts(
		ctx context.Context, transaction []byte, opts *solanarpc.SimulateTransactionOpts,
	) (*solanarpc.SimulateTransactionResponse, error)
}

const tokenAccountSize = 165

// JSON-RPC's own refusals of a request: an unknown method, or parameters the node will not take.
const (
	methodNotFound = -32601
	invalidParams  = -32602
)

const maxRentLamports = 100_000_000

var _ RPC = (*solanarpc.Client)(nil)

type BlockhashWindow struct {
	// Base58, case significant.
	Blockhash string
	// Past this height no validator accepts the transaction; read in the same call as Blockhash.
	LastValidBlockHeight uint64
	// The blockhash's own height, from the same answer: a second read could reach a backend a block behind.
	CurrentHeight uint64
}

type NodeRPC struct {
	rpc        RPC
	commitment solanarpc.CommitmentType
}

func NewNodeRPC(rpc RPC, commitment solanarpc.CommitmentType) (*NodeRPC, error) {
	if rpc == nil {
		return nil, errors.New("Solana outbound node requires an RPC client")
	}
	if commitment == "" {
		// Finalized: a blockhash from an unfinalized block can vanish in a fork.
		commitment = solanarpc.CommitmentFinalized
	}
	return &NodeRPC{rpc: rpc, commitment: commitment}, nil
}

func (n *NodeRPC) Window(ctx context.Context) (BlockhashWindow, error) {
	latest, err := n.rpc.GetLatestBlockhash(ctx, n.commitment)
	if err != nil {
		return BlockhashWindow{}, err
	}
	if latest == nil || latest.Value == nil {
		return BlockhashWindow{}, errors.New("Solana node returned no blockhash")
	}
	// The node answers its own block height plus 150 for the newest blockhash.
	if latest.Value.LastValidBlockHeight <= maxBlockhashWindow {
		return BlockhashWindow{}, errors.New(
			"Solana node returned a blockhash with no expiry height")
	}
	return BlockhashWindow{
		Blockhash:            latest.Value.Blockhash.String(),
		LastValidBlockHeight: latest.Value.LastValidBlockHeight,
		CurrentHeight:        latest.Value.LastValidBlockHeight - maxBlockhashWindow,
	}, nil
}

func (n *NodeRPC) BlockHeight(ctx context.Context) (uint64, error) {
	return n.rpc.GetBlockHeight(ctx, n.commitment)
}

// noBlockRewards keeps the epoch-boundary rewards array out of a height read.
var noBlockRewards = false

// Admits transactions up to v1 (SIMD-0385), matching the canonical source.
var versionedTransactions = solanarpc.MaxSupportedTransactionVersion1

// Slots and heights differ (a skipped slot advances only the slot); a blockhash expiry is a height.
func (n *NodeRPC) BlockHeightAt(ctx context.Context, slot uint64) (uint64, error) {
	block, err := n.rpc.GetBlockWithOpts(ctx, slot, &solanarpc.GetBlockOpts{
		Encoding:                       solana.EncodingBase64,
		Commitment:                     n.commitment,
		TransactionDetails:             solanarpc.TransactionDetailsNone,
		Rewards:                        &noBlockRewards,
		MaxSupportedTransactionVersion: &versionedTransactions,
	})
	if err != nil {
		return 0, err
	}
	if block == nil || block.BlockHeight == nil {
		return 0, fmt.Errorf("Solana slot %d reports no block height", slot)
	}
	return *block.BlockHeight, nil
}

// The destination token account exists but cannot receive; retrying cannot fix it.
var ErrDestinationAccountUnusable = errors.New("Solana destination token account is unusable")

// missing: CreateIdempotent must open the account; rent is what that charges now, the minimum less what the address
// holds, which bounds only an account we own: its owner can empty the address again. A node error is never flattened.
func (n *NodeRPC) DestinationAccountRent(
	ctx context.Context, owner, mint string,
) (rent int64, missing bool, err error) {
	address, err := AssociatedTokenAccount(owner, mint)
	if err != nil {
		return 0, false, err
	}
	info, err := n.rpc.GetAccountInfoWithOpts(ctx, solana.MustPublicKeyFromBase58(address),
		&solanarpc.GetAccountInfoOpts{Commitment: n.commitment})
	var funded uint64
	switch {
	case err == nil && info != nil && info.Value != nil && prefunded(info.Value):
		funded = info.Value.Lamports
	case err == nil && info != nil && info.Value != nil:
		if _, err := checkTokenAccount(info.Value, owner, mint); err != nil {
			return 0, false, err
		}
		return 0, false, nil
	case err != nil && !errors.Is(err, solanarpc.ErrNotFound):
		return 0, false, fmt.Errorf("read the Solana destination token account: %w", err)
	}
	minimum, err := n.rentExempt(ctx, tokenAccountSize)
	if err != nil {
		return 0, false, err
	}
	// The ATA program transfers only the shortfall: create_pda_account tops up what the address already holds.
	return int64(minimum - min(funded, minimum)), true, nil
}

// Lamports sent to an address nobody opened yet: the System program owns it and it holds no data.
func prefunded(account *solanarpc.Account) bool {
	return account.Owner == solana.SystemProgramID && account.Data != nil && len(account.Data.GetBinary()) == 0
}

// What the owner's associated account for mint can pay, atomic; one it cannot pay from, or none, holds nothing.
func (n *NodeRPC) TokenBalance(ctx context.Context, owner, mint string) (uint64, error) {
	address, err := AssociatedTokenAccount(owner, mint)
	if err != nil {
		return 0, err
	}
	info, err := n.rpc.GetAccountInfoWithOpts(ctx, solana.MustPublicKeyFromBase58(address),
		&solanarpc.GetAccountInfoOpts{Commitment: n.commitment})
	switch {
	case errors.Is(err, solanarpc.ErrNotFound), err == nil && (info == nil || info.Value == nil):
		return 0, nil
	case err != nil:
		return 0, fmt.Errorf("read the Solana treasury token account: %w", err)
	}
	account, err := checkTokenAccount(info.Value, owner, mint)
	if err != nil {
		return 0, nil
	}
	return account.Amount, nil
}

func (n *NodeRPC) rentExempt(ctx context.Context, size uint64) (uint64, error) {
	rent, err := n.rpc.GetMinimumBalanceForRentExemption(ctx, size, n.commitment)
	if err != nil {
		return 0, fmt.Errorf("read the Solana rent-exempt minimum: %w", err)
	}
	if rent == 0 || rent > maxRentLamports {
		return 0, fmt.Errorf(
			"Solana node reported an unusable rent-exempt minimum of %d lamports", rent)
	}
	return rent, nil
}

type TreasuryBalance struct {
	Lamports uint64
	// A payout may not leave the treasury below this: a rent-paying account is refused, fee burned.
	RentExemptLamports uint64
	// The most a token payout can add: creating the destination's token account.
	TokenAccountRentLamports uint64
	// Atomic, per SPL asset of a due payout, read beside it; an asset not read counts as none.
	Tokens map[uuid.UUID]uint64
}

func (n *NodeRPC) Treasury(ctx context.Context, address string) (TreasuryBalance, error) {
	key, err := solana.PublicKeyFromBase58(address)
	if err != nil {
		return TreasuryBalance{}, fmt.Errorf("unusable Solana treasury %q: %w", address, err)
	}
	balance, err := n.rpc.GetBalance(ctx, key, n.commitment)
	if err != nil {
		return TreasuryBalance{}, fmt.Errorf("read the Solana treasury balance: %w", err)
	}
	if balance == nil {
		return TreasuryBalance{}, errors.New("Solana node returned no treasury balance")
	}
	floor, err := n.rentExempt(ctx, 0)
	if err != nil {
		return TreasuryBalance{}, err
	}
	rent, err := n.rentExempt(ctx, tokenAccountSize)
	if err != nil {
		return TreasuryBalance{}, err
	}
	return TreasuryBalance{
		Lamports: balance.Value, RentExemptLamports: floor, TokenAccountRentLamports: rent,
	}, nil
}

// Program checked first: a Token-2022 account decodes plausibly but has transfer rules this lane lacks.
func checkTokenAccount(account *solanarpc.Account, owner, mint string) (token.Account, error) {
	if account.Owner != solana.TokenProgramID {
		return token.Account{}, fmt.Errorf("%w: it belongs to program %s, not the SPL Token program",
			ErrDestinationAccountUnusable, account.Owner)
	}
	if account.Data == nil {
		return token.Account{}, fmt.Errorf("%w: the node returned no account data",
			ErrDestinationAccountUnusable)
	}
	raw := account.Data.GetBinary()
	if len(raw) != tokenAccountSize {
		return token.Account{}, fmt.Errorf("%w: it is %d bytes, not a %d-byte token account",
			ErrDestinationAccountUnusable, len(raw), tokenAccountSize)
	}
	var decoded token.Account
	if err := bin.NewBinDecoder(raw).Decode(&decoded); err != nil {
		return token.Account{}, fmt.Errorf("%w: its data does not decode as a token account: %v",
			ErrDestinationAccountUnusable, err)
	}
	// Compared as keys: base58 is case significant.
	expectedMint, err := solana.PublicKeyFromBase58(mint)
	if err != nil {
		return token.Account{}, fmt.Errorf("%w: unusable mint %q: %v", ErrDestinationAccountUnusable, mint, err)
	}
	expectedOwner, err := solana.PublicKeyFromBase58(owner)
	if err != nil {
		return token.Account{}, fmt.Errorf("%w: unusable owner %q: %v", ErrDestinationAccountUnusable, owner, err)
	}
	if decoded.Mint != expectedMint {
		return token.Account{}, fmt.Errorf("%w: it holds mint %s, not %s",
			ErrDestinationAccountUnusable, decoded.Mint, expectedMint)
	}
	if decoded.Owner != expectedOwner {
		return token.Account{}, fmt.Errorf("%w: its token owner is %s, not the destination %s",
			ErrDestinationAccountUnusable, decoded.Owner, expectedOwner)
	}
	switch decoded.State {
	case token.Initialized:
		return decoded, nil
	case token.Frozen:
		return token.Account{}, fmt.Errorf("%w: it is frozen", ErrDestinationAccountUnusable)
	default:
		return token.Account{}, fmt.Errorf("%w: it is not initialized (state %d)",
			ErrDestinationAccountUnusable, decoded.State)
	}
}

// A node that will not run the dry run at all: the payout goes to the send unchecked, and no refusal clears.
var errNoDryRun = errors.New("the Solana node will not run the dry run")

// The node's dry run under a fresh blockhash: nil if it would succeed, else Solana's TransactionError.
func (n *NodeRPC) Simulate(ctx context.Context, transaction []byte) (any, error) {
	result, err := n.rpc.SimulateRawTransactionWithOpts(ctx, transaction, &solanarpc.SimulateTransactionOpts{
		Commitment: n.commitment, ReplaceRecentBlockhash: true,
	})
	var refused *jsonrpc.RPCError
	var status *jsonrpc.HTTPError
	// A proxy that withholds the method answers 403.
	if errors.As(err, &refused) && (refused.Code == methodNotFound || refused.Code == invalidParams) ||
		errors.As(err, &status) && status.Code == http.StatusForbidden {
		return nil, fmt.Errorf("%w: %w", errNoDryRun, err)
	}
	if err != nil {
		return nil, err
	}
	if result == nil || result.Value == nil {
		return nil, errors.New("Solana simulateTransaction answered no result")
	}
	return result.Value.Err, nil
}

// Defaults to ambiguous; "already processed" must count as accepted or recovery would sign a second payment.
func (n *NodeRPC) Send(ctx context.Context, encoded string) (SendOutcome, string, error) {
	signature, err := n.rpc.SendEncodedTransaction(ctx, encoded)
	if err == nil {
		return SendAccepted, signature.String(), nil
	}
	if isAlreadyProcessed(err) {
		return SendAccepted, "", nil
	}
	return SendAmbiguous, "", err
}

// Matched on the message: solana-go's structured error varies by node version.
func isAlreadyProcessed(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "already processed") ||
		strings.Contains(message, "alreadyprocessed")
}
