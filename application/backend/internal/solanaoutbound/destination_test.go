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

// TestTheDatabaseRefusesATokenAccountDestination.
//
// The API used to promise `destination.type=token_account`: "this address is
// already the derived token account, send straight to it". Nothing downstream
// ever read the discriminator — the outbound loader derives the associated
// token account from (destination_address, mint) unconditionally — so an address
// supplied as a token account became the OWNER SEED of a different derivation,
// and the tokens landed in the associated token account OF a token account. That
// address is one nobody named and nobody controls.
//
// Every other check still passes on that path, which is why the refusal has to
// be the schema rather than a validator: the address is a valid 32-byte key, the
// mint is allowlisted, the signer re-derives and agrees with itself, and the
// cluster happily creates the account and credits it.
func TestTheDatabaseRefusesATokenAccountDestination(t *testing.T) {
	f := newSPLFixture(t)
	err := f.db.Exec(`
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at, requested_by,
			created_at, updated_at
		) VALUES (gen_random_uuid(), ?, ?, ?, 2, 'treasury', 2.5, '2.5',
			'token_account', ?, 'normal', 'queued', 10, now(), 'solana-test',
			now(), now())`,
		defaultProjectID, f.blockchainID, f.assetID, destinationPubkey).Error
	assertPostgresRefusal(t, err, "23514", "withdrawals_destination_type_check")

	// The two owner spellings both remain admissible: `address` for native SOL
	// and everything on the other chains, `wallet_owner` for a Solana token.
	for _, destinationType := range []string{"address", "wallet_owner"} {
		f.seedWithdrawalOf(t, f.assetID, 2, destinationPubkey, "1", destinationType)
	}
}

// TestSolanaSignsTheFullU64AtomicRange.
//
// The store used to refuse any atomic amount that did not fit an int64, half of
// what the protocol states. The justification was about LAMPORTS — a u64 of them
// is eighteen times the supply of SOL — and it does not transfer to tokens: an
// SPL mint's decimals is a u8 and its supply is its own business, and migration
// 59's CHECK admits `token_amount <= u64max` precisely because that is the
// protocol's width.
//
// The failure was not merely a refusal, either. Claim loads inside its own
// claiming transaction, so the error rolled the claim back — attempt_count and
// all — and the withdrawal was re-claimed, re-failed and re-rolled-back forever.
func TestSolanaSignsTheFullU64AtomicRange(t *testing.T) {
	// Stated in the mint's own six decimals, so the fixture cannot pass by
	// accident on a native scaling.
	for name, atomic := range map[string]uint64{
		"one past MaxInt64": math.MaxInt64 + 1,
		"MaxUint64":         math.MaxUint64,
	} {
		t.Run(name, func(t *testing.T) {
			f := newSPLFixture(t)
			display := atomicToDisplay(atomic, splDecimals)
			f.replaceWithdrawal(t, display)
			// Funded for real. The hold is refused unless the confirmed balance
			// covers it, and a hardcoded balance would prove nothing about the
			// amount actually being carried.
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
			// And the durable intent carries it exactly, not a truncation.
			if got := f.intentScalar(t, "token_amount"); got != strconv.FormatUint(atomic, 10) {
				t.Fatalf("intent token_amount = %s, want %d", got, atomic)
			}
		})
	}
}

// atomicToDisplay writes an atomic integer as the display amount the withdrawal
// row carries, without ever building the value in a float.
func atomicToDisplay(atomic uint64, decimals int) string {
	digits := strconv.FormatUint(atomic, 10)
	if len(digits) <= decimals {
		digits = strings.Repeat("0", decimals-len(digits)+1) + digits
	}
	return digits[:len(digits)-decimals] + "." + digits[len(digits)-decimals:]
}

