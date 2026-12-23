package treasuryreaders

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"gorm.io/gorm"
)

// Refuses anything but a finalized read, as the reading's position must be rooted.
type solanaNode struct {
	slot, tokenSlot uint64
	lamports        uint64
	accounts        []*rpc.TokenAccount
	balanceErr      error
}

var errNotFinalized = errors.New("read below finalized")

func (n *solanaNode) GetBalance(
	_ context.Context, account solana.PublicKey, commitment rpc.CommitmentType,
) (*rpc.GetBalanceResult, error) {
	if commitment != rpc.CommitmentFinalized {
		return nil, errNotFinalized
	}
	if account.String() != solanaFamily.treasury {
		return nil, errors.New("not the treasury")
	}
	if n.balanceErr != nil {
		return nil, n.balanceErr
	}
	return &rpc.GetBalanceResult{Context: rpc.Context{Slot: n.slot}, Value: n.lamports}, nil
}

func (n *solanaNode) GetTokenAccountsByOwner(
	_ context.Context, owner solana.PublicKey, conf *rpc.GetTokenAccountsConfig, opts *rpc.GetTokenAccountsOpts,
) (*rpc.GetTokenAccountsResult, error) {
	if opts == nil || opts.Commitment != rpc.CommitmentFinalized || opts.Encoding != solana.EncodingBase64 {
		return nil, errNotFinalized
	}
	if owner.String() != solanaFamily.treasury || conf == nil || conf.Mint == nil ||
		conf.Mint.String() != solanaFamily.token {
		return nil, errors.New("not the treasury's mint")
	}
	return &rpc.GetTokenAccountsResult{
		Context: rpc.Context{Slot: n.tokenSlot}, Value: n.accounts,
	}, nil
}

// A token account's data: mint, owner, then the amount; the rest of the 165 bytes is zero here.
func tokenAccount(mint, owner string, amount uint64) *rpc.TokenAccount {
	return tokenAccountOf(165, mint, owner, amount)
}

func tokenAccountOf(size int, mint, owner string, amount uint64) *rpc.TokenAccount {
	data := make([]byte, size)
	copy(data[:32], solana.MustPublicKeyFromBase58(mint).Bytes())
	copy(data[32:64], solana.MustPublicKeyFromBase58(owner).Bytes())
	binary.LittleEndian.PutUint64(data[64:72], amount)
	return &rpc.TokenAccount{
		Pubkey:  solana.NewWallet().PublicKey(),
		Account: rpc.Account{Owner: solana.TokenProgramID, Data: rpc.DataBytesOrJSONFromBytes(data)},
	}
}

// The reading summed what the node listed, so one genuine account listed twice, or
// its data under an account no token program holds, counted again. Each account counts once, held by a token program.
func TestSolanaCountsEachTokenAccountOnceAndOnlyUnderATokenProgram(t *testing.T) {
	genuine := tokenAccount(solanaFamily.token, solanaFamily.treasury, 4_000_000)
	extended := tokenAccountOf(182, solanaFamily.token, solanaFamily.treasury, 250_000)
	extended.Account.Owner = solana.Token2022ProgramID
	forged := *genuine
	forged.Pubkey, forged.Account.Owner = solana.NewWallet().PublicKey(), solana.SystemProgramID
	for name, tc := range map[string]struct {
		accounts []*rpc.TokenAccount
		want     string
	}{
		"listed twice":                {[]*rpc.TokenAccount{genuine, genuine}, "4"},
		"a Token-2022 account too":    {[]*rpc.TokenAccount{genuine, extended, extended}, "4.25"},
		"a copy no token program has": {[]*rpc.TokenAccount{genuine, &forged}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := seedNetwork(t, solanaFamily)
			err := f.readSolana(t, &solanaNode{slot: 5000, tokenSlot: 5001, lamports: 1, accounts: tc.accounts})
			if tc.want == "" {
				if !errors.Is(err, errForeignTokenAccount) {
					t.Fatalf("read = %v, want %v", err, errForeignTokenAccount)
				}
				f.requireNoCustody(t, f.token)
				return
			}
			if err != nil {
				t.Fatalf("read the Solana treasury: %v", err)
			}
			f.requireCustody(t, f.token, 5001, "", tc.want)
		})
	}
}

func (f *fixture) readSolana(t *testing.T, node *solanaNode) error {
	t.Helper()
	return asRuntime(t, f.db, func(runtime *gorm.DB) error {
		return Solana(runtime, f.networkID, node).Do(context.Background())
	})
}

func TestSolanaReadsEveryTokenAccountTheTreasuryOwnsAtFinalized(t *testing.T) {
	f := seedNetwork(t, solanaFamily)
	node := &solanaNode{slot: 5000, tokenSlot: 5001, lamports: 2_500_000_000, accounts: []*rpc.TokenAccount{
		tokenAccount(solanaFamily.token, solanaFamily.treasury, 4_000_000),
		tokenAccount(solanaFamily.token, solanaFamily.treasury, 250_000),
	}}
	if err := f.readSolana(t, node); err != nil {
		t.Fatalf("read the Solana treasury: %v", err)
	}
	f.requireCustody(t, f.native, 5000, "", "2.5")
	f.requireCustody(t, f.token, 5001, "", "4.25")
}

