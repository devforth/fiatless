// Package solana adapts the Solana node's own account history to the wallet
// history sync engine: getSignaturesForAddress enumerates what a wallet has ever
// done, getTransaction says what each of those transactions moved.
//
// # Why there is no indexer here
//
// EVM needs Etherscan, Tron needs Tronscan and Bitcoin needs Esplora because a
// node of those chains cannot answer "what has this address ever done". A Solana
// validator can: it keeps a per-address signature index. So this source talks to
// the same RPC endpoint the block scanner already uses — no API key, no second
// trust domain. The price is one getTransaction per signature, because the
// signature list carries no balances, and that is what the page budget bounds.
//
// # Why this cannot reuse walletsync.MapTransfer
//
// MapTransfer models a transfer as a sender and a recipient. A Solana
// transaction has neither. SOL moves whenever any program invokes the system
// program — from an instruction, an inner instruction, a CPI several levels deep
// — and rent, rent refunds and account closures move it with no transfer
// instruction anywhere in the body. What the runtime does record is
// meta.preBalances and meta.postBalances: what every account was worth before
// and after. So, exactly like the Bitcoin source, this one reduces a transaction
// to a single NET signed movement for the wallet, which is the only number that
// is true.
//
// That is the same derivation internal/chainsync/solana's decoder performs on
// the same two arrays, for the same reason. Its Decode is not called here
// because it requires the containing block's hash, which getTransaction does not
// return — reusing it would cost a getBlock per signature and defeat the point
// of the signature index. Two pieces of it are therefore duplicated and marked
// where they appear: the account index space assembly, and the balance
// subtraction. Its NormalizeAddress is imported rather than re-derived, because
// a second opinion about what a Solana address looks like is precisely the bug
// that would make every predicate match nothing.
//
// # SPL tokens are deliberately NOT synced
//
// Half a token path is worse than none, and two things block a whole one:
//
//  1. This system's token catalogue has no SPL type at all (pkg/blockchains/
//     kernel declares NATIVE, ERC20, BEP20, TRC20, TRC10), so no (wallet, mint)
//     job matrix can be enumerated from the tokens table without a schema
//     change.
//  2. getSignaturesForAddress on a WALLET does not return an ordinary SPL
//     transfer into that wallet's associated token account. The account key of
//     such a transfer is the token account; the owner appears nowhere in the
//     message. A token stream must enumerate signatures of the ATA per mint —
//     and a Token-2022 mint derives a different ATA than the classic program —
//     then join back through pre/postTokenBalances.owner. Enumerating by wallet
//     would report zero deposits for a funded wallet and no error at all.
//
// One more thing that path will have to settle: pre-2022 token balance records
// carry no "owner" field. internal/chainsync/solana's decoder refuses such a
// record rather than guessing whose money it is, and a token stream here must be
// at least as strict.
package solana

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/models"
	"fiatless/internal/walletsync"
)

// ProviderSolanaRPC names this history provider in the durable cursor. The node
// is a distinct provider from any indexer: a cursor written against one
// pagination scheme must never be resumed against another's.
const ProviderSolanaRPC walletsync.Provider = "solana_rpc"

// StreamSolanaAccount is the single native-SOL history stream. There is
// deliberately no token stream — see the package comment.
const StreamSolanaAccount walletsync.Stream = "solana_account"

// nativeDecimals is fixed by the protocol: 1 SOL is 10^9 lamports. A
// misconfigured 6 would credit every deposit a thousandfold, so it is a constant
// and not a knob.
const nativeDecimals = 9

// maxSignaturePageSize is the RPC's own ceiling on getSignaturesForAddress.
const maxSignaturePageSize = 1000

// maxSupportedTransactionVersion admits versioned (v0) transactions. Omitting it
// makes the node REFUSE every address-lookup-table transaction, and those are
// now the majority of Solana traffic — the lane would error on most wallets
// instead of syncing them.
var maxSupportedTransactionVersion uint64 = 0

// Config bounds one FetchWindow call.
type Config struct {
	// PageSize is the getSignaturesForAddress limit; the RPC caps it at 1000.
	PageSize int
	// MaxPagesPerRun bounds one FetchWindow call so a wallet with years of
	// history cannot monopolise an engine cycle and starve every other wallet.
	// Every signature on a page costs a getTransaction, so PageSize *
	// MaxPagesPerRun is the real RPC budget per call, not just the page count.
	MaxPagesPerRun int
}