// TestAnUnsignableAmountIsParkedRatherThanSpun.
//
// One past a u64 is genuinely unsignable: a Solana instruction carries a u64 and
// nothing wider exists to put in it. So this is still refused — but DURABLY.
// Rolling the claim back would restore the row to exactly the state it was
// claimed from, and the same withdrawal would be claimed again on the very next
// cycle, forever, never exhausting its attempts and starving everything queued
// behind it.
func TestAnUnsignableAmountIsParkedRatherThanSpun(t *testing.T) {
	f := newSPLFixture(t)
	// 18446744073709551616 atomic units at six decimals: one past a u64.
	f.replaceWithdrawal(t, "18446744073709.551616")

	_, err := f.store.Claim(context.Background(), "worker-1",
		[]uuid.UUID{f.blockchainID}, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "not a usable atomic amount") {
		t.Fatalf("claim of an unsignable amount = %v, want a refusal", err)
	}

	// The claim COMMITTED: the attempt is counted, the row is back in the queue
	// behind a delay, and the reason is legible.
	if got := f.scalar(t, `
		SELECT status || ' attempts=' || attempt_count::text || ' ' ||
		       COALESCE(last_error, '<nothing recorded>')
		  FROM withdrawals WHERE id = ?
	`, f.withdrawalID); got != "queued attempts=1 withdrawal_not_admitted_for_signing" {
		t.Fatalf("parked row = %q, want one counted attempt back in the queue", got)
	}
	// And it is not immediately re-claimable, so the lane does not spin on it.
	if _, err := f.store.Claim(context.Background(), "worker-2",
		[]uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, ErrNoWork) {
		t.Fatalf("a parked withdrawal was claimable again at once: %v", err)
	}
}

// TestAnUnusableDestinationStopsTheLaneBeforeSigning.
//
// The preflight only matters if it runs BEFORE the signature. The fake node
// below refuses to answer any other question, so a lane that took a blockhash
// first or signed anyway fails here rather than in review — and the withdrawal
// is left saying which of the two destination problems it hit.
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

// ── The destination account preflight ──────────────────────────────────────

// tokenAccountData is the original SPL token account layout, written out rather
// than produced by a helper so the offsets this lane depends on are visible.
func tokenAccountData(mint, owner solana.PublicKey, state token.AccountState) []byte {
	raw := make([]byte, tokenAccountSize)
	copy(raw[0:32], mint[:])
	copy(raw[32:64], owner[:])
	binary.LittleEndian.PutUint64(raw[64:72], 1_000_000) // amount held
	// [72:76] delegate COption tag = none, [76:108] delegate.
	raw[108] = byte(state)
	// [109:113] is_native COption tag = none, [113:121] reserve.
	// [121:129] delegated amount, [129:133] close-authority tag = none.
	return raw
}

// fakeRPC answers the two calls the preflight makes and nothing else.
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

// TestTheDestinationAccountPreflightReadsWhatIsActuallyThere.
//
// The address is DERIVED, so finding something at it proves only that it is
// occupied. Existence was the entire old check, and every case below is a way
// for the derivation to be occupied by something the transfer must not touch.
func TestTheDestinationAccountPreflightReadsWhatIsActuallyThere(t *testing.T) {
	owner := solana.NewWallet().PublicKey()
	mint := solana.NewWallet().PublicKey()
	stranger := solana.NewWallet().PublicKey()

	for name, testCase := range map[string]struct {
		rpc  *fakeRPC
		rent int64
		want string
	}{
		"the right account, ready to receive": {
			rpc: &fakeRPC{account: accountAt(solana.TokenProgramID,
				tokenAccountData(mint, owner, token.Initialized))},
			rent: 0,
		},
		"absent, so it must be funded": {
			rpc:  &fakeRPC{notFound: true, rent: 2_039_280},
			rent: 2_039_280,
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
			rent, err := node.DestinationAccountRent(
				context.Background(), owner.String(), mint.String())
			if testCase.want == "" {
				if err != nil {
					t.Fatalf("preflight refused a usable destination: %v", err)
				}
				if rent != testCase.rent {
					t.Fatalf("rent = %d, want %d", rent, testCase.rent)
				}
				return
			}
			if !errors.Is(err, ErrDestinationAccountUnusable) ||
				!strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("preflight = %v, want an unusable-destination error containing %q",
					err, testCase.want)
			}
			if rent != 0 {
				t.Fatalf("a refused destination priced rent at %d", rent)
			}
		})
	}
}
