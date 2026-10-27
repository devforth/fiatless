package schemaupgrade

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

const dismissalCoverVersion = "98_a_dismissal_covers_only_the_money_it_saw"

// The up replaces nothing, so the down restores nothing: it drops the one table the up created.
func TestTheDismissalCoverDownDropsWhatItsUpCreated(t *testing.T) {
	up, down := migrationText(t, dismissalCoverVersion+".up.sql"), migrationText(t, dismissalCoverVersion+".down.sql")
	if strings.Contains(strings.ToUpper(up), "OR REPLACE") || regexp.MustCompile(`(?i)\b(ALTER|DROP)\s+(TABLE|VIEW|FUNCTION|INDEX)\s+public\.unrequested_arrival_(incidents|s\b)`).MatchString(up) {
		t.Fatal("the up changes an object that existed before it, so its down must restore that object")
	}
	created := regexp.MustCompile(`CREATE (VIEW|TABLE|FUNCTION) (public\.[a-z_]+)`).FindAllStringSubmatch(up, -1)
	if len(created) != 1 || created[0][2] != "public.unrequested_arrival_dismissals" {
		t.Fatalf("the up creates %v, want the one table", created)
	}
	if !strings.Contains(down, "DROP TABLE public.unrequested_arrival_dismissals;") {
		t.Error("the down does not drop public.unrequested_arrival_dismissals")
	}
	if regexp.MustCompile(`\bCREATE\b`).MatchString(down) {
		t.Error("the down creates something the up never replaced")
	}
}

