// Package solanaoutbound is Solana's durable withdrawal execution lane. A
// transaction commits to a recentBlockhash the cluster stops accepting after
// ~150 blocks (about a minute), and there is no nonce, so two signings are two
// includable transactions; the intent table's insert guard prevents the
// second. A failed send therefore stays in `signing` until the window closes
// and the intent is provably dead. Durable nonce accounts are out of scope.
package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"fiatless/internal/outbound"

	bin "github.com/gagliardetto/binary"
	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/token"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// SendOutcome is what a broadcast attempt established.
type SendOutcome = outbound.SendOutcome

const (
	SendAccepted  = outbound.SendAccepted
	SendRejected  = outbound.SendRejected
	SendAmbiguous = outbound.SendAmbiguous
)

// RPC is the slice of the node this lane needs. *solanarpc.Client satisfies it,
// so a signature drift in solana-go breaks the build rather than the wiring.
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
}

// tokenAccountSize is the fixed length of an SPL token account. The cluster is
// asked for its rent-exempt minimum because that moves with rent parameters.
const tokenAccountSize = 165

// maxRentLamports bounds what this lane accepts as rent (a token account's
// minimum is about 2_039_280); solana_transaction_intents_rent_lamports_check
// refuses more anyway.
const maxRentLamports = 100_000_000

var _ RPC = (*solanarpc.Client)(nil)

// BlockhashWindow is the expiry a signing commits to.
type BlockhashWindow struct {
	// Blockhash is base58, case significant.
	Blockhash string
	// LastValidBlockHeight is the height past which no validator accepts the
	// transaction. It comes from the same call as Blockhash.
	LastValidBlockHeight uint64
	// CurrentHeight is what the cluster reported when the window was taken.
	CurrentHeight uint64
}

// NodeRPC wraps the cluster client.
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

// Window reads the blockhash and its expiry, plus the current height.
func (n *NodeRPC) Window(ctx context.Context) (BlockhashWindow, error) {
	latest, err := n.rpc.GetLatestBlockhash(ctx, n.commitment)
	if err != nil {
		return BlockhashWindow{}, err
	}
	if latest == nil || latest.Value == nil {
		return BlockhashWindow{}, errors.New("Solana node returned no blockhash")
	}
	if latest.Value.LastValidBlockHeight == 0 {
		return BlockhashWindow{}, errors.New(
			"Solana node returned a blockhash with no expiry height")
	}
	height, err := n.rpc.GetBlockHeight(ctx, n.commitment)
	if err != nil {
		return BlockhashWindow{}, err
	}
	if height == 0 {
		return BlockhashWindow{}, errors.New("Solana node reported block height zero")
	}
	return BlockhashWindow{
		Blockhash:            latest.Value.Blockhash.String(),
		LastValidBlockHeight: latest.Value.LastValidBlockHeight,
		CurrentHeight:        height,
	}, nil
}

// BlockHeight is the cluster's current height, for deciding whether a window has closed.
func (n *NodeRPC) BlockHeight(ctx context.Context) (uint64, error) {
	return n.rpc.GetBlockHeight(ctx, n.commitment)
}

// noBlockRewards keeps the epoch-boundary rewards array out of a height read.
var noBlockRewards = false

// versionedTransactions admits transactions up to v1 (SIMD-0385), as the
// canonical source does; a header read carries no transactions, but the node
// is asked the same way everywhere.
var versionedTransactions = solanarpc.MaxSupportedTransactionVersion1

// BlockHeightAt is the block height of the block occupying one slot. Slots and
// heights are not convertible: a skipped slot advances the slot and not the
// height. Ingestion tracks slots (chain_blocks.position) while a blockhash
// expiry is a height, so recovery reads the height out of the block itself.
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

// ErrDestinationAccountUnusable means the destination's associated token
// account exists but cannot be transferred into; retrying cannot fix it.
var ErrDestinationAccountUnusable = errors.New("Solana destination token account is unusable")