func (c Config) withDefaults() Config {
	if c.PageSize <= 0 || c.PageSize > maxSignaturePageSize {
		c.PageSize = 100
	}
	if c.MaxPagesPerRun <= 0 {
		c.MaxPagesPerRun = 4
	}
	return c
}

// History is the slice of the Solana RPC this source needs. Narrowing it keeps
// the tests free of HTTP without a mock framework; *rpc.Client satisfies it
// directly, so a signature drift in solana-go breaks the build rather than the
// wiring.
type History interface {
	GetSignaturesForAddressWithOpts(
		ctx context.Context,
		account solanago.PublicKey,
		opts *solanarpc.GetSignaturesForAddressOpts,
	) ([]*solanarpc.TransactionSignature, error)
	GetTransaction(
		ctx context.Context,
		signature solanago.Signature,
		opts *solanarpc.GetTransactionOpts,
	) (*solanarpc.GetTransactionResult, error)
}

var _ History = (*solanarpc.Client)(nil)

type Source struct {
	blockchainID  uuid.UUID
	nativeTokenID uuid.UUID
	addresses     func() ([]string, error)
	client        History
	config        Config
}

func NewSource(
	blockchainID uuid.UUID,
	nativeTokenID uuid.UUID,
	addresses func() ([]string, error),
	client History,
	config Config,
) (*Source, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("solana wallet sync requires a blockchain ID")
	}
	if nativeTokenID == uuid.Nil {
		return nil, errors.New("solana wallet sync requires the native token ID")
	}
	if addresses == nil || client == nil {
		return nil, errors.New("solana wallet sync requires an address source and a client")
	}
	return &Source{
		blockchainID: blockchainID, nativeTokenID: nativeTokenID,
		addresses: addresses, client: client, config: config.withDefaults(),
	}, nil
}

func (s *Source) Provider() walletsync.Provider { return ProviderSolanaRPC }
func (s *Source) BlockchainID() uuid.UUID       { return s.blockchainID }

// Jobs enumerates one stream per wallet address.
//
// An address that is not the canonical base58 spelling of a 32-byte key can
// never equal an account key the node reports, so its stream would fetch forever
// and find nothing — the silent failure this project pays the most for. Such an
// address is refused loudly here instead. The canonical form is only compared,
// never substituted: the ledger address doubles as the dedup identity, so the
// row must carry exactly the spelling the block scanner writes.
func (s *Source) Jobs(context.Context) ([]walletsync.StreamJob, error) {
	addresses, err := s.addresses()
	if err != nil {
		return nil, fmt.Errorf("list solana wallet addresses: %w", err)
	}
	jobs := make([]walletsync.StreamJob, 0, len(addresses))
	for _, address := range addresses {
		trimmed := strings.TrimSpace(address)
		if trimmed == "" {
			continue
		}
		canonical, err := chainsolana.NormalizeAddress(trimmed)
		if err != nil {
			return nil, fmt.Errorf("solana wallet address %q: %w", trimmed, err)
		}
		if canonical != trimmed {
			return nil, fmt.Errorf(
				"solana wallet address %q is stored in a spelling no account key equals (canonical %q)",
				trimmed, canonical)
		}
		jobs = append(jobs, walletsync.StreamJob{
			Stream:        StreamSolanaAccount,
			WalletAddress: trimmed,
			TokenID:       s.nativeTokenID,
			TokenDecimals: nativeDecimals,
		})
	}
	return jobs, nil
}

