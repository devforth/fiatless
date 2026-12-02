package ops

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"fiatless/internal/depositrecon"
	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const (
	paymentArrivalsConsoleAction = "admin_console.unrequested_arrivals.decide"
	// Why the payment door refused: the database's lock table, which every session shares, was full.
	ArrivalsExceedLockTable = "arrivals_exceed_lock_table"
	// Why the console's accept refused: it would name more arrivals than ConsoleAcceptArrivals.
	ArrivalsExceedConsole = "arrivals_exceed_console"
)

// The most arrivals the console's accept names in one decision: naming rewrites each, and the console waits 60 s.
const ConsoleAcceptArrivals = 100_000

// One payment and what it left undecided at customer addresses, per asset.
type PaymentReview struct {
	TransactionID uuid.UUID         `json:"transaction_id"`
	NetworkID     uuid.UUID         `json:"network_id"`
	TxHash        string            `json:"tx_hash"`
	Arrivals      []PaymentArrivals `json:"arrivals"`
}

// One payment's open unrequested arrivals of one asset: the open incidents holding an undecided arrival of it. The
// payment's own fields are the review's, said once.
type PaymentArrivals struct {
	TransactionID uuid.UUID `json:"-"`
	NetworkID     uuid.UUID `json:"-"`
	TxHash        string    `json:"-"`
	ChainAssetID  uuid.UUID `json:"asset_id"`
	Symbol        string    `json:"symbol"`
	Incidents     int       `json:"incidents"`
	// What is undecided at those addresses, any payment's, and its review.
	Amount string `json:"amount"`
	Review string `json:"review"`
	// The incidents that also hold another payment's undecided arrival, decided with this one's, and that amount.
	Shared       int    `json:"shared_incidents"`
	SharedAmount string `json:"shared_amount"`
}

type ResolvePaymentArrivalsRequest struct {
	TransactionID uuid.UUID
	ChainAssetID  uuid.UUID
	// accept | dismiss
	Outcome string
	// What payment-arrivals showed the operator: anything else undecided there is refused, never decided.
	ExpectedIncidents int
	ExpectedAmount    string
	Review            string
	Operator          string
	Reason            string
	// The console's: the audit row it wrote before calling. The CLI has none.
	ConsoleAuditEventID uuid.UUID
	// Tests lower ConsoleAcceptArrivals here, so a few arrivals cross it; zero is the constant.
	ConsoleAcceptLimit int
}

type ResolvedPaymentArrivals struct {
	TransactionID uuid.UUID `json:"transaction_id"`
	NetworkID     uuid.UUID `json:"network_id"`
	ChainAssetID  uuid.UUID `json:"asset_id"`
	// accepted or dismissed.
	Status    string `json:"status"`
	Incidents int    `json:"incidents"`
	// What the incidents' decisions credit or cover, together.
	Amount       string    `json:"amount"`
	DecidedBy    string    `json:"by"`
	DecidedAt    time.Time `json:"at"`
	Reason       string    `json:"reason"`
	AuditEventID uuid.UUID `json:"audit_event_id"`
	// The decision's console audit row; nil for one the CLI made.
	ConsoleAuditEventID *uuid.UUID `json:"console_audit_event_id"`
	// Accept only: the transactions whose effects now name a customer's wallet.
	Transactions int `json:"transactions"`
}

// What a payment left undecided at customer addresses, per asset, as resolve-payment-arrivals takes it back.
func ReviewPaymentArrivals(ctx context.Context, db *gorm.DB, transactionID uuid.UUID) (PaymentReview, error) {
	if db == nil || transactionID == uuid.Nil {
		return PaymentReview{}, fmt.Errorf("%w: a payment is required", ErrInvalidUnrequestedArrival)
	}
	reviewed := PaymentReview{TransactionID: transactionID, Arrivals: []PaymentArrivals{}}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		switch err := tx.Raw(`SELECT blockchain_id, COALESCE(tx_hash, '') FROM chain_transactions WHERE id = ?`,
			transactionID).Row().Scan(&reviewed.NetworkID, &reviewed.TxHash); {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: no payment %s", ErrUnrequestedArrivalNotFound, transactionID)
		case err != nil:
			return fmt.Errorf("find the payment: %w", err)
		}
		var assets []uuid.UUID
		// Each event's effects by key; OFFSET 0 keeps stale statistics from planning every event against every effect.
		found := tx.Raw(`
			SELECT DISTINCT effect.chain_asset_id
			  FROM chain_transactions AS payment
			  LEFT JOIN chain_events AS event ON event.chain_transaction_id = payment.id
			  LEFT JOIN LATERAL (
			        SELECT effect.chain_asset_id FROM chain_effects AS effect
			         WHERE effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
			           AND effect.wallet_id IS NULL AND effect.kind = 'balance_delta' AND effect.amount > 0
			        OFFSET 0) AS effect ON true
			 WHERE payment.id = ?`, transactionID).Scan(&assets)
		if found.Error != nil {
			return fmt.Errorf("list the assets the payment paid: %w", found.Error)
		}
		for _, asset := range assets {
			if asset == uuid.Nil {
				continue
			}
			arrivals, _, err := paymentArrivals(tx, transactionID, asset)
			if err != nil {
				return err
			}
			if arrivals.Incidents > 0 {
				reviewed.Arrivals = append(reviewed.Arrivals, arrivals)
			}
		}
		return nil
	})
	return reviewed, err
}

