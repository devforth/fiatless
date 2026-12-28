package solanaoutbound

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	bin "github.com/gagliardetto/binary"
	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/programs/token"
	"github.com/google/uuid"
)

// The address the shop names; the fixtures' payouts go there too.
const shopAddress = destinationPubkey

// A customer's payment of 100 of the asset that the shop sent to shopAddress, and the queued row that sends amount of it.
func (s *sweepFixture) send(t *testing.T, asset uuid.UUID, amount string, maxFee int64) uuid.UUID {
	t.Helper()
	hold := testutil.SendHeldPayment(t, s.db, testutil.SeedCustomerPayment(t, s.db, s.wallet, asset, "100"), s.wallet, asset,
		shopAddress)
	return testutil.QueueSend(t, s.db, hold, amount, fmt.Sprint(maxFee))
}

// A held payment's send goes from the customer's address straight to the shop's, the treasury paying its fee and the
// opening of a token account that is the shop's. No policy, and no trouble of the treasury with the token, holds it.
func TestAHeldPaymentsSendGoesToTheShopAndTheTreasuryPaysForIt(t *testing.T) {
	unusable := fmt.Errorf("%w: it is frozen", ErrDestinationAccountUnusable)
	fee, opening := fmt.Sprintf("network_fee:active:%d", sweepFee),
		fmt.Sprintf("account_rent:active:%d,network_fee:active:%d", destinationRentLamports, sweepFee)
	for name, test := range map[string]struct {
		token bool
		shop  tokenAccountAnswer
		// What the node answers for the treasury's own token account.
		treasuryErr error
		holds       string
	}{
		"the coin":                                {holds: fee},
		"a token to an account it has":            {token: true, holds: fee},
		"a token to an unopened one":              {token: true, shop: tokenAccountAnswer{rent: 1, missing: true}, holds: opening},
		"a token to a prefunded one":              {token: true, shop: tokenAccountAnswer{missing: true}, holds: opening},
		"a token the treasury's cannot":           {token: true, treasuryErr: unusable, holds: fee},
		"a token the treasury's was not read for": {token: true, treasuryErr: errors.New("connection reset"), holds: fee},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSweepFixture(t)
			test.shop.owner = shopAddress
			s.node.shop, s.node.rentErr = test.shop, test.treasuryErr
			mustExec(t, s.db, `DELETE FROM chain_sweep_policies`)
			asset := s.nativeAssetID
			if test.token {
				asset = s.token.assetID
			}
			mustExec(t, s.db, `INSERT INTO treasury_transfer_refusals (blockchain_id, chain_asset_id) VALUES (?, ?)`,
				s.blockchainID, asset)
			id := s.send(t, asset, "25", sweepFee+destinationRentLamports)
			s.run(t, 1)
			if state, holds := s.state(t, id), s.holds(t, id); state != "broadcast/1/-/1/1" || holds != test.holds {
				t.Fatalf("the send is %s holding %s, want it sent holding %s", state, holds, test.holds)
			}
			decoded := s.sent(t)
			assertSweepIsPaidByTheTreasury(t, decoded, s.treasury, s.deposit)
			// The node was asked about this very transfer, under any blockhash.
			asked, err := solanago.TransactionFromDecoder(bin.NewBinDecoder(s.node.dryRuns[0]))
			if err != nil {
				t.Fatal(err)
			}
			asked.Message.RecentBlockhash = decoded.transaction.Message.RecentBlockhash
			if message, err := asked.Message.MarshalBinary(); err != nil || !bytes.Equal(message, decoded.message) {
				t.Fatalf("the node was asked about another transfer than the one signed (%v)", err)
			}
			if !test.token {
				data, accounts := decoded.instructionFor(t, system.ProgramID)
				requireAccounts(t, "the transfer", accounts, s.deposit.Address(), shopAddress)
				if moved := binary.LittleEndian.Uint64(data[4:]); moved != 25_000_000_000 {
					t.Fatalf("the send moves %d lamports, want 25 SOL", moved)
				}
				return
			}
			shops := mustDeriveTokenAccount(t, shopAddress, s.token.mint)
			_, accounts := decoded.instructionFor(t, solanago.SPLAssociatedTokenAccountProgramID)
			requireAccounts(t, "the account's opening", accounts[:4], s.treasury.Address(), shops, shopAddress, s.token.mint)
			data, accounts := decoded.instructionFor(t, token.ProgramID)
			requireAccounts(t, "the transfer", accounts, mustDeriveTokenAccount(t, s.deposit.Address(), s.token.mint),
				s.token.mint, shops, s.deposit.Address())
			if moved := binary.LittleEndian.Uint64(data[1:9]); moved != 25_000_000 {
				t.Fatalf("the send moves %d units, want 25 tokens", moved)
			}
		})
	}
}

