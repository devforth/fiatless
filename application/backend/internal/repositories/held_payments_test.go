package repositories_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The approval fixture's Sepolia asset, priced at 1 USD, with a bound treasury and a customer whose payments wait for the
// shop. Within every limit but the budget of new addresses, of 1,000 USD.
type heldFixture struct {
	approvalFixture
	treasury, customer string
	wallet             uuid.UUID
}

func seedHeldFixture(t *testing.T) heldFixture {
	t.Helper()
	f := heldFixture{approvalFixture: seedApprovalFixture(t), treasury: "0x" + strings.Repeat("7b", 20),
		customer: "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359"}
	testutil.SeedRuntimeIdentity(t, f.DB, f.payoutNetwork, "eip155", "11155111")
	testutil.SeedConfirmationPolicy(t, f.DB, f.payoutNetwork, 1)
	testutil.MustExec(t, f.DB, `INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (gen_random_uuid(), ?, 7, 'held-7', 'held-6', now(), 'canonical')`, f.payoutNetwork)
	testutil.MustExec(t, f.DB, `
		INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
		       main_derivation_path, activated_at, created_by, change_reason)
		VALUES (?, 'evm-local', 'bip44', 60, ?, 'm/44''/60''/0''/0/0', now(), 'held-test', 'test')`, f.payoutNetwork, f.treasury)
	f.wallet = testutil.SeedDepositWallet(t, f.DB, f.payoutNetwork, "held-customer")
	testutil.WithTriggersDisabled(t, f.DB, "deposit_wallets", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE deposit_wallets SET address = ? WHERE id = ?`, f.customer, f.wallet)
	})
	const wide = "1000000"
	setPayoutApproval(t, f.DB, "auto", wide, wide, wide, 1000, 1000)
	setNewAddressBudget(t, f.DB, "1000")
	return f
}

func (f heldFixture) held(t *testing.T, amount string) uuid.UUID {
	t.Helper()
	payment := testutil.SeedCustomerPayment(t, f.DB, f.wallet, f.asset, amount)
	testutil.HoldPayment(t, f.DB, payment, f.wallet, f.asset)
	var hold uuid.UUID
	if err := f.DB.Raw(`SELECT id FROM payment_holds WHERE chain_transaction_id = ?`, payment).Row().Scan(&hold); err != nil {
		t.Fatal(err)
	}
	return hold
}

// The shop's answer, without an address a release, and what the object says after it: status, address and reason.
func (f heldFixture) answer(t *testing.T, hold uuid.UUID, address string) (string, error) {
	t.Helper()
	var to *repositories.HeldPaymentDestination
	if address != "" {
		to = &repositories.HeldPaymentDestination{Address: address}
	}
	held, err := f.store.AnswerHeldPayment(t.Context(), hold, to, "shop", nil)
	if err != nil {
		return "", err
	}
	said := held.Status
	if held.Destination != nil {
		said += " " + held.Destination.Address
	}
	if held.Reason != nil {
		said += ": " + *held.Reason
	}
	return said, nil
}

func (f heldFixture) says(t *testing.T, what string, hold uuid.UUID, address, want string) {
	t.Helper()
	if said, err := f.answer(t, hold, address); err != nil || said != want {
		t.Fatalf("%s answers %q (%v), want %q", what, said, err, want)
	}
}

// Held payments the shop sends to an address and its payouts spend one budget, whichever comes first; past it a held
// payment waits for a person, in the API and in the database alike, and once there is room the same answer lets it go.
func TestAHeldPaymentIsSentWithinThePayoutLimits(t *testing.T) {
	t.Parallel()
	f := seedHeldFixture(t)
	first, second, third := f.held(t, "600"), f.held(t, "300"), f.held(t, "5")
	f.says(t, "the first, within the budget", first, freshDestination(1), "sending "+freshDestination(1))
	f.pay(t, "150", freshDestination(2)).want(t, "a payout after it", "queued", "")
	f.pay(t, "251", freshDestination(3)).want(t, "a payout past it", "needs_approval",
		"new address, over the 1,000 USD limit for new addresses (1,001 USD to them in 24 hours)")
	const over = "new address, over the 1,000 USD limit for new addresses (1,050 USD to them in 24 hours)"
	f.says(t, "the second, past the budget", second, freshDestination(4), "needs_approval "+freshDestination(4)+": "+over)
	testutil.WithPostgresRole(t, f.DB, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		testutil.RequireRefusal(t, runtime.Exec(`UPDATE payment_holds SET status = 'sending', answered_at = clock_timestamp()
			WHERE id = ?`, second).Error, "23514", "payout_within_the_approval_limits", "a send past the budget")
	})
	f.says(t, "the same answer again", second, freshDestination(4), "needs_approval "+freshDestination(4)+": "+over)
	f.says(t, "another address for it", second, freshDestination(5), "needs_approval "+freshDestination(5)+": "+over)
	setNewAddressBudget(t, f.DB, "2000")
	f.says(t, "the same answer once there is room", second, freshDestination(5), "sending "+freshDestination(5))

	setPayoutApproval(t, f.DB, "manual", "1", "1", "1", 1, 1)
	f.says(t, "one under Manual", third, freshDestination(6),
		"needs_approval "+freshDestination(6)+": every payout needs an operator's approval")
	f.says(t, "a release of what waits for a person", third, "", "released")

	var audited []string
	if err := f.DB.Raw(`
		SELECT concat_ws(' ', actor_id, action, before_state->>'status', after_state->>'status',
		       after_state->'destination'->>'address', after_state->>'destination')
		  FROM audit_events WHERE action LIKE 'held_payment.%' ORDER BY occurred_at, id`).Scan(&audited).Error; err != nil {
		t.Fatal(err)
	}
	want := []string{
		"operator:shop held_payment.send waiting sending " + freshDestination(1),
		"operator:shop held_payment.send waiting needs_approval " + freshDestination(4),
		"operator:shop held_payment.send needs_approval needs_approval " + freshDestination(5),
		"operator:shop held_payment.send needs_approval sending " + freshDestination(5),
		"operator:shop held_payment.send waiting needs_approval " + freshDestination(6),
		"operator:shop held_payment.release needs_approval released",
	}
	if strings.Join(audited, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the audit log holds\n%s\nwant each answer that changed something once\n%s", strings.Join(audited, "\n"),
			strings.Join(want, "\n"))
	}
}

// Once an answer stands the same one again changes nothing and another is refused; an answer for a payment that is not
// on the chain is refused; nobody answers with an address the install owns or the network cannot pay.
func TestAnAnswerForAHeldPaymentStands(t *testing.T) {
	t.Parallel()
	f := seedHeldFixture(t)
	const shop, other = "0x1111111111111111111111111111111111111111", "0x2222222222222222222222222222222222222222"
	conflict := func(what, code string, err error) {
		t.Helper()
		var refused *repositories.ConflictError
		if !errors.As(err, &refused) || refused.Code != code {
			t.Fatalf("%s = %v, want the conflict %s", what, err, code)
		}
	}
	state := func(hold uuid.UUID) (row string) {
		t.Helper()
		if err := f.DB.Raw(`SELECT concat_ws(' ', status, destination_address, answered_at, usd_value, reason)
			FROM payment_holds WHERE id = ?`, hold).Row().Scan(&row); err != nil {
			t.Fatal(err)
		}
		return row
	}

	hold := f.held(t, "5")
	for what, address := range map[string]string{"the treasury": common.HexToAddress(f.treasury).Hex(),
		"another network's treasury": common.HexToAddress(f.Treasury).Hex(), "a customer's address": f.customer,
	} {
		if _, err := f.answer(t, hold, address); !errors.Is(err, repositories.ErrOwnDestination) {
			t.Fatalf("a send to %s = %v, want refused as the install's own", what, err)
		}
	}
	if _, err := f.answer(t, hold, "not an address"); err == nil || errors.Is(err, repositories.ErrOwnDestination) {
		t.Fatalf("a send to no address = %v, want refused", err)
	}
	if row := state(hold); row != "waiting" {
		t.Fatalf("the refused answers left the hold %q", row)
	}

	confirmations := func(state string, count int) {
		testutil.WithTriggersDisabled(t, f.DB, "chain_transactions", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `
				UPDATE chain_transactions SET state = ?, current_confirmation_count = ?, remaining_confirmation_count = 1 - ?,
				       progress_percent = 100 * ?, confirmed_at = CASE WHEN ?::int = 1 THEN now() END
				 WHERE id = (SELECT chain_transaction_id FROM payment_holds WHERE id = ?)`, state, count, count, count, count, hold)
		})
	}
	confirmations("detected", 0)
	_, err := f.answer(t, hold, shop)
	conflict("a send of a payment that confirms again", "payment_not_confirmed", err)
	confirmations("confirmed", 1)

	f.says(t, "a send", hold, shop, "sending "+shop)
	before := state(hold)
	f.says(t, "the same send again", hold, shop, "sending "+shop)
	_, err = f.answer(t, hold, other)
	conflict("a send to another address", "resource_conflict", err)
	_, err = f.answer(t, hold, "")
	conflict("a release of what is on its way", "resource_conflict", err)
	confirmations("detected", 0)
	f.says(t, "the same send while the payment confirms again", hold, shop, "sending "+shop)
	confirmations("confirmed", 1)
	if after := state(hold); after != before {
		t.Fatalf("the later answers changed the hold from %q to %q", before, after)
	}
	testutil.MustExec(t, f.DB, `UPDATE payment_holds SET status = 'returned' WHERE id = ?`, hold)
	f.says(t, "the same send once it is paid", hold, shop, "returned "+shop)
	_, err = f.answer(t, hold, "")
	conflict("a release of what was sent", "resource_conflict", err)

	released := f.held(t, "5")
	f.says(t, "a release", released, "", "released")
	_, err = f.answer(t, released, shop)
	conflict("a send of a released payment", "resource_conflict", err)
	if _, err = f.answer(t, uuid.New(), shop); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("a send of an unknown id = %v, want not found", err)
	}
}

// A release says when money had already left the address, or may have in the database that was lost, whatever the shop
// tried between: it credits only a release with no reason. Why another send failed is no such reason, unless one landed
// since. Which payment at the address the money was, the install cannot tell.
func TestAReleaseSaysThatTheMoneyHadLeft(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		// Each send since, by why it did not go; "" waits for a person.
		sends []string
		// Another payment held at the same address.
		beside string
		left   string
		want   string
	}{
		"nothing sent before":                 {want: "released"},
		"the money left":                      {sends: []string{outbound.ReasonMoneyLeft}, want: "released: money_already_left"},
		"a backup was restored":               {sends: []string{outbound.ReasonRestored}, want: "released: restored"},
		"restored, then a send over a limit":  {sends: []string{outbound.ReasonRestored, ""}, want: "released: restored"},
		"restored, then a send refused":       {sends: []string{outbound.ReasonRestored, "token_refused"}, want: "released: restored"},
		"restored, and it had left":           {sends: []string{outbound.ReasonRestored}, left: "-5", want: "released: money_already_left"},
		"the token refused the send":          {sends: []string{"token_refused"}, want: "released"},
		"a send given up landed since":        {sends: []string{"every_send_refused"}, left: "-5", want: "released: money_already_left"},
		"it left and nobody said so yet":      {left: "-5", want: "released: money_already_left"},
		"another payment at the address left": {beside: "3", left: "-3", want: "released: money_already_left"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := seedHeldFixture(t)
			hold := f.held(t, "5")
			if test.beside != "" {
				f.held(t, test.beside)
			}
			for _, why := range test.sends {
				if why == "" {
					setPayoutApproval(t, f.DB, "manual", "1", "1", "1", 1, 1)
				}
				if _, err := f.answer(t, hold, freshDestination(1)); err != nil {
					t.Fatal(err)
				}
				if why == "" {
					continue
				}
				if asked, err := outbound.AskAgain(f.DB, hold, testutil.AnsweredAt(t, f.DB, hold), why); err != nil || !asked {
					t.Fatalf("ask again for %s: %t, %v", why, asked, err)
				}
			}
			if test.left != "" {
				testutil.SeedCustomerPayment(t, f.DB, f.wallet, f.asset, test.left)
			}
			f.says(t, "the release", hold, "", test.want)
			f.says(t, "the same release again", hold, "", test.want)
			var told string
			if err := f.DB.Raw(`SELECT concat_ws(': ', payload->>'status', payload->>'reason') FROM outbox_events
				WHERE event_type = 'held_payment.updated' AND payload->>'held_payment_id' = ?
				ORDER BY occurred_at DESC LIMIT 1`, hold.String()).Row().
				Scan(&told); err != nil || told != test.want {
				t.Fatalf("the event says %q (%v), want %q", told, err, test.want)
			}
		})
	}
}

// A send the network cannot pay names the member of the request that is wrong, as a payout does; an asset that is off
// names none, since this request has no asset.
func TestARefusedAddressOfAHeldPaymentIsNamed(t *testing.T) {
	t.Parallel()
	f := seedHeldFixture(t)
	hold := f.held(t, "5")
	refused := func(to repositories.HeldPaymentDestination, field string, want error) {
		t.Helper()
		_, err := f.store.AnswerHeldPayment(t.Context(), hold, &to, "shop", nil)
		named, _ := errors.AsType[*repositories.FieldError](err)
		if !errors.Is(err, want) || (named == nil) != (field == "") || (named != nil && named.Field != field) {
			t.Fatalf("a send to %+v = %v, want %v on %q", to, err, want, field)
		}
	}
	good := freshDestination(1)
	refused(repositories.HeldPaymentDestination{Address: good[:len(good)-1]}, "destination.address", repositories.ErrExternalAPIInvalid)
	refused(repositories.HeldPaymentDestination{Address: good, Tag: new(int64(7))}, "destination.tag", repositories.ErrExternalAPIInvalid)
	testutil.MustExec(t, f.DB, `UPDATE chain_assets SET state = 'quarantined', deposit_enabled = FALSE, withdraw_enabled = FALSE,
		reason_code = 'off' WHERE id = ?`, f.asset)
	refused(repositories.HeldPaymentDestination{Address: good}, "", repositories.ErrAssetUnavailable)
}

// Two answers at once: the second waits for the first and then finds it standing.
func TestTwoAnswersForAHeldPaymentLeaveOne(t *testing.T) {
	t.Parallel()
	f := seedHeldFixture(t)
	hold := f.held(t, "5")
	first := f.DB.Begin()
	defer first.Rollback()
	testutil.MustExec(t, first, `UPDATE payment_holds SET status = 'released', answered_at = clock_timestamp() WHERE id = ?`, hold)
	second := make(chan error, 1)
	go func() {
		_, err := f.store.AnswerHeldPayment(context.Background(), hold,
			&repositories.HeldPaymentDestination{Address: freshDestination(1)}, "shop", nil)
		second <- err
	}()
	testutil.WaitForLockWait(t, f.DB, "FOR UPDATE OF hold")
	if err := first.Commit().Error; err != nil {
		t.Fatal(err)
	}
	var refused *repositories.ConflictError
	if err := <-second; !errors.As(err, &refused) || refused.Code != "resource_conflict" {
		t.Fatalf("the second answer = %v, want refused: the release stands", err)
	}
}

// While a recovery is open no answer is taken: the restored database may have lost the one that already moved the money.
func TestNoAnswerIsTakenDuringARecovery(t *testing.T) {
	t.Parallel()
	f := seedHeldFixture(t)
	hold := f.held(t, "5")
	testutil.OpenRecoveryHold(t, f.DB)
	for _, address := range []string{"", freshDestination(1)} {
		if _, err := f.answer(t, hold, address); !errors.Is(err, repositories.ErrServiceUnavailable) {
			t.Fatalf("an answer with %q during a recovery = %v, want unavailable", address, err)
		}
	}
	var status string
	if err := f.DB.Raw(`SELECT status FROM payment_holds WHERE id = ?`, hold).Row().Scan(&status); err != nil || status != "waiting" {
		t.Fatalf("the answers during the recovery left the hold %q (%v)", status, err)
	}
}

// A person in the console sends past every limit, but only what the shop asked for and only as the console recorded it.
func TestAPersonSendsAHeldPaymentPastTheLimits(t *testing.T) {
	t.Parallel()
	f := seedHeldFixture(t)
	hold := f.held(t, "5000")
	to := repositories.HeldPaymentDestination{Address: freshDestination(1)}
	if said, err := f.answer(t, hold, to.Address); err != nil || !strings.HasPrefix(said, "needs_approval ") {
		t.Fatalf("premise: the send answers %q (%v), want it past the limits", said, err)
	}
	send := func(to repositories.HeldPaymentDestination, recorded bool) (repositories.HeldPaymentRecord, error) {
		return f.store.AnswerHeldPayment(t.Context(), hold, &to, "", func(*gorm.DB) (string, error) {
			if recorded {
				testutil.ConsoleAuditEvent(t, f.DB, "admin_console.held_payments.send", "payment_hold", hold.String(),
					map[string]any{"status": "sending"})
			}
			return "owner@example.test", nil
		})
	}
	_, err := send(to, false)
	testutil.RequireRefusal(t, err, "23514", "payment_hold_approved_in_the_console", "a send the console did not record")
	_, err = send(repositories.HeldPaymentDestination{Address: freshDestination(2)}, true)
	testutil.RequireRefusal(t, err, "23514", "payment_hold_approved_in_the_console", "a person's send to another address")
	if held, err := send(to, true); err != nil || held.Status != "sending" || held.Reason != nil {
		t.Fatalf("a person's send answers %+v (%v), want it on its way", held, err)
	}
	// What a person let through takes nothing from the limits.
	f.pay(t, "1000", freshDestination(3)).want(t, "a payout of the whole budget after it", "queued", "")
}

// Solana and XRPL take a send too, XRPL with its tag.
func TestAHeldPaymentOfAnotherFamilyIsAnswered(t *testing.T) {
	t.Parallel()
	for chain, test := range map[string]struct {
		address         string
		tag, anotherTag *int64
	}{
		"solana": {address: "4Nd1mBQtrMJVYVfKf2PJy9NZUZdTAsp7D4xWLs4gDB4T"},
		"xrpl":   {address: "rN7n7otQDd6FczFgLdSqtcsAUxDkw6fzRH", tag: new(int64(7)), anotherTag: new(int64(8))},
	} {
		t.Run(chain, func(t *testing.T) {
			t.Parallel()
			db := testutil.NewPostgresDB(t)
			paid := testutil.SeedExternalAssetFixture(t, db, chain, new(8), ledger.AmountModelAtomicInteger)
			testutil.SeedRuntimeIdentity(t, db, paid.NetworkID, chain, "1")
			testutil.SeedConfirmationPolicy(t, db, paid.NetworkID, 1)
			testutil.MustExec(t, db, `INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
				VALUES (gen_random_uuid(), ?, 7, 'held-7', 'held-6', now(), 'canonical')`, paid.NetworkID)
			f := heldFixture{DB: db, asset: paid.AssetID, store: repositoriestest.NewExternalStore(t, db, paid.NetworkID),
				wallet: testutil.SeedDepositWallet(t, db, paid.NetworkID, "held-customer")}
			hold := f.held(t, "5")
			send := func(tag *int64) (repositories.HeldPaymentRecord, error) {
				return f.store.AnswerHeldPayment(t.Context(), hold,
					&repositories.HeldPaymentDestination{Address: test.address, Tag: tag}, "shop", nil)
			}
			held, err := send(test.tag)
			if err != nil || held.Status != "sending" || held.Destination.Address != test.address ||
				(held.Destination.Tag == nil) != (test.tag == nil) || test.tag != nil && *held.Destination.Tag != *test.tag {
				t.Fatalf("a send answers %+v (%v), want it taken for the address and tag", held, err)
			}
			if test.tag == nil {
				return
			}
			// Another tag is another customer of the same address: no repeat of the answer.
			for _, tag := range []*int64{nil, test.anotherTag} {
				var answered *repositories.ConflictError
				if _, err := send(tag); !errors.As(err, &answered) {
					t.Fatalf("the address without the tag of the answer = %v, want a conflict", err)
				}
			}
			if held, err := send(test.tag); err != nil || held.Status != "sending" {
				t.Fatalf("the same answer again is %+v (%v), want it repeated", held, err)
			}
		})
	}
}