func TestSolanaReadsNoTokenAccountAsZero(t *testing.T) {
	f := seedNetwork(t, solanaFamily)
	if err := f.readSolana(t, &solanaNode{slot: 5000, tokenSlot: 5001, lamports: 1}); err != nil {
		t.Fatalf("read the Solana treasury: %v", err)
	}
	f.requireCustody(t, f.token, 5001, "", "0")
}

// An account that is not the treasury's own account of the mint is not summed, and nothing is recorded for it.
func TestSolanaRefusesAnAccountThatIsNotTheTreasurys(t *testing.T) {
	for name, stranger := range map[string]*rpc.TokenAccount{
		"another owner": tokenAccount(solanaFamily.token, "4Nd1mBQtrMJVYVfKf2PJy9NZUZdTAsp7D4xWLs4gDB4T", 1),
		"another mint":  tokenAccount("So11111111111111111111111111111111111111112", solanaFamily.treasury, 1),
		"short data":    tokenAccountOf(164, solanaFamily.token, solanaFamily.treasury, 1),
	} {
		f := seedNetwork(t, solanaFamily)
		node := &solanaNode{slot: 5000, tokenSlot: 5001, lamports: 1, accounts: []*rpc.TokenAccount{
			tokenAccount(solanaFamily.token, solanaFamily.treasury, 4_000_000), stranger,
		}}
		if err := f.readSolana(t, node); !errors.Is(err, errForeignTokenAccount) {
			t.Fatalf("%s: read = %v, want %v", name, err, errForeignTokenAccount)
		}
		f.requireNoCustody(t, f.token)
		f.requireCustody(t, f.native, 5000, "", "0.000000001")
	}
}

func TestSolanaRecordsNothingANodeFailedToRead(t *testing.T) {
	f := seedNetwork(t, solanaFamily)
	node := &solanaNode{slot: 5000, tokenSlot: 5001, balanceErr: errors.New("node unavailable")}
	if err := f.readSolana(t, node); !errors.Is(err, node.balanceErr) {
		t.Fatalf("a failed read = %v, want its error", err)
	}
	f.requireNoCustody(t, f.native)
	f.requireCustody(t, f.token, 5001, "", "0")
}

// An answer with no context names no slot: a balance read now must never stand at position zero.
func TestSolanaRecordsNothingAnAnswerWithoutASlotGives(t *testing.T) {
	f := seedNetwork(t, solanaFamily)
	if err := f.readSolana(t, &solanaNode{lamports: 1}); !errors.Is(err, errNoSlot) {
		t.Fatalf("answers without a slot = %v, want %v", err, errNoSlot)
	}
	f.requireNoCustody(t, f.native)
	f.requireNoCustody(t, f.token)
}

// A slot more than a day past the scanner is refused by name, whatever its balance; a row already standing there gives
// way to the next honest reading, and no other row goes back, by the reader or by hand.
func TestASolanaSlotADayPastTheScannerNeverHoldsTheCustody(t *testing.T) {
	const scanned, day = 300, 216_000
	f := seedNetwork(t, solanaFamily)
	f.scanThrough(t, scanned, nil)
	honest := &solanaNode{slot: 299, tokenSlot: 300, lamports: 2_500_000_000}
	if err := f.readSolana(t, honest); err != nil {
		t.Fatal(err)
	}
	for _, lamports := range []uint64{2_500_000_000, 5_000_000_000} {
		err := f.readSolana(t, &solanaNode{slot: scanned + day + 1, tokenSlot: 301, lamports: lamports})
		if !errors.Is(err, depositrecon.ErrReadingAheadOfScanner) {
			t.Fatalf("a slot a day and one past the scanner = %v, want it refused by name", err)
		}
	}
	f.requireCustody(t, f.native, 299, "", "2.5")

	if err := f.readSolana(t, &solanaNode{slot: scanned + day, tokenSlot: 301, lamports: 5_000_000_000}); err != nil {
		t.Fatalf("a slot a day past the scanner = %v, want it read", err)
	}
	if err := f.readSolana(t, honest); err != nil {
		t.Fatal(err)
	}
	f.requireCustody(t, f.native, scanned+day, "", "5")
	err := f.db.Exec(`UPDATE treasury_custody SET position = 299 WHERE chain_asset_id = ?`, f.native).Error
	if err == nil || !strings.Contains(err.Error(), "treasury custody moves forward only") {
		t.Fatalf("a row within the bound taken back by hand = %v, want it refused", err)
	}
	testutil.MustExec(t, f.db, `UPDATE treasury_custody SET position = ? WHERE chain_asset_id = ?`, int64(1)<<40, f.native)
	if err := f.readSolana(t, honest); err != nil {
		t.Fatal(err)
	}
	f.requireCustody(t, f.native, 299, "", "2.5")
}