// Decides every open incident holding an undecided arrival of the payment in the asset, as ResolveArrival decides
// each, in one transaction: all of them or none. A repeat returns the first decision and writes nothing.
func ResolvePaymentArrivals(
	ctx context.Context, db *gorm.DB, request ResolvePaymentArrivalsRequest,
) (ResolvedPaymentArrivals, bool, error) {
	reason, operator := strings.TrimSpace(request.Reason), strings.TrimSpace(request.Operator)
	status := map[string]string{ArrivalAccept: "accepted", ArrivalDismiss: "dismissed"}[request.Outcome]
	if db == nil || request.TransactionID == uuid.Nil || request.ChainAssetID == uuid.Nil || operator == "" ||
		status == "" {
		return ResolvedPaymentArrivals{}, false, fmt.Errorf(
			"%w: a payment, an asset, an operator and accept or dismiss are required", ErrInvalidUnrequestedArrival)
	}
	if refusal := auditTextRefusal(operator, reason, 200); refusal != "" {
		return ResolvedPaymentArrivals{}, false, fmt.Errorf("%w: %s", ErrInvalidUnrequestedArrival, refusal)
	}
	expected, err := ledger.ParseExactAmount(strings.TrimSpace(request.ExpectedAmount))
	review := strings.TrimSpace(request.Review)
	switch {
	case request.ExpectedIncidents <= 0:
		return ResolvedPaymentArrivals{}, false, fmt.Errorf("%w: the incidents must be the count payment-arrivals "+
			"prints", ErrInvalidUnrequestedArrival)
	case err != nil || expected.Coefficient().Sign() <= 0:
		return ResolvedPaymentArrivals{}, false, fmt.Errorf("%w: the amount must be a positive exact amount",
			ErrInvalidUnrequestedArrival)
	case !arrivalReview.MatchString(review):
		return ResolvedPaymentArrivals{}, false, fmt.Errorf("%w: the review must be the 16 hex characters "+
			"payment-arrivals prints", ErrInvalidUnrequestedArrival)
	}
	resolved := ResolvedPaymentArrivals{TransactionID: request.TransactionID, ChainAssetID: request.ChainAssetID}
	if request.ConsoleAuditEventID != uuid.Nil {
		resolved.ConsoleAuditEventID = &request.ConsoleAuditEventID
	}
	decided := false
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		person := operator
		if request.ConsoleAuditEventID != uuid.Nil {
			var err error
			if person, err = paymentArrivalsConsoleActor(tx, request, expected, review, reason); err != nil {
				return err
			}
		}
		seen, incidents, err := paymentArrivals(tx, request.TransactionID, request.ChainAssetID)
		if err != nil {
			return err
		}
		resolved.NetworkID = seen.NetworkID
		if len(incidents) == 0 {
			return repeatPaymentDecision(tx, &resolved, status)
		}
		bound := cmp.Or(request.ConsoleAcceptLimit, ConsoleAcceptArrivals)
		if arrivals := arrivedAt(incidents); request.Outcome == ArrivalAccept &&
			request.ConsoleAuditEventID != uuid.Nil && arrivals > bound {
			return &UnrequestedArrivalRefusal{Code: ArrivalsExceedConsole, Message: fmt.Sprintf(
				"accepting names the %d arrivals at these %d addresses, more than the console names in one decision "+
					"(%d); accept them with fiatless resolve-payment-arrivals, which has no wait (runbook: unrequested "+
					"arrivals); nothing changed", arrivals, len(incidents), bound)}
		}
		wallets := make([]uuid.UUID, len(incidents))
		for index, incident := range incidents {
			wallets[index] = incident.DepositWalletID
		}
		// resolve-arrival's locks at every address, in its order; the wallets' in id order, as the worker takes them.
		if request.Outcome == ArrivalAccept {
			if err := holdPaymentsAt(tx, request.ChainAssetID, wallets, ""); err != nil {
				return err
			}
			if err := tx.Exec(`
				SELECT pg_advisory_xact_lock(naming.key)
				  FROM (SELECT DISTINCT unrequested_arrival_naming_key(wanted.id, ?::uuid) AS key
				          FROM unnest(?::uuid[]) AS wanted (id)
				         ORDER BY 1) AS naming`, request.ChainAssetID, uuidArray(wallets)).Error; err != nil {
				return fmt.Errorf("wait for the addresses' writes of the asset: %w", err)
			}
			if err := holdPaymentsAt(tx, request.ChainAssetID, wallets, "NOWAIT"); err != nil {
				return arrivedWhileWaiting(err, "one of the addresses")
			}
		}
		// One statement for every wallet; past 1,000 keys it locks the incidents table instead, as a follow does.
		if err := depositrecon.LockArrivals(tx, wallets...); err != nil {
			return err
		}
		// Read again under the locks: a set that changed meanwhile is refused below, on what the decision covers.
		_, incidents, err = paymentArrivals(tx, request.TransactionID, request.ChainAssetID)
		if err != nil {
			return err
		}
		// Decided while this call waited, as by a second click: the first decision answers.
		if len(incidents) == 0 {
			return repeatPaymentDecision(tx, &resolved, status)
		}
		targets, err := lockPaymentIncidents(tx, seen, incidents)
		if err != nil {
			return err
		}
		if request.Outcome == ArrivalAccept {
			if err := refuseUndepositable(tx, seen, targets); err != nil {
				return err
			}
		}
		var decisions map[uuid.UUID]arrivalDecision
		var reviewed string
		if request.Outcome == ArrivalAccept {
			decisions, reviewed, resolved.Transactions, err = acceptPaymentArrivals(tx, seen, incidents, targets)
		} else {
			decisions, reviewed, err = dismissPaymentArrivals(tx, incidents)
		}
		if err != nil {
			return err
		}
		// Compared on what the deciding statement covered, as resolve-arrival compares.
		undecided, amount := ledger.ExactAmount{}, ledger.ExactAmount{}
		for _, incident := range incidents {
			decision := decisions[incident.ID]
			if undecided, err = addAmount(undecided, decision.Undecided); err == nil {
				amount, err = addAmount(amount, decision.Amount)
			}
			if err != nil {
				return fmt.Errorf("read what incident %s's decision covers: %w", incident.ID, err)
			}
		}
		if len(incidents) != request.ExpectedIncidents || undecided.Cmp(expected) != 0 || reviewed != review {
			return &UnrequestedArrivalRefusal{Code: ArrivalChanged, Message: fmt.Sprintf(
				"%d incidents hold %s %s undecided of the payment now (review %s), not the %d holding %s (review "+
					"%s) you reviewed; review it again with payment-arrivals", len(incidents), undecided, seen.Symbol,
				reviewed, request.ExpectedIncidents, expected, review)}
		}
		if request.Outcome == ArrivalAccept {
			if refusal, err := paymentCustodyRefusal(tx, seen, incidents, targets, decisions); err != nil {
				return err
			} else if refusal != nil {
				return refusal
			}
		}
		metadata := map[string]any{
			"reason": reason, "blockchain_id": seen.NetworkID.String(), "chain_asset_id": seen.ChainAssetID.String(),
			"incidents": len(incidents), "amount": amount.String(), "expected_amount": expected.String(),
			"review": review,
		}
		if request.Outcome == ArrivalAccept {
			metadata["transactions"] = resolved.Transactions
		}
		if request.ConsoleAuditEventID != uuid.Nil {
			metadata["console_audit_event_id"], metadata["api_key"] = request.ConsoleAuditEventID.String(), operator
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: person, Action: "unrequested_arrival.payment_" + status,
			TargetType: "chain_transaction", TargetID: request.TransactionID.String(),
			Before: map[string]any{"status": "open"}, After: map[string]any{"status": status},
			Metadata: metadata,
		})
		if err != nil {
			return err
		}
		ids, amounts := make([]uuid.UUID, len(incidents)), make([]string, len(incidents))
		for index, incident := range incidents {
			ids[index], amounts[index] = incident.ID, decisions[incident.ID].Amount
		}
		closed := tx.Exec(`
			UPDATE unrequested_arrival_incidents AS incident
			   SET status = ?, amount = decided.amount, closed_at = clock_timestamp(), decided_by = ?,
			       decision_reason = ?, audit_event_id = ?
			  FROM unnest(?::uuid[], ?::numeric[]) AS decided (id, amount)
			 WHERE incident.id = decided.id AND incident.status = 'open'`, status, person, reason, auditID,
			uuidArray(ids), "{"+strings.Join(amounts, ",")+"}")
		if closed.Error != nil {
			return fmt.Errorf("close the payment's unrequested arrivals: %w", closed.Error)
		}
		if closed.RowsAffected != int64(len(incidents)) {
			return fmt.Errorf("closed %d of the payment's %d unrequested arrivals", closed.RowsAffected, len(incidents))
		}
		resolved.Status, resolved.Incidents, resolved.Amount = status, len(incidents), amount.String()
		resolved.DecidedBy, resolved.Reason, resolved.AuditEventID = person, reason, auditID
		decided = true
		return tx.Raw(`SELECT occurred_at FROM audit_events WHERE id = ?`, auditID).Row().Scan(&resolved.DecidedAt)
	})
	var databaseError *pgconn.PgError
	if errors.As(err, &databaseError) && databaseError.Code == "53200" {
		return ResolvedPaymentArrivals{}, false, &UnrequestedArrivalRefusal{Code: ArrivalsExceedLockTable,
			Message: fmt.Sprintf("deciding these %d incidents ran out of the database's lock table, which every "+
				"session shares: find who holds the locks and raise max_locks_per_transaction (runbook 5A, out of "+
				"shared memory), or decide each with resolve-arrival; nothing changed", request.ExpectedIncidents)}
	}
	if err != nil {
		return ResolvedPaymentArrivals{}, false, err
	}
	return resolved, decided, nil
}