// DestinationAccountRent is what funding the destination's associated token
// account costs this transaction, and zero when it already exists and is
// usable. A non-zero answer takes a ledger hold, so a node error is never
// flattened into zero: not knowing stops the withdrawal. The address is
// derived, so an occupant is not necessarily usable: a Token-2022 account, a
// different mint, a different owner, an uninitialised or a frozen account all
// fail here rather than on chain.
func (n *NodeRPC) DestinationAccountRent(
	ctx context.Context, owner, mint string,
) (int64, error) {
	address, err := AssociatedTokenAccount(owner, mint)
	if err != nil {
		return 0, err
	}
	info, err := n.rpc.GetAccountInfoWithOpts(ctx, solana.MustPublicKeyFromBase58(address),
		&solanarpc.GetAccountInfoOpts{Commitment: n.commitment})
	switch {
	case err == nil && info != nil && info.Value != nil:
		if err := checkTokenAccount(info.Value, owner, mint); err != nil {
			return 0, err
		}
		return 0, nil
	case err != nil && !errors.Is(err, solanarpc.ErrNotFound):
		return 0, fmt.Errorf("read the Solana destination token account: %w", err)
	}
	rent, err := n.rpc.GetMinimumBalanceForRentExemption(
		ctx, tokenAccountSize, n.commitment)
	if err != nil {
		return 0, fmt.Errorf("read the Solana rent-exempt minimum: %w", err)
	}
	if rent == 0 || rent > maxRentLamports {
		return 0, fmt.Errorf(
			"Solana node reported an unusable rent-exempt minimum of %d lamports", rent)
	}
	return int64(rent), nil
}

// checkTokenAccount refuses anything at the derived address that is not this
// owner's original-SPL account for this mint, ready to receive. The program is
// checked first: a Token-2022 account shares the first 165 bytes and decodes
// plausibly, but carries transfer rules this lane does not implement.
func checkTokenAccount(account *solanarpc.Account, owner, mint string) error {
	if account.Owner != solana.TokenProgramID {
		return fmt.Errorf("%w: it belongs to program %s, not the SPL Token program",
			ErrDestinationAccountUnusable, account.Owner)
	}
	if account.Data == nil {
		return fmt.Errorf("%w: the node returned no account data",
			ErrDestinationAccountUnusable)
	}
	raw := account.Data.GetBinary()
	if len(raw) != tokenAccountSize {
		return fmt.Errorf("%w: it is %d bytes, not a %d-byte token account",
			ErrDestinationAccountUnusable, len(raw), tokenAccountSize)
	}
	var decoded token.Account
	if err := bin.NewBinDecoder(raw).Decode(&decoded); err != nil {
		return fmt.Errorf("%w: its data does not decode as a token account: %v",
			ErrDestinationAccountUnusable, err)
	}
	// Compared as keys: base58 is case significant.
	expectedMint, err := solana.PublicKeyFromBase58(mint)
	if err != nil {
		return fmt.Errorf("%w: unusable mint %q: %v", ErrDestinationAccountUnusable, mint, err)
	}
	expectedOwner, err := solana.PublicKeyFromBase58(owner)
	if err != nil {
		return fmt.Errorf("%w: unusable owner %q: %v", ErrDestinationAccountUnusable, owner, err)
	}
	if decoded.Mint != expectedMint {
		return fmt.Errorf("%w: it holds mint %s, not %s",
			ErrDestinationAccountUnusable, decoded.Mint, expectedMint)
	}
	if decoded.Owner != expectedOwner {
		return fmt.Errorf("%w: its token owner is %s, not the destination %s",
			ErrDestinationAccountUnusable, decoded.Owner, expectedOwner)
	}
	switch decoded.State {
	case token.Initialized:
		return nil
	case token.Frozen:
		// The cluster would refuse the transfer after the fee and window were spent.
		return fmt.Errorf("%w: it is frozen", ErrDestinationAccountUnusable)
	default:
		return fmt.Errorf("%w: it is not initialized (state %d)",
			ErrDestinationAccountUnusable, decoded.State)
	}
}

// Send broadcasts a base64 transaction and classifies the answer. Rejected and
// ambiguous both leave the withdrawal in `signing` for the recovery loop to
// resolve by block height, so the classifier defaults to ambiguous. The one
// answer it must get right is "already processed": the transaction is in the
// ledger, and calling it a failure would let recovery sign a second payment.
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

// isAlreadyProcessed matches on the message: solana-go's structured preflight
// error varies by node version while this string is the protocol's own.
func isAlreadyProcessed(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "already processed") ||
		strings.Contains(message, "alreadyprocessed")
}