// FetchWindow walks one address's finalized history from the cursor.
//
// # Direction
//
// getSignaturesForAddress is NEWEST FIRST and pages backwards through "before",
// while the engine's cursor is a forward-only resume point. The two are
// reconciled the way the Tron source reconciles Tronscan: the cursor's LastTxID
// is a HIGH-WATER signature — everything at or newer than it is already
// recorded — and it is promoted only when a backward walk reaches the bottom.
// Committing the newest signature before that would make the next run's "until"
// stop immediately and skip every older transaction, silently, forever.
//
// Where an unfinished walk had got to rides in the page token, so a fresh
// wallet's backfill resumes at the right depth instead of re-reading the newest
// page on every window. (This is the one thing NOT copied from the Bitcoin
// source, whose cursor is the OLDEST transaction it has walked past: once that
// backfill completes, every later call asks for transactions older than the
// oldest and the lane is permanently blind to new ones.)
//
// "until" is what makes a resumed run cheap: it bounds the walk at the
// high-water signature instead of re-reading all history down to the address's
// first transaction.
func (s *Source) FetchWindow(
	ctx context.Context, job walletsync.StreamJob, cursor walletsync.Cursor,
) (walletsync.WindowResult, error) {
	if job.Stream != StreamSolanaAccount {
		return walletsync.WindowResult{}, fmt.Errorf(
			"solana wallet sync cannot serve stream %q", job.Stream)
	}
	wallet, err := solanago.PublicKeyFromBase58(job.WalletAddress)
	if err != nil {
		return walletsync.WindowResult{}, fmt.Errorf(
			"solana wallet address %q: %w", job.WalletAddress, err)
	}
	var highWater solanago.Signature
	if cursor.LastTxID != nil && strings.TrimSpace(*cursor.LastTxID) != "" {
		if highWater, err = solanago.SignatureFromBase58(*cursor.LastTxID); err != nil {
			return walletsync.WindowResult{}, fmt.Errorf(
				"solana cursor signature %q: %w", *cursor.LastTxID, err)
		}
	}
	before, pendingNewest, err := parseToken(cursor.LastPageToken)
	if err != nil {
		return walletsync.WindowResult{}, err
	}

	limit := s.config.PageSize
	var movements []walletsync.Movement
	done := false
	for page := 0; page < s.config.MaxPagesPerRun; page++ {
		signatures, err := s.client.GetSignaturesForAddressWithOpts(ctx, wallet,
			&solanarpc.GetSignaturesForAddressOpts{
				Limit:  &limit,
				Before: before,
				Until:  highWater,
				// Finalized, not confirmed: history sync writes are not
				// conditional on a later re-check, so a transaction that was
				// merely confirmed and then dropped would leave a credit with no
				// chain behind it.
				Commitment: solanarpc.CommitmentFinalized,
			})
		if err != nil {
			return walletsync.WindowResult{}, fmt.Errorf(
				"list solana signatures for %s: %w", job.WalletAddress, err)
		}
		if len(signatures) == 0 {
			done = true
			break
		}
		for _, entry := range signatures {
			if entry == nil || entry.Signature.IsZero() {
				// A zero signature would leave "before" unset, and the walk would
				// re-read the newest page until the page budget ran out — on every
				// run, forever.
				return walletsync.WindowResult{}, fmt.Errorf(
					"solana node listed an empty signature for %s", job.WalletAddress)
			}
			before = entry.Signature
			if entry.ConfirmationStatus != "" &&
				entry.ConfirmationStatus != solanarpc.ConfirmationStatusFinalized {
				// Skipped WITHOUT becoming the high-water mark, so the next run
				// walks over it again once it finalizes. Marking it consumed here
				// would drop the transaction permanently.
				//
				// Everything ALREADY accepted in this drain is newer than this
				// signature, so promoting any of it would put the high-water
				// above a signature that still has to be re-read — and "until"
				// would never return it again. Dropping the candidate caps the
				// high-water below this entry; the next accepted (older)
				// signature becomes the new candidate. Lowering a high-water only
				// ever costs a re-walk, raising one past unread history loses it.
				//
				// Under a node that honours Commitment this branch is dead, and
				// under one that does not, confirmation status is supposed to be
				// monotonic with slot so an unfinalized entry should only ever be
				// at the top. "Supposed to" is not an invariant worth a silent
				// permanent row loss.
				pendingNewest = solanago.Signature{}
				continue
			}
			movement, ok, err := s.movement(ctx, job, entry)
			if err != nil {
				return walletsync.WindowResult{}, err
			}
			if ok {
				movements = append(movements, movement)
			}
			// Newest-first, so the first signature accepted in a drain is its
			// newest, and it is the only candidate for the high-water mark.
			if pendingNewest.IsZero() {
				pendingNewest = entry.Signature
			}
		}
		// A short page means the node's index has nothing further below, or
		// "until" cut the walk off at already-synced history. Either way this
		// stream is caught up.
		if len(signatures) < limit {
			done = true
			break
		}
	}

	next := cursor
	if done {
		if !pendingNewest.IsZero() {
			newest := pendingNewest.String()
			next.LastTxID = &newest
		}
		next.LastPageToken = freshToken()
	} else {
		// Mid-walk: LastTxID is left exactly as it was. Advancing it now would
		// declare everything below the current position synced when it is not.
		next.LastPageToken = formatToken(before, pendingNewest)
	}
	return walletsync.WindowResult{Movements: movements, Next: next, Done: done}, nil
}