// holdPayments at every wallet's address: blocking before the naming lock, NOWAIT under it. Each address's effects by
// index in a fenced lateral: stale statistics once probed every effect of the asset with the whole wallet array.
func holdPaymentsAt(tx *gorm.DB, assetID uuid.UUID, wallets []uuid.UUID, wait string) error {
	var held []uuid.UUID
	if err := tx.Raw(`
		SELECT payment.id FROM chain_transactions AS payment
		 WHERE payment.id IN (
		       SELECT event.chain_transaction_id
		         FROM unnest(?::uuid[]) AS wanted (id)
		         JOIN deposit_wallets AS deposit ON deposit.id = wanted.id
		         JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = deposit.blockchain_id
		        CROSS JOIN LATERAL (
		              SELECT effect.event_id, effect.blockchain_id FROM chain_effects AS effect
		               WHERE effect.blockchain_id = deposit.blockchain_id AND effect.chain_asset_id = ?
		                 AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address)
		                                           ELSE deposit.address END
		                 AND effect.wallet_id IS NULL
		              OFFSET 0) AS effect
		         JOIN chain_events AS event
		           ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id)
		 ORDER BY payment.id
		   FOR KEY SHARE OF payment `+wait, uuidArray(wallets), assetID).Scan(&held).Error; err != nil {
		return fmt.Errorf("hold the transactions that paid the addresses: %w", err)
	}
	return nil
}

