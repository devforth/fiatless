package solanaoutbound

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	bin "github.com/gagliardetto/binary"
	solanago "github.com/gagliardetto/solana-go"
	associatedtokenaccount "github.com/gagliardetto/solana-go/programs/associated-token-account"
	"github.com/gagliardetto/solana-go/programs/token"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The cluster runs the bytes, not the row: decoded, a token payout's move its own mint, amount and decimals from the
// treasury's token account to its destination's, and the treasury pays the fee and the rent.
func TestAnSPLPayoutsBytesPayWhatThePayoutSays(t *testing.T) {
	treasury := deterministicSigner(t, 7)
	for name, rent := range map[string]int64{"to an open account": 0, "opening the account": destinationRentLamports} {
		t.Run(name, func(t *testing.T) {
			f := newNetworkFixtureFor(t, treasury.Address())
			mint := f.listSPL(t, 2)[0]
			payout := f.seedWithdrawalOf(t, mint.assetID, destinationPubkey, "2.5", "wallet_owner")
			if _, err := f.store.PrepareSignedTransaction(context.Background(), f.claim(t).Lease, treasury,
				f.splRequest(100_000, 100_100, rent)); err != nil {
				t.Fatalf("sign the payout: %v", err)
			}
			signed := f.signedPayout(t, payout)

			if payer := signed.transaction.Message.AccountKeys[0].String(); payer != treasury.Address() ||
				len(signed.transaction.Signatures) != 1 {
				t.Fatalf("%s pays the fee beside %d signatures, want the treasury %s alone", payer,
					len(signed.transaction.Signatures), treasury.Address())
			}
			from := mustDeriveTokenAccount(t, treasury.Address(), mint.mint)
			to := mustDeriveTokenAccount(t, destinationPubkey, mint.mint)
			data, accounts := signed.instructionFor(t, token.ProgramID)
			requireAccounts(t, "the transfer", accounts, from, mint.mint, to, treasury.Address())
			if len(data) != 10 || data[0] != tokenTransferCheckedOpcode ||
				binary.LittleEndian.Uint64(data[1:9]) != 2_500_000 || data[9] != splDecimals {
				t.Fatalf("the transfer's data is %x, want TransferChecked of 2.5 at %d decimals", data, splDecimals)
			}
			if rent == 0 {
				if count := len(signed.transaction.Message.Instructions); count != 1 {
					t.Fatalf("the payout runs %d instructions, want the transfer alone", count)
				}
				return
			}
			_, accounts = signed.instructionFor(t, associatedtokenaccount.ProgramID)
			requireAccounts(t, "the account's opening", accounts[:4], treasury.Address(), to, destinationPubkey, mint.mint)
		})
	}
}

// Only an SPL mint is read as a token: 2.5 Token-2022 tokens would leave as 0.0025 SOL.
func TestAToken2022PayoutSignsNothing(t *testing.T) {
	f := newSPLFixture(t)
	testutil.WithTriggersDisabled(t, f.db, "chain_assets", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE chain_assets SET standard = 'solana_token_2022' WHERE id = ?`, f.assetID)
	})
	node := &treasuryNode{treasury: fundedTreasury, tokens: 1_000_000_000}
	var err error
	f.asRuntime(t, node, func(_ *Store, worker *Worker) { err = worker.ProcessNext(context.Background()) })
	if signed := f.scalar(t, `SELECT count(*)::text FROM signed_transaction_intents`); signed != "0" || node.sent != 0 {
		t.Fatalf("a Token-2022 payout signed %s transactions and sent %d (the cycle answered %v), want none", signed,
			node.sent, err)
	}
}

// What the payout signed, decoded from its stored bytes without the builder.
func (f *fixture) signedPayout(t *testing.T, payout uuid.UUID) decodedSweep {
	t.Helper()
	var wire []byte
	if err := f.db.Raw(`SELECT signed_transaction_bytes FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		payout).Row().Scan(&wire); err != nil {
		t.Fatalf("read the signed bytes: %v", err)
	}
	transaction, err := solanago.TransactionFromDecoder(bin.NewBinDecoder(wire))
	if err != nil {
		t.Fatalf("the signed bytes do not decode: %v", err)
	}
	if err := transaction.VerifySignatures(); err != nil {
		t.Fatalf("the signature is not over these bytes: %v", err)
	}
	return decodedSweep{transaction: transaction}
}

func requireAccounts(t *testing.T, what string, got []solanago.PublicKey, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s names %v, want %v", what, got, want)
	}
	for index, account := range got {
		if account.String() != want[index] {
			t.Fatalf("%s names %s as account %d, want %s", what, account, index, want[index])
		}
	}
}