// movement reduces one transaction to the wallet's NET signed lamport change.
//
// The second return reports whether the wallet moved at all: a transaction is
// indexed under every account it names, and most of those accounts are read-only
// references whose balance did not change. A zero movement is not a ledger entry.
func (s *Source) movement(
	ctx context.Context, job walletsync.StreamJob, entry *solanarpc.TransactionSignature,
) (walletsync.Movement, bool, error) {
	result, err := s.client.GetTransaction(ctx, entry.Signature, &solanarpc.GetTransactionOpts{
		Encoding:                       solanago.EncodingBase64,
		Commitment:                     solanarpc.CommitmentFinalized,
		MaxSupportedTransactionVersion: &maxSupportedTransactionVersion,
	})
	if err != nil {
		return walletsync.Movement{}, false, fmt.Errorf(
			"read solana transaction %s: %w", entry.Signature, err)
	}
	if result == nil || result.Meta == nil || result.Transaction == nil {
		// Refused rather than treated as "nothing moved": a transaction without
		// metadata has unknowable balance changes, and unknowable is not zero.
		return walletsync.Movement{}, false, fmt.Errorf(
			"solana transaction %s came back without metadata", entry.Signature)
	}
	transaction, err := result.Transaction.GetTransaction()
	if err != nil {
		return walletsync.Movement{}, false, fmt.Errorf(
			"decode solana transaction %s: %w", entry.Signature, err)
	}
	if transaction == nil {
		return walletsync.Movement{}, false, fmt.Errorf(
			"solana transaction %s came back with no message", entry.Signature)
	}

	meta := result.Meta
	keys := accountKeySpace(transaction, meta)
	// Strict equality is the guard that makes a v0 transaction safe. A key list
	// shorter than the balance arrays means the lookup-table accounts were left
	// out, and every delta past the static keys would then be read against the
	// wrong address.
	if len(meta.PreBalances) != len(keys) || len(meta.PostBalances) != len(keys) {
		return walletsync.Movement{}, false, fmt.Errorf(
			"solana transaction %s: balance arrays (%d pre, %d post) do not span its %d account keys",
			entry.Signature, len(meta.PreBalances), len(meta.PostBalances), len(keys))
	}

	// Byte-for-byte comparison against the node's own base58 spelling. Nothing is
	// case-folded: base58 is case-significant, and a folded address equals no
	// real key, so the predicate would match nothing and report a funded wallet
	// as empty. Every slot is summed rather than the first match taken — if a
	// source ever presented one address in two slots, only the sum is its true
	// change.
	delta := big.NewInt(0)
	feePayer := false
	present := false
	for index, key := range keys {
		if key != job.WalletAddress {
			continue
		}
		present = true
		// Account 0 is the fee payer; nothing else about the transaction says so.
		if index == 0 {
			feePayer = true
		}
		delta.Add(delta, new(big.Int).Sub(
			new(big.Int).SetUint64(meta.PostBalances[index]),
			new(big.Int).SetUint64(meta.PreBalances[index]),
		))
	}
	if !present {
		// The node indexed this signature under the wallet, so the wallet is in
		// the index space the node built. Not finding it means the space
		// assembled here disagrees with that one, which would make an unknown
		// number of transactions decode as "nothing moved".
		return walletsync.Movement{}, false, fmt.Errorf(
			"solana transaction %s is indexed under %s but names no such account key",
			entry.Signature, job.WalletAddress)
	}
	if delta.Sign() == 0 {
		return walletsync.Movement{}, false, nil
	}

	// The fee is ALREADY INSIDE delta when the wallet paid it — it is part of the
	// balance change the runtime recorded for account 0. It is carried here as
	// metadata and never subtracted out, because the ledger balance is
	// SUM(amount) and that sum has to equal the chain's balance. Subtracting it
	// would understate every fee-paying wallet by exactly the fee; adding it as a
	// second row would double count it. This is the Bitcoin source's convention
	// (a spend's net is fee-inclusive, and the fee rides alongside), and it is
	// also what the live Solana block scanner writes into this same table
	// (internal/tasks/solana records the raw pre/post delta), so the two agree
	// on the dedup identity instead of writing the same money twice.
	//
	// It is NOT the canonical decoder's convention, which subtracts the fee out
	// of account 0 and re-emits it as its own effect — because there the balance
	// is the SUM of all effects, so the fee has to be one of them. Both put the
	// fee in exactly once; they differ only in how many rows there are to put it in.
	fee := decimal.Zero
	if feePayer {
		fee = decimal.NewFromBigInt(new(big.Int).SetUint64(meta.Fee), -nativeDecimals)
	}

	// Signed by the net, not by "did we pay the fee": a wallet that paid the fee
	// and still came out ahead received money, and Amount is what the ledger reads.
	movementType := models.TransactionTypeDeposit
	if delta.Sign() < 0 {
		movementType = models.TransactionTypeWithdraw
	}

	var blockTime *time.Time
	if result.BlockTime != nil && *result.BlockTime > 0 {
		stamp := time.Unix(int64(*result.BlockTime), 0).UTC()
		blockTime = &stamp
	}

	return walletsync.Movement{
		// base58, NOT the 0x-hex spelling internal/chainsync/solana normalizes to.
		// Those are two different tables with two different identity spaces: this
		// one dedupes against the live scanner writing transactions.tx_id, which
		// writes Signatures[0].String(). Writing hex here would give one
		// transaction two identities in one table and double every balance.
		TxID:          entry.Signature.String(),
		TokenID:       job.TokenID,
		LedgerAddress: job.WalletAddress,
		Amount:        decimal.NewFromBigInt(delta, -nativeDecimals),
		Fee:           fee,
		Type:          movementType,
		BlockTime:     blockTime,
	}, true, nil
}