// An open incident holding an undecided arrival of the payment, with every arrival at its address in the asset.
type paymentIncident struct {
	ID, DepositWalletID uuid.UUID
	// Every payment's arrivals there, the dismissed too, and what no dismissal covers yet.
	arrived, undecided []uuid.UUID
}

// What an accept names at the incidents' addresses, besides their life below the floor.
func arrivedAt(incidents []paymentIncident) int {
	total := 0
	for _, incident := range incidents {
		total += len(incident.arrived)
	}
	return total
}

// What the payment left open of the asset, read now: the summary payment-arrivals prints and the incidents behind it,
// in deposit wallet order.
func paymentArrivals(tx *gorm.DB, transactionID, assetID uuid.UUID) (PaymentArrivals, []paymentIncident, error) {
	summary := PaymentArrivals{TransactionID: transactionID, ChainAssetID: assetID}
	found := tx.Raw(`
		SELECT payment.blockchain_id, COALESCE(payment.tx_hash, '') AS tx_hash, coin.symbol
		  FROM chain_transactions AS payment
		  JOIN chain_assets AS asset ON asset.id = ? AND asset.blockchain_id = payment.blockchain_id
		  JOIN coins AS coin ON coin.id = asset.coin_id
		 WHERE payment.id = ?`, assetID, transactionID).
		Row().Scan(&summary.NetworkID, &summary.TxHash, &summary.Symbol)
	if errors.Is(found, sql.ErrNoRows) {
		return summary, nil, fmt.Errorf("%w: no payment %s on the network of asset %s", ErrUnrequestedArrivalNotFound,
			transactionID, assetID)
	}
	if found != nil {
		return summary, nil, fmt.Errorf("find the payment: %w", found)
	}
	var candidates []struct {
		ID              uuid.UUID `gorm:"column:id"`
		DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
	}
	if err := tx.Raw(paymentCandidatesSQL, transactionID, assetID, assetID).Scan(&candidates).Error; err != nil {
		return summary, nil, fmt.Errorf("find the payment's open incidents: %w", err)
	}
	if len(candidates) == 0 {
		return summary, nil, nil
	}
	wallets := make([]uuid.UUID, len(candidates))
	for index, candidate := range candidates {
		wallets[index] = candidate.DepositWalletID
	}
	var arrivals []struct {
		DepositWalletID uuid.UUID          `gorm:"column:deposit_wallet_id"`
		TransactionID   uuid.UUID          `gorm:"column:chain_transaction_id"`
		EffectID        uuid.UUID          `gorm:"column:chain_effect_id"`
		Amount          ledger.ExactAmount `gorm:"column:amount"`
		Dismissed       bool               `gorm:"column:dismissed"`
	}
	if err := tx.Raw(heldArrivalsSQL, uuidArray(wallets), assetID).Scan(&arrivals).Error; err != nil {
		return summary, nil, fmt.Errorf("count the unrequested arrivals at the payment's addresses: %w", err)
	}
	type tally struct {
		incident      paymentIncident
		paid          bool
		amount, other ledger.ExactAmount
	}
	byWallet := make(map[uuid.UUID]*tally, len(candidates))
	for _, candidate := range candidates {
		byWallet[candidate.DepositWalletID] = &tally{
			incident: paymentIncident{ID: candidate.ID, DepositWalletID: candidate.DepositWalletID},
		}
	}
	for _, arrival := range arrivals {
		held := byWallet[arrival.DepositWalletID]
		held.incident.arrived = append(held.incident.arrived, arrival.EffectID)
		if arrival.Dismissed {
			continue
		}
		held.incident.undecided = append(held.incident.undecided, arrival.EffectID)
		var err error
		if held.amount, err = held.amount.Add(arrival.Amount); err != nil {
			return summary, nil, err
		}
		if arrival.TransactionID == transactionID {
			held.paid = true
		} else if held.other, err = held.other.Add(arrival.Amount); err != nil {
			return summary, nil, err
		}
	}
	var incidents []paymentIncident
	var undecided []uuid.UUID
	amount, shared := ledger.ExactAmount{}, ledger.ExactAmount{}
	for _, candidate := range candidates {
		held := byWallet[candidate.DepositWalletID]
		if !held.paid {
			continue
		}
		incidents = append(incidents, held.incident)
		undecided = append(undecided, held.incident.undecided...)
		var err error
		if amount, err = amount.Add(held.amount); err != nil {
			return summary, nil, err
		}
		if !held.other.IsZero() {
			summary.Shared++
			if shared, err = shared.Add(held.other); err != nil {
				return summary, nil, err
			}
		}
	}
	summary.Incidents, summary.Amount, summary.SharedAmount = len(incidents), amount.String(), shared.String()
	if err := tx.Raw(`SELECT unrequested_arrival_review(?::uuid[])`, uuidArray(undecided)).
		Row().Scan(&summary.Review); err != nil {
		return summary, nil, fmt.Errorf("review the payment's undecided arrivals: %w", err)
	}
	return summary, incidents, nil
}

