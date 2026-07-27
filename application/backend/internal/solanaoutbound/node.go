// Package solanaoutbound is Solana's durable withdrawal execution lane.
//
// # Solana has Tron's safety shape, not EVM's
//
// A Solana transaction commits to a recentBlockhash and the cluster rejects it
// once that blockhash ages out — roughly 150 blocks, about a minute. There is no
// nonce, so two signings commit to different blockhashes and are two
// INDEPENDENTLY INCLUDABLE transactions: the cluster will accept both and the
// withdrawal is paid twice. Nothing on chain prevents that, which is why
// migration 46's trigger is the thing that does.
//
// The consequence for this lane, and the way it differs from XRPL's: a failed
// send must NOT requeue immediately. With no sequence to reuse, an instant retry
// takes a fresh blockhash and creates a second live transaction. The withdrawal
// stays in `signing` until the window closes, and only then is the intent
// provably dead and a re-sign admitted. That is Tron's recovery loop, on a
// one-minute clock instead of hours.
//
// (Solana does offer durable nonce accounts, which would give it EVM's property
// too. Deliberately out of scope: a nonce account is a separate on-chain account
// to create, fund and advance, and the expiry alone already makes the lane safe.)
package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// SendOutcome is what a broadcast attempt established.
type SendOutcome string

const (
	SendAccepted  SendOutcome = "accepted"
	SendRejected  SendOutcome = "rejected"
	SendAmbiguous SendOutcome = "ambiguous"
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

// tokenAccountSize is the fixed length of an SPL token account. The
// rent-exempt minimum is a function of it, and the cluster is asked for that
// minimum rather than a constant being compiled in — it moves with the
// cluster's rent parameters, and funding an account short of it leaves the
// account subject to collection.
const tokenAccountSize = 165

// maxRentLamports bounds what this lane will accept as rent. A token account's
// rent-exempt minimum is about 2_039_280 lamports; a node answering with orders
// of magnitude more is a node this system should not be paying, and migration 59
// refuses the row anyway.
const maxRentLamports = 100_000_000

// Asserted rather than claimed. The comment above says *solanarpc.Client
// satisfies this; without the assertion that was just a hope, and an anonymous
// return type had already made it false.
var _ RPC = (*solanarpc.Client)(nil)

// BlockhashWindow is the expiry a signing commits to.
type BlockhashWindow struct {
	// Blockhash is base58 and CASE SIGNIFICANT.
	Blockhash string
	// LastValidBlockHeight is the height past which no validator will accept the
	// transaction. It comes from the SAME call as the blockhash so the two cannot
	// describe different moments.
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
		// Finalized: a blockhash from an unfinalized block can vanish in a fork,
		// and a transaction signed against it would be unlandable with no error
		// to say why.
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

// BlockHeight is the cluster's current height, used to decide whether a signed
// transaction's window has closed.
func (n *NodeRPC) BlockHeight(ctx context.Context) (uint64, error) {
	return n.rpc.GetBlockHeight(ctx, n.commitment)
}

// noBlockRewards keeps the inflation payout list out of a response read only
// for its height. On an epoch boundary that array is every vote account on the
// cluster.
var noBlockRewards = false

// versionedTransactions admits v0 transactions. Without it the node refuses any
// block containing one, and this call would fail on most of them.
var versionedTransactions uint64 = 0

// BlockHeightAt is the block height of the block occupying one slot.
//
// # Why this exists rather than arithmetic
//
// Solana counts two things and they are not convertible. Slots are allocated
// every ~400ms whether or not their leader produces, so a skipped slot advances
// the slot number and NOT the block height; the gap between the counters grows
// by every skip and never closes. Canonical ingestion tracks its progress in
// SLOTS — chain_blocks.position is a slot — while a blockhash expiry is stated
// in BLOCK HEIGHT. Recovery has to compare the two, and the only honest way to
// relate them is to read the height out of the block itself.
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

// DestinationAccountRent is what funding one destination's associated token
// account will cost this transaction, and ZERO when the account already exists.
//
// # Why an existing account must read as zero and never as "probably fine"
//
// The answer is not only an instruction, it is a LEDGER entry: a non-zero rent
// takes a hold and posts a debit against the treasury. Reporting rent for an
// account that already exists debits the project for money nothing spent, and
// reporting none for an account that does not exist funds it out of a balance
// nobody held.
//
// So a node error is never flattened into "no rent needed". Not knowing is a
// third answer, and it stops the withdrawal instead of guessing.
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
		// It exists and is funded. Creating it costs nothing.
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

// Send broadcasts a base64 transaction and classifies the answer.
//
// # Only ACCEPTED has to be right
//
// Rejected and ambiguous lead to the same place on this chain: the withdrawal
// stays in `signing` and the recovery loop resolves it by BLOCK HEIGHT, which is
// definitive in a way no error string is. So this classifier does not have to
// distinguish a preflight rejection from a lost connection, and it deliberately
// defaults to ambiguous rather than guessing.
//
// What it must never get wrong is "already processed": that means the
// transaction is in the ledger, the money moved, and calling it a failure would
// let the recovery loop retire an intent that actually landed and sign a second
// payment once the window closed.
func (n *NodeRPC) Send(ctx context.Context, encoded string) (SendOutcome, string, error) {
	signature, err := n.rpc.SendEncodedTransaction(ctx, encoded)
	if err == nil {
		return SendAccepted, signature.String(), nil
	}
	if isAlreadyProcessed(err) {
		// It is in the ledger. Treating this as a failure is the expensive
		// mistake — it would let recovery retire a landed transaction.
		return SendAccepted, "", nil
	}
	return SendAmbiguous, "", err
}

// isAlreadyProcessed recognises the cluster saying it already has this exact
// transaction.
//
// Matched on the message because solana-go surfaces the preflight result as a
// structured error whose shape varies by node version, while this string is
// stable in the protocol's own vocabulary.
func isAlreadyProcessed(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "already processed") ||
		strings.Contains(message, "alreadyprocessed")
}