// The upgrade covers each earlier dismissal's listed arrivals as it counted them; money a reorg took covers nothing.
func TestUpgradingCoversWhatEachEarlierDismissalSaw(t *testing.T) {
	t.Cleanup(startPostgres(t))
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TDismissalCoverTreasury0000000001", "TDismissalCoverDeposit00000000001")
	const stranger = "TDismissalCoverStranger0000000001"
	// Ahead of every row's created_at, which is immutable: the order is what counts.
	base := time.Now().Add(10 * time.Hour).UTC().Truncate(time.Microsecond)
	at := func(hoursAgo float64) time.Time { return base.Add(-time.Duration(hoursAgo * float64(time.Hour))) }
	// None requested the asset: a requested one names its wallet on every effect written there.
	deposits, wallets, addresses := map[string]uuid.UUID{}, map[string]uuid.UUID{}, map[string]string{}
	for index, name := range []string{"reorged", "twice", "accepted", "raced", "standing"} {
		deposit, address := uuid.New(), "TDismissalCoverDeposit0000000000"+string(rune('2'+index))
		mustExec(t, f.db, `
			INSERT INTO wallets (id, address, meta_id, index, derivation_path)
			SELECT ?, ?, meta_id, ?, ? FROM wallets WHERE id = ?`,
			deposit, address, index+2, "m/44h/0h/0h/0/"+string(rune('2'+index)), f.walletID)
		mustExec(t, f.db, `
			INSERT INTO deposit_wallets (
				id, blockchain_id, wallet_id, external_id, requested_address_type,
				actual_address_type, address, status, next_attempt_at, completed_at, requested_by
			) VALUES (?, ?, ?, ?, 'default', 'default', ?, 'active', NULL, now(), 'dismissal cover test')`,
			deposit, f.blockchainID, deposit, "customer-"+name, address)
		deposits[name], wallets[name], addresses[name] = deposit, deposit, address
	}
	// A confirmed payment of amount to the customer, confirmed hoursAgo; returns its effect.
	pay := func(customer, amount string, hoursAgo float64) uuid.UUID {
		t.Helper()
		seeded := f.transfer(t, addresses[customer], amount, stranger)
		mustExec(t, f.db, `UPDATE chain_transactions SET confirmed_at = ? WHERE id = ?`, at(hoursAgo), seeded.transactionID)
		var effect uuid.UUID
		if err := f.db.Raw(`SELECT id FROM chain_effects WHERE event_id = ?`, seeded.eventID).Row().Scan(&effect); err != nil {
			t.Fatal(err)
		}
		return effect
	}
	// A decided incident as the door recorded it before the upgrade.
	decide := func(customer, status, amount string, hoursAgo float64) uuid.UUID {
		t.Helper()
		incident, audit := uuid.New(), uuid.New()
		mustExec(t, f.db, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
			VALUES (?, 'admin_user', 'operator:alice', ?, 'unrequested_arrival_incident', ?, '{}'::jsonb, ?)`,
			audit, "unrequested_arrival."+status, incident.String(), at(hoursAgo))
		mustExec(t, f.db, `
			INSERT INTO unrequested_arrival_incidents (
				id, blockchain_id, deposit_wallet_id, chain_asset_id, amount, status, detected_at, last_seen_at, closed_at,
				decided_by, decision_reason, audit_event_id
			) VALUES (?, ?, ?, ?, ?::numeric, ?, ?, ?, ?, 'operator:alice', 'before the upgrade', ?)`,
			incident, f.blockchainID, deposits[customer], f.assetID, amount, status, at(hoursAgo+0.5),
			at(hoursAgo+0.5), at(hoursAgo), audit)
		return incident
	}

	standingDismissed := pay("standing", "10", 4)
	standingDismissal := decide("standing", "dismissed", "10", 3)
	pay("standing", "3", 2)
	mustExec(t, f.db, `
		INSERT INTO unrequested_arrival_incidents (blockchain_id, deposit_wallet_id, chain_asset_id, amount)
		VALUES (?, ?, ?, 3)`, f.blockchainID, deposits["standing"], f.assetID)

	// The dismissed 10 was taken by a reorg, and the 3 after it was never raised.
	taken := f.effect(t, "reverted", "orphaned", "provisional", "balance_delta", addresses["reorged"], "10")
	decide("reorged", "dismissed", "10", 3)
	pay("reorged", "3", 2)
	var listed int64
	if err := f.db.Raw(`SELECT count(*) FROM unrequested_arrivals WHERE chain_transaction_id = ?`,
		taken.transactionID).Row().Scan(&listed); err != nil || listed != 0 {
		t.Fatalf("premise: the reorged payment is not listed, found %d (%v)", listed, err)
	}

	firstDust, secondDust := pay("twice", "1", 4), uuid.Nil
	firstDismissal := decide("twice", "dismissed", "1", 3)
	secondDust = pay("twice", "5", 2)
	secondDismissal := decide("twice", "dismissed", "5", 1)

	acceptedDust := pay("accepted", "2", 4)
	decide("accepted", "dismissed", "2", 3)
	acceptedLater := pay("accepted", "4", 2)
	decide("accepted", "accepted", "6", 1)
	mustExec(t, f.db, `UPDATE chain_effects SET wallet_id = ? WHERE id IN (?, ?)`, wallets["accepted"], acceptedDust,
		acceptedLater)

	// A dismissal before an acceptance counts for nothing after it: the 2 confirmed during the later one stays open.
	acceptedFirst := pay("raced", "10", 9)
	decide("raced", "dismissed", "10", 8)
	decide("raced", "accepted", "10", 7)
	mustExec(t, f.db, `UPDATE chain_effects SET wallet_id = ? WHERE id = ?`, wallets["raced"], acceptedFirst)
	racedDust := pay("raced", "3", 6)
	pay("raced", "2", 5.5)
	racedDismissal := decide("raced", "dismissed", "3", 5)

	mustExec(t, f.db, `DROP TABLE public.unrequested_arrival_dismissals`)
	mustExec(t, f.db, migrationText(t, dismissalCoverVersion+".up.sql"))

	var covered []struct {
		Effect   uuid.UUID `gorm:"column:chain_effect_id"`
		Incident uuid.UUID `gorm:"column:incident_id"`
	}
	if err := f.db.Raw(`SELECT chain_effect_id, incident_id FROM unrequested_arrival_dismissals ORDER BY 1`).
		Scan(&covered).Error; err != nil {
		t.Fatal(err)
	}
	got := map[uuid.UUID]uuid.UUID{}
	for _, row := range covered {
		got[row.Effect] = row.Incident
	}
	want := map[uuid.UUID]uuid.UUID{
		standingDismissed: standingDismissal,
		firstDust:         firstDismissal,
		secondDust:        secondDismissal,
		racedDust:         racedDismissal,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("covered = %v, want %v", got, want)
	}
	// What each pair now has undecided, as the door and the pass count it.
	var undecided []string
	if err := f.db.Raw(`
		SELECT deposit.external_id || ' ' || trim_scale(sum(arrival.amount))::text
		  FROM unrequested_arrivals AS arrival JOIN deposit_wallets AS deposit ON deposit.id = arrival.deposit_wallet_id
		 WHERE NOT EXISTS (SELECT 1 FROM unrequested_arrival_dismissals AS dismissal
		                    WHERE dismissal.chain_effect_id = arrival.chain_effect_id)
		 GROUP BY deposit.external_id ORDER BY 1`).Scan(&undecided).Error; err != nil {
		t.Fatal(err)
	}
	slices.Sort(undecided)
	left := []string{"customer-raced 2", "customer-reorged 3", "customer-standing 3"}
	if slices.Sort(left); !reflect.DeepEqual(undecided, left) {
		t.Fatalf("undecided after the upgrade = %q, want %q", undecided, left)
	}
}