// The open incidents of the asset at the addresses the payment credited it unnamed, by deposit wallet. Each step reads
// by key or index (an arm per address spelling, as the naming trigger reads wallets); the laterals and OFFSET 0 keep
// stale statistics from reordering them. Binds the payment and the asset twice.
const paymentCandidatesSQL = `
	WITH paid AS MATERIALIZED (
	    SELECT DISTINCT effect.blockchain_id, effect.address
	      FROM chain_events AS event
	     CROSS JOIN LATERAL (
	            SELECT effect.blockchain_id, effect.address, effect.chain_asset_id, effect.wallet_id, effect.kind,
	                   effect.amount
	              FROM chain_effects AS effect
	             WHERE effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
	            OFFSET 0) AS effect
	     WHERE event.chain_transaction_id = ? AND effect.chain_asset_id = ?
	       AND effect.wallet_id IS NULL AND effect.kind = 'balance_delta' AND effect.amount > 0
	)
	SELECT incident.id, incident.deposit_wallet_id
	  FROM paid
	 CROSS JOIN LATERAL (
	        SELECT deposit.id FROM deposit_wallets AS deposit
	         WHERE deposit.address = paid.address AND deposit.blockchain_id = paid.blockchain_id
	           AND EXISTS (SELECT 1 FROM chain_runtime_identities AS runtime
	                        WHERE runtime.blockchain_id = paid.blockchain_id AND runtime.namespace <> 'eip155')
	        UNION ALL
	        SELECT deposit.id FROM deposit_wallets AS deposit
	         WHERE lower(deposit.address) = paid.address AND deposit.blockchain_id = paid.blockchain_id
	           AND EXISTS (SELECT 1 FROM chain_runtime_identities AS runtime
	                        WHERE runtime.blockchain_id = paid.blockchain_id AND runtime.namespace = 'eip155')
	       ) AS deposit
	 CROSS JOIN LATERAL (
	        SELECT incident.id, incident.deposit_wallet_id FROM unrequested_arrival_incidents AS incident
	         WHERE incident.deposit_wallet_id = deposit.id AND incident.chain_asset_id = ? AND incident.status = 'open'
	        OFFSET 0) AS incident
	 ORDER BY incident.deposit_wallet_id`

// unrequested_arrivals' rows of one asset at the wallets, with whether a dismissal covers each: the view's rule, its
// own-spend test asked once per payment, not once per row, as the worker's follow counts. Binds the wallets and the
// asset.
var heldArrivalsSQL = `
	WITH holder AS MATERIALIZED (
	    SELECT NULL::uuid AS incident_id, ` + depositrecon.ArrivalHolder + `
	     WHERE deposit.id = ANY (?::uuid[]) AND deposit.status = 'active'
	), ` + depositrecon.ArrivalsAtHolders(" AND effect.chain_asset_id = ?") + `
	SELECT unsent.deposit_wallet_id, unsent.chain_transaction_id, unsent.chain_effect_id, unsent.amount,
	       EXISTS (SELECT 1 FROM unrequested_arrival_dismissals AS dismissal
	                WHERE dismissal.chain_effect_id = unsent.chain_effect_id) AS dismissed
	  FROM unsent
	 ORDER BY unsent.deposit_wallet_id, unsent.chain_effect_id`

// resolve-arrival's refusal of an asset whose deposits are off, when any of the addresses did not request it.
func refuseUndepositable(tx *gorm.DB, seen PaymentArrivals, targets map[uuid.UUID]paymentTarget) error {
	unrequested := false
	for _, target := range targets {
		unrequested = unrequested || !target.Requested
	}
	if !unrequested {
		return nil
	}
	var depositable bool
	if err := tx.Raw(`
		SELECT EXISTS (SELECT 1 FROM chain_asset_states AS state
		                WHERE state.chain_asset_id = ? AND state.blockchain_id = ?
		                  AND state.state = 'active' AND state.deposit_enabled)`, seen.ChainAssetID, seen.NetworkID).
		Row().Scan(&depositable); err != nil {
		return fmt.Errorf("read whether the asset takes deposits: %w", err)
	}
	if depositable {
		return nil
	}
	return &UnrequestedArrivalRefusal{Code: ArrivalNotDepositable, Message: "the asset takes no deposits on this " +
		"network; turn an active asset's deposits on with enable-asset-deposit first, or dismiss the arrivals"}
}

func addAmount(sum ledger.ExactAmount, amount string) (ledger.ExactAmount, error) {
	parsed, err := ledger.ParseExactAmount(amount)
	if err != nil {
		return sum, err
	}
	return sum.Add(parsed)
}

type paymentTarget struct {
	arrivalTarget
	Requested bool
}

// Each incident locked, as resolve-arrival locks its own, with its address as resolve-arrival reads it.
func lockPaymentIncidents(
	tx *gorm.DB, seen PaymentArrivals, incidents []paymentIncident,
) (map[uuid.UUID]paymentTarget, error) {
	ids := make([]uuid.UUID, len(incidents))
	for index, incident := range incidents {
		ids[index] = incident.ID
	}
	var rows []struct {
		IncidentID      uuid.UUID `gorm:"column:id"`
		DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
		WalletID        uuid.UUID `gorm:"column:wallet_id"`
		ExternalID      string    `gorm:"column:external_id"`
		Stored          string    `gorm:"column:stored"`
		Floor           *int64    `gorm:"column:history_floor_position"`
		History         string    `gorm:"column:history_sync_status"`
		Requested       bool      `gorm:"column:requested"`
	}
	if err := tx.Raw(`
		SELECT incident.id, incident.deposit_wallet_id, deposit.wallet_id, deposit.external_id,
		       CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END AS stored,
		       deposit.history_floor_position, deposit.history_sync_status,
		       EXISTS (SELECT 1 FROM deposit_wallet_accepted_assets AS requested
		                WHERE requested.deposit_wallet_id = incident.deposit_wallet_id
		                  AND requested.chain_asset_id = incident.chain_asset_id) AS requested
		  FROM unrequested_arrival_incidents AS incident
		  JOIN deposit_wallets AS deposit ON deposit.id = incident.deposit_wallet_id
		  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = incident.blockchain_id
		 WHERE incident.id = ANY (?::uuid[]) AND incident.status = 'open'
		 ORDER BY incident.id
		   FOR UPDATE OF incident`, uuidArray(ids)).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("lock the payment's unrequested arrivals: %w", err)
	}
	if len(rows) != len(incidents) {
		return nil, &UnrequestedArrivalRefusal{Code: ArrivalChanged, Message: "the payment's open incidents changed " +
			"while the door took them; review it again with payment-arrivals"}
	}
	targets := make(map[uuid.UUID]paymentTarget, len(rows))
	for _, row := range rows {
		targets[row.IncidentID] = paymentTarget{Requested: row.Requested, arrivalTarget: arrivalTarget{
			NetworkID: seen.NetworkID, DepositWalletID: row.DepositWalletID, ChainAssetID: seen.ChainAssetID,
			WalletID: row.WalletID, ExternalID: row.ExternalID, Stored: row.Stored, Floor: row.Floor,
			History: row.History, Symbol: seen.Symbol,
		}}
	}
	return targets, nil
}

