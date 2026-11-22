package solanaoutbound

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/token"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
)

// A token account supplied as the owner would derive an account nobody controls.
func TestTheDatabaseRefusesATokenAccountDestination(t *testing.T) {
	f := newSPLFixture(t)
	err := f.db.Exec(`
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at, requested_by,
			created_at, updated_at
		) VALUES (gen_random_uuid(), ?, ?, 2, 'treasury', 2.5, '2.5',
			'token_account', ?, 'normal', 'queued', 10, now(), 'solana-test',
			now(), now())`,
		f.blockchainID, f.assetID, destinationPubkey).Error
	assertPostgresRefusal(t, err, "23514", "withdrawals_destination_type_check")

	// Both owner spellings stay admissible: `address` generally, `wallet_owner` for a Solana token.
	for _, destinationType := range []string{"address", "wallet_owner"} {
		f.seedWithdrawalOf(t, f.assetID, 2, destinationPubkey, "1", destinationType)
	}
}

func TestSolanaSignsTheFullU64AtomicRange(t *testing.T) {
	// In the mint's six decimals, so a native (9) scaling cannot pass by accident.
	for name, atomic := range map[string]uint64{
		"one past MaxInt64": math.MaxInt64 + 1,
		"MaxUint64":         math.MaxUint64,
	} {
		t.Run(name, func(t *testing.T) {
			f := newSPLFixture(t)
			display := atomicToDisplay(atomic, splDecimals)
			f.replaceWithdrawal(t, display)
			f.credit(t, f.assetID, display)

			execution := f.claim(t)
			if execution.AmountAtomic != atomic {
				t.Fatalf("amount = %d, want %d", execution.AmountAtomic, atomic)
			}
			if _, err := f.store.PrepareSignedTransaction(context.Background(),
				execution.Lease, f.signer, f.splRequest(100_000, 100_100, 0)); err != nil {
				t.Fatalf("prepare a %s withdrawal: %v", name, err)
			}
			if f.signer.seen.Amount != atomic {
				t.Fatalf("signed amount = %d, want %d", f.signer.seen.Amount, atomic)
			}
			if got := f.intentScalar(t, "token_amount"); got != strconv.FormatUint(atomic, 10) {
				t.Fatalf("intent token_amount = %s, want %d", got, atomic)
			}
		})
	}
}

// Never via a float: these amounts exceed float64 precision.
func atomicToDisplay(atomic uint64, decimals int) string {
	digits := strconv.FormatUint(atomic, 10)
	if len(digits) <= decimals {
		digits = strings.Repeat("0", decimals-len(digits)+1) + digits
	}
	return digits[:len(digits)-decimals] + "." + digits[len(digits)-decimals:]
}

func TestAnUnsignableAmountIsParkedRatherThanSpun(t *testing.T) {
	f := newSPLFixture(t)
	// 18446744073709551616 atomic units at six decimals: one past a u64.
	f.replaceWithdrawal(t, "18446744073709.551616")

	_, err := f.store.Claim(context.Background(), "worker-1",
		[]uuid.UUID{f.blockchainID}, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "not a usable atomic amount") {
		t.Fatalf("claim of an unsignable amount = %v, want a refusal", err)
	}

	if got := f.scalar(t, `
		SELECT status || ' attempts=' || attempt_count::text || ' ' ||
		       COALESCE(last_error, '<nothing recorded>')
		  FROM withdrawals WHERE id = ?
	`, f.withdrawalID); got != "queued attempts=1 withdrawal_not_admitted_for_signing" {
		t.Fatalf("parked row = %q, want one counted attempt back in the queue", got)
	}
	if _, err := f.store.Claim(context.Background(), "worker-2",
		[]uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, ErrNoWork) {
		t.Fatalf("a parked withdrawal was claimable again at once: %v", err)
	}
}