// accountKeySpace rebuilds the index space the balance arrays are addressed by:
// the message's static keys, then the address-lookup-table addresses the runtime
// resolved, writable before readonly.
//
// This duplicates the unexported accountKeySpace in internal/chainsync/solana,
// which cannot be exported without editing a package this lane does not own. The
// ordering is a property of the runtime, not a heuristic, so there is no second
// interpretation to drift into — but it is the correctness point of the whole
// source: indexing the balance arrays with static keys alone (as the legacy
// Solana block scanner does) attributes a lookup-table account's delta to the
// wrong address, or runs off the end of the shorter slice.
func accountKeySpace(
	transaction *solanago.Transaction, meta *solanarpc.TransactionMeta,
) []string {
	keys := make([]string, 0,
		len(transaction.Message.AccountKeys)+
			len(meta.LoadedAddresses.Writable)+len(meta.LoadedAddresses.ReadOnly))
	for _, key := range transaction.Message.AccountKeys {
		keys = append(keys, key.String())
	}
	for _, key := range meta.LoadedAddresses.Writable {
		keys = append(keys, key.String())
	}
	for _, key := range meta.LoadedAddresses.ReadOnly {
		keys = append(keys, key.String())
	}
	return keys
}

// Drain token: "<before>|<pendingNewest>", both base58 signatures. "|" is not in
// the base58 alphabet, so it cannot occur inside either half. before is where the
// backward walk resumes; pendingNewest is the newest signature accepted since the
// walk began, held until the walk reaches the bottom and it can be promoted to
// the cursor's high-water mark. freshToken ("|") means no walk is in progress.

func freshToken() *string { return formatToken(solanago.Signature{}, solanago.Signature{}) }

func formatToken(before, pendingNewest solanago.Signature) *string {
	token := signatureText(before) + "|" + signatureText(pendingNewest)
	return &token
}

func signatureText(signature solanago.Signature) string {
	if signature.IsZero() {
		return ""
	}
	return signature.String()
}

// parseToken refuses a malformed token rather than restarting the walk from the
// top. Only this source writes it, so garbage means a bug, and a silent restart
// would hide it behind an unbounded re-read of history.
func parseToken(token *string) (before, pendingNewest solanago.Signature, err error) {
	if token == nil || *token == "" {
		return before, pendingNewest, nil
	}
	head, tail, found := strings.Cut(*token, "|")
	if !found {
		return before, pendingNewest, fmt.Errorf("malformed solana sync page token %q", *token)
	}
	if head != "" {
		if before, err = solanago.SignatureFromBase58(head); err != nil {
			return before, pendingNewest, fmt.Errorf(
				"solana sync page token resume signature %q: %w", head, err)
		}
	}
	if tail != "" {
		if pendingNewest, err = solanago.SignatureFromBase58(tail); err != nil {
			return before, pendingNewest, fmt.Errorf(
				"solana sync page token pending signature %q: %w", tail, err)
		}
	}
	return before, pendingNewest, nil
}