// The wallets of the asset's addresses, by the target's deposit wallet ids. Binds the wallets.
const paymentTargetsSQL = `
	SELECT deposit.id AS deposit_wallet_id, deposit.wallet_id, deposit.history_floor_position AS floor,
	       CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END AS stored
	  FROM deposit_wallets AS deposit
	  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = deposit.blockchain_id
	 WHERE deposit.id = ANY (?::uuid[])`

// acceptArrival at every address in one statement: names each one's arrivals and its life below its floor. Binds the
// wallets, the arrivals and their wallets, then the network and the asset. The floor arm reads each address by index
// (OFFSET 0): flattened, stale statistics hash-joined the asset's whole history against every address.
var namePaymentArrivalsSQL = `
	WITH target AS MATERIALIZED (` + paymentTargetsSQL + `),
	chosen AS (
	    SELECT chain_effect_id, deposit_wallet_id, wallet_id, bool_or(arrived) AS arrived
	      FROM (SELECT arrival.chain_effect_id, target.deposit_wallet_id, target.wallet_id, true AS arrived
	              FROM unnest(?::uuid[], ?::uuid[]) AS arrival (chain_effect_id, deposit_wallet_id)
	              JOIN target USING (deposit_wallet_id)
	            UNION ALL
	            SELECT movement.id, target.deposit_wallet_id, target.wallet_id, false
	              FROM target CROSS JOIN LATERAL (` + movementsAt("target.floor", "target.stored") + `
	                   OFFSET 0) AS movement
	             WHERE movement.wallet_id IS NULL AND movement.earlier) AS candidate
	     GROUP BY chain_effect_id, deposit_wallet_id, wallet_id
	), named AS (
	    UPDATE chain_effects AS effect SET wallet_id = chosen.wallet_id
	      FROM chosen, chain_events AS event
	     WHERE chosen.chain_effect_id = effect.id AND effect.wallet_id IS NULL
	       AND event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
	    RETURNING chosen.deposit_wallet_id, effect.id AS chain_effect_id, event.chain_transaction_id,
	              event.blockchain_id, effect.amount, chosen.arrived,
	              NOT EXISTS (SELECT 1 FROM unrequested_arrival_dismissals AS dismissal
	                           WHERE dismissal.chain_effect_id = effect.id) AS undecided
	), visible AS (
	    INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
	    SELECT DISTINCT chain_transaction_id, blockchain_id, 'deposit' FROM named
	    ON CONFLICT (chain_transaction_id, role) DO NOTHING
	)
	SELECT deposit_wallet_id, trim_scale(COALESCE(sum(amount), 0))::text AS amount,
	       trim_scale(COALESCE(sum(amount) FILTER (WHERE arrived AND undecided), 0))::text AS undecided,
	       trim_scale(COALESCE(sum(amount) FILTER (WHERE arrived), 0))::text AS arrived,
	       (SELECT unrequested_arrival_review(COALESCE(array_agg(chain_effect_id) FILTER (WHERE arrived AND undecided),
	                                                   '{}')) FROM named) AS review,
	       (SELECT count(DISTINCT chain_transaction_id) FROM named) AS transactions
	  FROM named
	 GROUP BY deposit_wallet_id`

// Requests the asset at each address that lacks it, then names what acceptArrival names there.
func acceptPaymentArrivals(
	tx *gorm.DB, seen PaymentArrivals, incidents []paymentIncident, targets map[uuid.UUID]paymentTarget,
) (map[uuid.UUID]arrivalDecision, string, int, error) {
	var wallets, unrequested, arrivals, holders []uuid.UUID
	for _, incident := range incidents {
		wallets = append(wallets, incident.DepositWalletID)
		if !targets[incident.ID].Requested {
			unrequested = append(unrequested, incident.DepositWalletID)
		}
		for _, effect := range incident.arrived {
			arrivals, holders = append(arrivals, effect), append(holders, incident.DepositWalletID)
		}
	}
	if len(unrequested) > 0 {
		if err := tx.Exec(`
			INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
			SELECT wanted.id, state.blockchain_id, state.chain_asset_id, state.allowlist_revision
			  FROM unnest(?::uuid[]) AS wanted (id)
			  JOIN chain_asset_states AS state ON state.chain_asset_id = ? AND state.blockchain_id = ?`,
			uuidArray(unrequested), seen.ChainAssetID, seen.NetworkID).Error; err != nil {
			return nil, "", 0, fmt.Errorf("request the asset for the addresses: %w", err)
		}
	}
	// Named and embedded: GORM maps no field of an unexported embedded struct.
	var rows []struct {
		DepositWalletID uuid.UUID       `gorm:"column:deposit_wallet_id"`
		Decision        arrivalDecision `gorm:"embedded"`
	}
	if err := tx.Raw(namePaymentArrivalsSQL, uuidArray(wallets), uuidArray(arrivals), uuidArray(holders),
		seen.NetworkID, seen.ChainAssetID).Scan(&rows).Error; err != nil {
		return nil, "", 0, fmt.Errorf("name the wallets on what arrived: %w", err)
	}
	byWallet := make(map[uuid.UUID]arrivalDecision, len(rows))
	review, transactions := "", 0
	for _, row := range rows {
		byWallet[row.DepositWalletID] = row.Decision
		review, transactions = row.Decision.Review, row.Decision.Transactions
	}
	decisions := make(map[uuid.UUID]arrivalDecision, len(incidents))
	for _, incident := range incidents {
		decision, named := byWallet[incident.DepositWalletID]
		if !named {
			decision = arrivalDecision{Amount: "0", Undecided: "0", Arrived: "0"}
		}
		decisions[incident.ID] = decision
	}
	return decisions, review, transactions, nil
}