// Answers by address: what accounts holds, nothing anywhere else; every read fails while err is set.
type byAddressRPC struct {
	RPC
	accounts map[solana.PublicKey]*solanarpc.Account
	err      error
}

func (r byAddressRPC) GetAccountInfoWithOpts(
	_ context.Context, account solana.PublicKey, _ *solanarpc.GetAccountInfoOpts,
) (*solanarpc.GetAccountInfoResult, error) {
	if r.err != nil {
		return nil, r.err
	}
	if found, ok := r.accounts[account]; ok {
		return &solanarpc.GetAccountInfoResult{Value: found}, nil
	}
	return nil, solanarpc.ErrNotFound
}

// Codex F06 (round 30): a customer's token account given as wallet_owner was never read, so the payout opened and paid
// the nested account derived from it, which only RecoverNested could empty. The owner is read first and must be a
// wallet: an account of either token program, or one holding data, is refused; a wallet, funded or not, is paid.
func TestAnOwnerThatIsNoWalletIsRefusedBeforeItsTokenAccountIsPriced(t *testing.T) {
	mint, customer := solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey()
	customerATA, err := AssociatedTokenAccount(customer.String(), mint.String())
	if err != nil {
		t.Fatal(err)
	}
	given := solana.MustPublicKeyFromBase58(customerATA)
	for name, test := range map[string]struct {
		account *solanarpc.Account
		refused string
	}{
		"the customer's own token account": {
			accountAt(solana.TokenProgramID, tokenAccountData(mint, customer, token.Initialized)), "TokenkegQ"},
		"a Token-2022 account": {
			accountAt(solana.Token2022ProgramID, tokenAccountData(mint, customer, token.Initialized)), "TokenzQd"},
		"another program's account holding data": {
			accountAt(solana.NewWallet().PublicKey(), make([]byte, 8)), "holding 8 bytes"},
		// The program alone decides: a node may render a token account's data empty.
		"a Token account holding no data":      {accountAt(solana.TokenProgramID, nil), "TokenkegQ"},
		"a Token-2022 account holding no data": {accountAt(solana.Token2022ProgramID, nil), "TokenzQd"},
		"a funded wallet":                      {fundedAddress(5_000_000, nil), ""},
		"a wallet nobody funded yet":           {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			accounts := map[solana.PublicKey]*solanarpc.Account{}
			if test.account != nil {
				accounts[given] = test.account
			}
			node, err := NewNodeRPC(byAddressRPC{accounts: accounts}, "")
			if err != nil {
				t.Fatal(err)
			}
			err = node.DestinationOwner(context.Background(), given.String())
			if test.refused == "" {
				if err != nil {
					t.Fatalf("a wallet as the owner was refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrDestinationAccountUnusable) || !strings.Contains(err.Error(), test.refused) {
				t.Fatalf("owner read = %v, want it refused as unusable naming %q", err, test.refused)
			}
		})
	}
	// An unanswered read is not the owner's fault: back-pressure, not a refusal.
	node, err := NewNodeRPC(byAddressRPC{err: errors.New("429 Too Many Requests")}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := node.DestinationOwner(context.Background(), given.String()); err == nil ||
		errors.Is(err, ErrDestinationAccountUnusable) {
		t.Fatalf("an unanswered owner read = %v, want a node error", err)
	}
}

// fakeNode, its owner read the real node's.
type ownerReadNode struct {
	*fakeNode
	owner *NodeRPC
}

func (n ownerReadNode) DestinationOwner(ctx context.Context, owner string) error {
	return n.owner.DestinationOwner(ctx, owner)
}

// The lane asks before it prices the token account: a token account named as the destination never reaches the rent.
func TestATokenPayoutToATokenAccountIsRefusedBeforeAnyRent(t *testing.T) {
	f := newSPLFixture(t)
	destination := solana.MustPublicKeyFromBase58(destinationPubkey)
	owner, err := NewNodeRPC(byAddressRPC{accounts: map[solana.PublicKey]*solanarpc.Account{
		destination: accountAt(solana.TokenProgramID, tokenAccountData(
			solana.MustPublicKeyFromBase58(f.mint), solana.NewWallet().PublicKey(), token.Initialized)),
	}}, "")
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(f.store, ownerReadNode{&fakeNode{}, owner}, f.signer, WorkerConfig{
		Owner: "worker-1", NetworkIDs: []uuid.UUID{f.blockchainID},
		LeaseDuration: time.Minute, FeeLamports: 5000,
		RetryDelay: time.Hour, ProviderID: "solana-rpc",
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}
	if err := worker.ProcessNext(context.Background()); !errors.Is(err, ErrDestinationAccountUnusable) ||
		!strings.Contains(err.Error(), "not a wallet") {
		t.Fatalf("cycle = %v, want the token account refused as the owner", err)
	}
	if got := f.scalar(t, `
		SELECT status || ' ' || COALESCE(last_error, '-') || ' ' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) || ' ' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, f.withdrawalID); got != "queued destination_token_account_unusable 0 0" {
		t.Fatalf("status last_error intents holds = %q, want it queued, named and nothing signed or held", got)
	}
}

func TestAnUnusableDestinationStopsTheLaneBeforeSigning(t *testing.T) {
	f := newSPLFixture(t)
	node := &fakeNode{rentErr: fmt.Errorf("%w: it is frozen", ErrDestinationAccountUnusable)}
	worker, err := NewWorker(f.store, node, f.signer, WorkerConfig{
		Owner: "worker-1", NetworkIDs: []uuid.UUID{f.blockchainID},
		LeaseDuration: time.Minute, FeeLamports: 5000,
		RetryDelay: time.Hour, ProviderID: "solana-rpc",
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}
	if err := worker.ProcessNext(context.Background()); !errors.Is(
		err, ErrDestinationAccountUnusable) {
		t.Fatalf("cycle = %v, want the unusable destination surfaced", err)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM signed_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "0" {
		t.Fatalf("signed intents = %s, want nothing signed for a frozen destination", got)
	}
	if got := f.scalar(t, `
		SELECT status || ' ' || COALESCE(last_error, '<nothing recorded>')
		  FROM withdrawals WHERE id = ?
	`, f.withdrawalID); got != "queued destination_token_account_unusable" {
		t.Fatalf("withdrawal = %q, want it queued and naming the unusable destination", got)
	}
}

func tokenAccountData(mint, owner solana.PublicKey, state token.AccountState) []byte {
	raw := make([]byte, tokenAccountSize)
	copy(raw[0:32], mint[:])
	copy(raw[32:64], owner[:])
	binary.LittleEndian.PutUint64(raw[64:72], 1_000_000) // amount held
	// [72:76] delegate COption tag = none, [76:108] delegate.
	raw[108] = byte(state)
	// [109:133] is_native, reserve, delegated amount, close authority: all none/zero.
	return raw
}

type fakeRPC struct {
	RPC
	account  *solanarpc.Account
	notFound bool
	rent     uint64
}

func (r *fakeRPC) GetAccountInfoWithOpts(
	context.Context, solana.PublicKey, *solanarpc.GetAccountInfoOpts,
) (*solanarpc.GetAccountInfoResult, error) {
	if r.notFound {
		return nil, solanarpc.ErrNotFound
	}
	return &solanarpc.GetAccountInfoResult{Value: r.account}, nil
}

func (r *fakeRPC) GetMinimumBalanceForRentExemption(
	context.Context, uint64, solanarpc.CommitmentType,
) (uint64, error) {
	return r.rent, nil
}

func accountAt(program solana.PublicKey, data []byte) *solanarpc.Account {
	return &solanarpc.Account{
		Owner: program,
		Data:  solanarpc.DataBytesOrJSONFromBytes(data),
	}
}

// Lamports anyone sent to the address before it was opened.
func fundedAddress(lamports uint64, data []byte) *solanarpc.Account {
	account := accountAt(solana.SystemProgramID, data)
	account.Lamports = lamports
	return account
}

func TestTheDestinationAccountPreflightReadsWhatIsActuallyThere(t *testing.T) {
	owner := solana.NewWallet().PublicKey()
	mint := solana.NewWallet().PublicKey()
	stranger := solana.NewWallet().PublicKey()

	for name, testCase := range map[string]struct {
		rpc     *fakeRPC
		rent    int64
		missing bool
		want    string
	}{
		"the right account, ready to receive": {
			rpc: &fakeRPC{account: accountAt(solana.TokenProgramID,
				tokenAccountData(mint, owner, token.Initialized))},
			rent: 0,
		},
		"absent, so it must be funded": {
			rpc:  &fakeRPC{notFound: true, rent: 2_039_280},
			rent: 2_039_280, missing: true,
		},
		// Round 22b: CreateIdempotent tops up what an outsider sent and opens it, so the payer owes the rest.
		"its address funded below the minimum": {
			rpc:  &fakeRPC{account: fundedAddress(890_880, nil), rent: 2_039_280},
			rent: 1_148_400, missing: true,
		},
		"its address funded past the minimum, opened for nothing": {
			rpc:  &fakeRPC{account: fundedAddress(5_000_000, nil), rent: 2_039_280},
			rent: 0, missing: true,
		},
		"a System account holding data, which the ATA program cannot allocate": {
			rpc:  &fakeRPC{account: fundedAddress(890_880, make([]byte, 8)), rent: 2_039_280},
			want: "not the SPL Token program",
		},
		"owned by Token-2022, whose transfer rules v1 does not implement": {
			rpc: &fakeRPC{account: accountAt(
				solana.MustPublicKeyFromBase58("TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"),
				tokenAccountData(mint, owner, token.Initialized))},
			want: "not the SPL Token program",
		},
		"holding a different mint": {
			rpc: &fakeRPC{account: accountAt(solana.TokenProgramID,
				tokenAccountData(stranger, owner, token.Initialized))},
			want: "it holds mint",
		},
		"owned by somebody else": {
			rpc: &fakeRPC{account: accountAt(solana.TokenProgramID,
				tokenAccountData(mint, stranger, token.Initialized))},
			want: "its token owner is",
		},
		"allocated but never initialized": {
			rpc: &fakeRPC{account: accountAt(solana.TokenProgramID,
				tokenAccountData(mint, owner, token.Uninitialized))},
			want: "not initialized",
		},
		"frozen by the mint's freeze authority": {
			rpc: &fakeRPC{account: accountAt(solana.TokenProgramID,
				tokenAccountData(mint, owner, token.Frozen))},
			want: "it is frozen",
		},
		"the right size for nothing at all": {
			rpc:  &fakeRPC{account: accountAt(solana.TokenProgramID, make([]byte, 64))},
			want: "not a 165-byte token account",
		},
	} {
		t.Run(name, func(t *testing.T) {
			node, err := NewNodeRPC(testCase.rpc, solanarpc.CommitmentFinalized)
			if err != nil {
				t.Fatal(err)
			}
			rent, missing, err := node.DestinationAccountRent(
				context.Background(), owner.String(), mint.String())
			if testCase.want == "" {
				if err != nil {
					t.Fatalf("preflight refused a usable destination: %v", err)
				}
				if rent != testCase.rent || missing != testCase.missing {
					t.Fatalf("rent = %d, missing %t; want %d, %t", rent, missing, testCase.rent, testCase.missing)
				}
				return
			}
			if !errors.Is(err, ErrDestinationAccountUnusable) ||
				!strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("preflight = %v, want an unusable-destination error containing %q",
					err, testCase.want)
			}
			if rent != 0 || missing {
				t.Fatalf("a refused destination priced rent at %d (missing %t)", rent, missing)
			}
		})
	}
}