// What the shop's address refuses ends the send unsigned under a reason of its own, for the shop to answer again; what
// changed at the customer's address since the plan is planned again. Neither says anything of the wallet or the treasury.
func TestAnAddressThatRefusesItsSolanaMoneyEndsTheSendAlone(t *testing.T) {
	const refused, stale = "failed/1/" + treasurycustody.NodeRefusesTransfer + "/0/1", "failed/1/" + sweepStaleCode + "/0/1"
	const unusable = "failed/1/" + destinationUnusableCode + "/0/1"
	for name, test := range map[string]struct {
		token  bool
		shop   tokenAccountAnswer
		answer string
		want   string
	}{
		"it would keep less than the minimum":    {answer: `{"InsufficientFundsForRent":{"account_index":2}}`, want: refused},
		"the customer's would keep less than it": {answer: `{"InsufficientFundsForRent":{"account_index":1}}`, want: stale},
		"the customer's holds less":              {answer: `{"InstructionError":[0,{"Custom":1}]}`, want: stale},
		"the treasury is short":                  {answer: `"InsufficientFundsForFee"`, want: "queued/0/" + feePayerShortCode + "/0/1"},
		"the token refuses it":                   {token: true, answer: `{"InstructionError":[1,{"Custom":17}]}`, want: refused},
		"the customer's holds fewer tokens":      {token: true, answer: `{"InstructionError":[1,{"Custom":1}]}`, want: stale},
		"its token account is frozen":            {token: true, shop: tokenAccountAnswer{err: ErrDestinationAccountUnusable}, want: unusable},
		"it is a token account and no wallet":    {token: true, shop: tokenAccountAnswer{notAWallet: shopAddress}, want: unusable},
		"the node does not answer for its account": {token: true, shop: tokenAccountAnswer{err: errors.New("connection reset")},
			want: "queued/0/" + destinationUnknownCode + "/0/1"},
		"its opening costs more than it was planned": {token: true, shop: tokenAccountAnswer{missing: true}, want: stale},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSweepFixture(t)
			test.shop.owner = shopAddress
			s.node.shop = test.shop
			asset := s.nativeAssetID
			if test.token {
				asset = s.token.assetID
			}
			if test.answer != "" {
				s.node.dryRun = txError(t, test.answer)
			}
			id := s.send(t, asset, "25", sweepFee)
			if err := s.cycle(t); err != nil && !strings.Contains(err.Error(), "connection reset") {
				t.Fatal(err)
			}
			if state, holds := s.state(t, id), s.holds(t, id); state != test.want || holds != "-" || s.node.sent != 0 {
				t.Fatalf("the send is %s holding %s after %d sends, want %s and nothing held or sent", state, holds,
					s.node.sent, test.want)
			}
			if said := s.scalar(t, `SELECT (SELECT count(*) FROM sweep_verdicts) || '/' ||
				(SELECT count(*) FROM treasury_transfer_refusals) || '/' ||
				(SELECT count(*) FROM lane_item_quarantine)`); said != "0/0/0" {
				t.Fatalf("the send left %s verdicts, treasury refusals and wallets set aside, want none", said)
			}
		})
	}
}

// The treasury needs the send's whole planned ceiling above its floor: the opening of the shop's token account, not of
// its own.
func TestAHeldPaymentsSendWaitsForTheTreasurysLamports(t *testing.T) {
	s := newSweepFixture(t)
	s.node.shop = tokenAccountAnswer{owner: shopAddress, missing: true}
	id := s.send(t, s.token.assetID, "25", sweepFee+destinationRentLamports)
	s.node.treasury.Lamports = uint64(treasuryRentExemptLamports + sweepFee + destinationRentLamports - 1)
	s.run(t, 1)
	if got := s.state(t, id); got != "queued/0/"+treasuryHeldBackCode+"/0/0" {
		t.Fatalf("the send is %s, want it unclaimed while the treasury is a lamport short", got)
	}
	s.node.treasury.Lamports++
	s.run(t, 1)
	if got := s.state(t, id); got != "broadcast/1/"+treasuryHeldBackCode+"/1/1" {
		t.Fatalf("the send is %s once the treasury can pay, want it sent", got)
	}
}

// Another payment confirms and waits at the address between the send's claim and its signature: nothing is signed.
func TestAHeldPaymentsSolanaSendIsNotSignedBesideAnotherThatWaits(t *testing.T) {
	s := newSweepFixture(t)
	id := s.send(t, s.nativeAssetID, "25", sweepFee)
	s.node.onSimulate = func() {
		testutil.HoldPayment(t, s.db, testutil.SeedCustomerPayment(t, s.db, s.wallet, s.token.assetID, "50"), s.wallet,
			s.token.assetID)
	}
	if err := s.cycle(t); !errors.Is(err, outbound.ErrNotAdmitted) {
		t.Fatalf("signing beside the payment that waits = %v, want it not admitted", err)
	}
	if got := s.state(t, id); got != "queued/1/signing_failed/0/1" || s.node.sent != 0 {
		t.Fatalf("the send is %s after %d sends, want nothing signed or sent", got, s.node.sent)
	}
	s.run(t, 1)
	if got := s.state(t, id); got != "failed/2/"+outbound.SweepNotAdmittedCode+"/0/2" || s.node.sent != 0 {
		t.Fatalf("on its next claim the send is %s after %d sends, want it ended unsigned", got, s.node.sent)
	}
}

// Only the bound treasury pays: with another key neither a held payment's send nor a sweep is signed, whatever the
// address it goes to.
func TestAnotherKeyThanTheTreasurysPaysForNoTransfer(t *testing.T) {
	for name, queue := range map[string]func(*testing.T, *sweepFixture) uuid.UUID{
		"a held payment's send": func(t *testing.T, s *sweepFixture) uuid.UUID {
			return s.send(t, s.nativeAssetID, "25", sweepFee)
		},
		"a sweep": func(t *testing.T, s *sweepFixture) uuid.UUID {
			return s.sweep(t, s.nativeAssetID, "25", sweepFee)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSweepFixture(t)
			id := queue(t, s)
			s.treasury = newSweepKey(t)
			if err := s.cycle(t); !errors.Is(err, outbound.ErrNotAdmitted) {
				t.Fatalf("signing under another key = %v, want it not admitted", err)
			}
			if got := s.state(t, id); got != "queued/1/signing_failed/0/1" || s.node.sent != 0 {
				t.Fatalf("it is %s after %d sends, want nothing signed or sent", got, s.node.sent)
			}
		})
	}
}