// dismissArrival for every incident in one statement. Binds the effects and their incidents.
const dismissPaymentArrivalsSQL = `
	WITH covered AS (
	    INSERT INTO unrequested_arrival_dismissals (chain_effect_id, incident_id)
	    SELECT covered.chain_effect_id, covered.incident_id
	      FROM unnest(?::uuid[], ?::uuid[]) AS covered (chain_effect_id, incident_id)
	    RETURNING chain_effect_id, incident_id
	)
	SELECT covered.incident_id, trim_scale(sum(effect.amount))::text AS amount,
	       (SELECT unrequested_arrival_review(array_agg(chain_effect_id)) FROM covered) AS review
	  FROM covered JOIN chain_effects AS effect ON effect.id = covered.chain_effect_id
	 GROUP BY covered.incident_id`

func dismissPaymentArrivals(
	tx *gorm.DB, incidents []paymentIncident,
) (map[uuid.UUID]arrivalDecision, string, error) {
	var effects, owners []uuid.UUID
	for _, incident := range incidents {
		for _, effect := range incident.undecided {
			effects, owners = append(effects, effect), append(owners, incident.ID)
		}
	}
	var rows []struct {
		IncidentID uuid.UUID `gorm:"column:incident_id"`
		Amount     string    `gorm:"column:amount"`
		Review     string    `gorm:"column:review"`
	}
	if err := tx.Raw(dismissPaymentArrivalsSQL, uuidArray(effects), uuidArray(owners)).Scan(&rows).Error; err != nil {
		return nil, "", fmt.Errorf("cover what is undecided: %w", err)
	}
	decisions := make(map[uuid.UUID]arrivalDecision, len(incidents))
	review := ""
	for _, row := range rows {
		decisions[row.IncidentID] = arrivalDecision{Amount: row.Amount, Undecided: row.Amount}
		review = row.Review
	}
	for _, incident := range incidents {
		if _, covered := decisions[incident.ID]; !covered {
			decisions[incident.ID] = arrivalDecision{Amount: "0", Undecided: "0"}
		}
	}
	return decisions, review, nil
}

// resolve-arrival's custody check at every address, read in one statement after the names; the first refusal names
// its customer and how many more are refused. Binds the wallets, the network and the asset.
var paymentCustodySQL = `
	SELECT target.deposit_wallet_id, figure.*
	  FROM (` + paymentTargetsSQL + `) AS target
	 CROSS JOIN LATERAL (` + custodyOf(movementsAt("target.floor", "target.stored")) + `) AS figure`

func paymentCustodyRefusal(
	tx *gorm.DB, seen PaymentArrivals, incidents []paymentIncident, targets map[uuid.UUID]paymentTarget,
	decisions map[uuid.UUID]arrivalDecision,
) (*UnrequestedArrivalRefusal, error) {
	wallets := make([]uuid.UUID, len(incidents))
	for index, incident := range incidents {
		wallets[index] = incident.DepositWalletID
	}
	var rows []struct {
		DepositWalletID uuid.UUID     `gorm:"column:deposit_wallet_id"`
		Figure          custodyFigure `gorm:"embedded"`
	}
	if err := tx.Raw(paymentCustodySQL, uuidArray(wallets), seen.NetworkID, seen.ChainAssetID).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read what the addresses hold: %w", err)
	}
	figures := make(map[uuid.UUID]custodyFigure, len(rows))
	for _, row := range rows {
		figures[row.DepositWalletID] = row.Figure
	}
	var first *UnrequestedArrivalRefusal
	firstCustomer, refused := "", 0
	for _, incident := range incidents {
		target := targets[incident.ID]
		figure, read := figures[incident.DepositWalletID]
		if !read {
			return nil, fmt.Errorf("read what the address of incident %s holds: no figure came back", incident.ID)
		}
		refusal, err := custodyRefusal(target.arrivalTarget, decisions[incident.ID], figure)
		if err != nil {
			return nil, err
		}
		if refusal == nil {
			continue
		}
		refused++
		if first == nil {
			first, firstCustomer = refusal, target.ExternalID
		}
	}
	if first == nil {
		return nil, nil
	}
	return &UnrequestedArrivalRefusal{Code: first.Code, Message: fmt.Sprintf(
		"%d of the %d incidents are refused; nothing was decided. Customer %s first: %s. Decide those with "+
			"resolve-arrival, or wait as it says, then review the payment again", refused, len(incidents),
		firstCustomer, first.Message)}, nil
}

// A payment with nothing open: the decision that closed it, or a refusal naming why nothing is left.
func repeatPaymentDecision(tx *gorm.DB, resolved *ResolvedPaymentArrivals, status string) error {
	var earlier struct {
		ID           uuid.UUID      `gorm:"column:id"`
		Action       string         `gorm:"column:action"`
		ActorID      string         `gorm:"column:actor_id"`
		OccurredAt   time.Time      `gorm:"column:occurred_at"`
		Reason       sql.NullString `gorm:"column:reason"`
		Incidents    sql.NullString `gorm:"column:incidents"`
		Amount       sql.NullString `gorm:"column:amount"`
		Transactions sql.NullString `gorm:"column:transactions"`
		Console      *uuid.UUID     `gorm:"column:console_audit_event_id"`
	}
	found := tx.Raw(`
		SELECT id, action, actor_id, occurred_at, metadata ->> 'reason' AS reason,
		       metadata ->> 'incidents' AS incidents, metadata ->> 'amount' AS amount,
		       metadata ->> 'transactions' AS transactions,
		       (metadata ->> 'console_audit_event_id')::uuid AS console_audit_event_id
		  FROM audit_events
		 WHERE action IN ('unrequested_arrival.payment_accepted', 'unrequested_arrival.payment_dismissed')
		   AND target_type = 'chain_transaction' AND target_id = ? AND metadata ->> 'chain_asset_id' = ?
		 ORDER BY occurred_at DESC, id DESC
		 LIMIT 1`, resolved.TransactionID.String(), resolved.ChainAssetID.String()).Scan(&earlier)
	if found.Error != nil {
		return fmt.Errorf("find the payment's earlier decision: %w", found.Error)
	}
	if found.RowsAffected == 0 {
		return &UnrequestedArrivalRefusal{Code: ArrivalNotOpen, Message: "no open incident holds an undecided " +
			"arrival of the payment in the asset: none was unrequested, or each was decided or resolved already"}
	}
	if earlier.Action != "unrequested_arrival.payment_"+status {
		return &UnrequestedArrivalRefusal{Code: ArrivalNotOpen, Message: fmt.Sprintf(
			"the payment's arrivals were already %s; nothing is left to decide",
			strings.TrimPrefix(earlier.Action, "unrequested_arrival.payment_"))}
	}
	resolved.Status, resolved.DecidedBy, resolved.Reason, resolved.AuditEventID = status, earlier.ActorID,
		earlier.Reason.String, earlier.ID
	// The first decision's, never this request's: the repeat writes nothing.
	resolved.DecidedAt, resolved.ConsoleAuditEventID = earlier.OccurredAt, earlier.Console
	resolved.Amount = earlier.Amount.String
	resolved.Incidents, _ = strconv.Atoi(earlier.Incidents.String)
	resolved.Transactions, _ = strconv.Atoi(earlier.Transactions.String)
	return nil
}

// The console writes this row as fiatless_admin right before it calls: it must record this very decision.
func paymentArrivalsConsoleActor(
	tx *gorm.DB, request ResolvePaymentArrivalsRequest, expected ledger.ExactAmount, review, reason string,
) (string, error) {
	var audit struct {
		ActorType, ActorID, Action, TargetID                    string
		Asset, Decision, Incidents, Amount, Review, AuditReason sql.NullString
		Fresh                                                   bool
	}
	err := tx.Raw(`
		SELECT audit.actor_type, audit.actor_id, audit.action, audit.target_id,
		       audit.after_state ->> 'chain_asset_id', audit.after_state ->> 'decision',
		       audit.after_state ->> 'incidents', audit.after_state ->> 'amount', audit.after_state ->> 'review',
		       audit.after_state ->> 'reason',
		       audit.occurred_at BETWEEN clock_timestamp() - interval '5 minutes' AND clock_timestamp()
		  FROM audit_events AS audit WHERE audit.id = ?`, request.ConsoleAuditEventID).
		Row().Scan(&audit.ActorType, &audit.ActorID, &audit.Action, &audit.TargetID, &audit.Asset, &audit.Decision,
		&audit.Incidents, &audit.Amount, &audit.Review, &audit.AuditReason, &audit.Fresh)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: console audit event %s does not exist", ErrInvalidUnrequestedArrival,
			request.ConsoleAuditEventID)
	}
	if err != nil {
		return "", fmt.Errorf("read the console audit event: %w", err)
	}
	if audit.ActorType != "admin_user" || audit.Action != paymentArrivalsConsoleAction {
		return "", fmt.Errorf("%w: audit event %s is not a console operator's decision of a payment's arrivals",
			ErrInvalidUnrequestedArrival, request.ConsoleAuditEventID)
	}
	amount, amountErr := ledger.ParseExactAmount(audit.Amount.String)
	if !strings.EqualFold(audit.TargetID, request.TransactionID.String()) ||
		!strings.EqualFold(audit.Asset.String, request.ChainAssetID.String()) ||
		audit.Decision.String != request.Outcome || audit.Incidents.String != strconv.Itoa(request.ExpectedIncidents) ||
		amountErr != nil || amount.Cmp(expected) != 0 || audit.Review.String != review ||
		audit.AuditReason.String != reason {
		return "", fmt.Errorf("%w: console audit event %s records another decision", ErrInvalidUnrequestedArrival,
			request.ConsoleAuditEventID)
	}
	if !audit.Fresh {
		return "", fmt.Errorf("%w: console audit event %s is not from the last few minutes",
			ErrInvalidUnrequestedArrival, request.ConsoleAuditEventID)
	}
	return audit.ActorID, nil
}

// A uuid[] literal: GORM expands a slice argument into a list.
func uuidArray(ids []uuid.UUID) string {
	text := make([]string, len(ids))
	for index, id := range ids {
		text[index] = id.String()
	}
	return "{" + strings.Join(text, ",") + "}"
}
