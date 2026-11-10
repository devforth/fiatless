package ops

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"fiatless/internal/depositrecon"
	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// What an operator decides about money a customer address did not request.
const (
	ArrivalAccept  = "accept"
	ArrivalDismiss = "dismiss"
)

// Why the door refused.
const (
	ArrivalNotOpen           = "arrival_not_open"
	ArrivalNotDepositable    = "asset_not_depositable"
	ArrivalChanged           = "arrival_changed"
	ArrivalNotInCustody      = "arrival_not_in_custody"
	ArrivalHistoryIncomplete = "arrival_history_incomplete"
)

type UnrequestedArrivalRefusal struct {
	Code    string
	Message string
}

func (r *UnrequestedArrivalRefusal) Error() string { return r.Code + ": " + r.Message }

var (
	ErrInvalidUnrequestedArrival  = errors.New("invalid unrequested arrival decision")
	ErrUnrequestedArrivalNotFound = errors.New("no such unrequested arrival")
)

type ResolveArrivalRequest struct {
	IncidentID uuid.UUID
	// accept | dismiss
	Outcome string
	// The undecided amount the operator saw: one that changed since is refused, never decided at its new size.
	ExpectedAmount string
	// The incident query's review of the payments the operator saw: any other set is refused, even of that amount.
	Review   string
	Operator string
	Reason   string
}

var arrivalReview = regexp.MustCompile(`^[0-9a-f]{16}$`)

type ResolvedArrival struct {
	IncidentID      uuid.UUID
	NetworkID       uuid.UUID
	DepositWalletID uuid.UUID
	ExternalID      string
	ChainAssetID    uuid.UUID
	// accepted, dismissed, or resolved when nothing was left to decide.
	Status       string
	Amount       string
	DecidedBy    string
	Reason       string
	AuditEventID uuid.UUID
	// Accept only: the transactions whose effects now name the customer's wallet.
	Transactions int
}

// Accepts an unrequested arrival for the customer, as a payment of a requested asset, or dismisses it, crediting
// nothing, when exactly the amount the operator saw is undecided. A repeat returns the first decision and writes
// nothing (decided false).
func ResolveArrival(ctx context.Context, db *gorm.DB, request ResolveArrivalRequest) (ResolvedArrival, bool, error) {
	reason, operator := strings.TrimSpace(request.Reason), strings.TrimSpace(request.Operator)
	status := map[string]string{ArrivalAccept: "accepted", ArrivalDismiss: "dismissed"}[request.Outcome]
	if db == nil || request.IncidentID == uuid.Nil || operator == "" || status == "" {
		return ResolvedArrival{}, false, fmt.Errorf(
			"%w: an incident, an operator and accept or dismiss are required", ErrInvalidUnrequestedArrival)
	}
	if refusal := auditTextRefusal(operator, reason, 200); refusal != "" {
		return ResolvedArrival{}, false, fmt.Errorf("%w: %s", ErrInvalidUnrequestedArrival, refusal)
	}
	expected, err := ledger.ParseExactAmount(strings.TrimSpace(request.ExpectedAmount))
	if err != nil || expected.Coefficient().Sign() <= 0 {
		return ResolvedArrival{}, false, fmt.Errorf("%w: the amount must be a positive exact amount",
			ErrInvalidUnrequestedArrival)
	}
	review := strings.TrimSpace(request.Review)
	if !arrivalReview.MatchString(review) {
		return ResolvedArrival{}, false, fmt.Errorf("%w: the review must be the 16 hex characters the incident "+
			"query prints", ErrInvalidUnrequestedArrival)
	}
	var resolved ResolvedArrival
	decided, settled := false, false
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var incident arrivalTarget
		found := tx.Raw(`
			SELECT incident.blockchain_id, incident.deposit_wallet_id, incident.chain_asset_id, deposit.wallet_id,
			       deposit.external_id,
			       CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END AS stored,
			       deposit.history_floor_position, deposit.history_sync_status,
			       COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol
			  FROM unrequested_arrival_incidents AS incident
			  JOIN deposit_wallets AS deposit ON deposit.id = incident.deposit_wallet_id
			  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = incident.blockchain_id
			  JOIN chain_assets AS asset ON asset.id = incident.chain_asset_id
			  LEFT JOIN coins AS coin ON coin.id = asset.coin_id
			  LEFT JOIN tokens AS token ON token.id = asset.legacy_token_id
			 WHERE incident.id = ?`, request.IncidentID).Scan(&incident)
		if found.Error != nil {
			return fmt.Errorf("find the unrequested arrival: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return ErrUnrequestedArrivalNotFound
		}
		resolved = ResolvedArrival{
			IncidentID: request.IncidentID, NetworkID: incident.NetworkID, DepositWalletID: incident.DepositWalletID,
			ExternalID: incident.ExternalID, ChainAssetID: incident.ChainAssetID,
		}
		// Held before the wallet's lock, as the confirmation worker holds its transaction: neither waits on the other.
		if request.Outcome == ArrivalAccept {
			// Before the naming lock, as a write locks a payment before it inserts at the address: neither waits on
			// the other.
			if err := holdPayments(tx, incident, ""); err != nil {
				return err
			}
			// Then: a write of the asset at the address in flight commits before the counts read it.
			if err := lockArrivalNaming(tx, incident.DepositWalletID, incident.ChainAssetID); err != nil {
				return err
			}
			// And what arrived meanwhile, never waiting under the naming lock: its writer may wait for that lock.
			if err := holdPayments(tx, incident, "NOWAIT"); err != nil {
				return arrivedWhileWaiting(err, "the address")
			}
		}
		if err := depositrecon.LockArrivals(tx, incident.DepositWalletID); err != nil {
			return err
		}
		// Counted now: the open row's amount may predate a reorg.
		var current struct {
			Status       string     `gorm:"column:status"`
			Amount       string     `gorm:"column:amount"`
			DecidedBy    *string    `gorm:"column:decided_by"`
			Reason       *string    `gorm:"column:decision_reason"`
			AuditEventID *uuid.UUID `gorm:"column:audit_event_id"`
			Left         bool       `gorm:"column:undecided_left"`
			Requested    bool       `gorm:"column:requested"`
			Depositable  bool       `gorm:"column:depositable"`
		}
		if err := tx.Raw(`
			SELECT incident.status, trim_scale(incident.amount)::text AS amount, incident.decided_by,
			       incident.decision_reason, incident.audit_event_id,
			       counts.arrived - counts.dismissed > 0 AS undecided_left,
			       EXISTS (SELECT 1 FROM deposit_wallet_requested_assets AS requested
			                WHERE requested.deposit_wallet_id = incident.deposit_wallet_id
			                  AND requested.chain_asset_id = incident.chain_asset_id) AS requested,
			       EXISTS (SELECT 1 FROM chain_asset_states AS state
			                WHERE state.chain_asset_id = incident.chain_asset_id
			                  AND state.blockchain_id = incident.blockchain_id
			                  AND state.state = 'active' AND state.deposit_enabled) AS depositable
			  FROM unrequested_arrival_incidents AS incident
			 CROSS JOIN LATERAL (`+depositrecon.ArrivalCounts+`) AS counts
			 WHERE incident.id = ?
			   FOR UPDATE OF incident`, request.IncidentID).Scan(&current).Error; err != nil {
			return fmt.Errorf("lock the unrequested arrival: %w", err)
		}
		switch {
		case current.Status == status:
			resolved.Status, resolved.Amount = current.Status, current.Amount
			resolved.DecidedBy, resolved.Reason, resolved.AuditEventID = *current.DecidedBy, *current.Reason,
				*current.AuditEventID
			return nil
		case current.Status != "open":
			return &UnrequestedArrivalRefusal{Code: ArrivalNotOpen, Message: fmt.Sprintf(
				"the arrival is already %s; nothing is left to decide", current.Status)}
		case !current.Left:
			// Closed as the worker would close it, so the alert clears.
			settled = true
			resolved.Status, resolved.Amount = "resolved", current.Amount
			return tx.Exec(`
				UPDATE unrequested_arrival_incidents SET status = 'resolved', closed_at = clock_timestamp()
				 WHERE id = ? AND status = 'open'`, request.IncidentID).Error
		case request.Outcome == ArrivalAccept && !current.Requested && !current.Depositable:
			return &UnrequestedArrivalRefusal{Code: ArrivalNotDepositable, Message: "the asset takes no deposits on " +
				"this network; turn an active asset's deposits on with enable-asset-deposit first, or dismiss " +
				"the arrival"}
		}
		// An acceptance credits what arrived net of the address's life below its floor; a dismissal, what is undecided.
		var decision arrivalDecision
		var err error
		if request.Outcome == ArrivalAccept {
			decision, err = acceptArrival(tx, incident, current.Requested)
		} else {
			decision, err = dismissArrival(tx, request.IncidentID, incident.DepositWalletID, incident.ChainAssetID)
		}
		if err != nil {
			return err
		}
		// Compared on what the deciding statement counted: nothing the operator did not see is decided.
		undecided, err := ledger.ParseExactAmount(decision.Undecided)
		if err != nil {
			return fmt.Errorf("read what the decision covers: %w", err)
		}
		if undecided.Cmp(expected) != 0 {
			return &UnrequestedArrivalRefusal{Code: ArrivalChanged, Message: fmt.Sprintf(
				"%s is undecided at the address now, not %s; review it again", undecided, expected)}
		}
		if decision.Review != review {
			return &UnrequestedArrivalRefusal{Code: ArrivalChanged, Message: fmt.Sprintf(
				"the %s undecided at the address now is not the payments you reviewed (review %s, not %s): one "+
					"left and another arrived; review it again", undecided, decision.Review, review)}
		}
		if request.Outcome == ArrivalAccept {
			refusal, err := refuseAboveCustody(tx, incident, decision)
			if err != nil {
				return err
			}
			if refusal != nil {
				return refusal
			}
		}
		amount := decision.Amount
		metadata := map[string]any{
			"reason": reason, "blockchain_id": incident.NetworkID.String(),
			"deposit_wallet_id": incident.DepositWalletID.String(), "chain_asset_id": incident.ChainAssetID.String(),
			"amount": amount, "expected_amount": expected.String(), "review": review,
		}
		if request.Outcome == ArrivalAccept {
			metadata["transactions"] = decision.Transactions
			resolved.Transactions = decision.Transactions
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: "unrequested_arrival." + status,
			TargetType: "unrequested_arrival_incident", TargetID: request.IncidentID.String(),
			Before: map[string]any{"status": "open"}, After: map[string]any{"status": status},
			Metadata: metadata,
		})
		if err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE unrequested_arrival_incidents
			   SET status = ?, amount = ?::numeric, closed_at = clock_timestamp(), decided_by = ?,
			       decision_reason = ?, audit_event_id = ?
			 WHERE id = ? AND status = 'open'`, status, amount, operator, reason, auditID,
			request.IncidentID).Error; err != nil {
			return fmt.Errorf("close the unrequested arrival: %w", err)
		}
		resolved.Status, resolved.Amount, resolved.DecidedBy, resolved.Reason, resolved.AuditEventID =
			status, amount, operator, reason, auditID
		decided = true
		return nil
	})
	if err != nil {
		return ResolvedArrival{}, false, err
	}
	if settled {
		return resolved, false, &UnrequestedArrivalRefusal{Code: ArrivalNotOpen, Message: "nothing undecided is " +
			"left at the address: a reorg took it, or an earlier dismissal covers it; the incident is resolved"}
	}
	return resolved, decided, nil
}

// The incident's address and asset.
type arrivalTarget struct {
	NetworkID       uuid.UUID `gorm:"column:blockchain_id"`
	DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
	ChainAssetID    uuid.UUID `gorm:"column:chain_asset_id"`
	WalletID        uuid.UUID `gorm:"column:wallet_id"`
	ExternalID      string    `gorm:"column:external_id"`
	Stored          string    `gorm:"column:stored"`
	// Below it lies the address's life before this install allocated it; nil for an address it did not allocate.
	Floor   *int64 `gorm:"column:history_floor_position"`
	History string `gorm:"column:history_sync_status"`
	Symbol  string `gorm:"column:symbol"`
}

type arrivalDecision struct {
	// What the decision credits or covers.
	Amount string `gorm:"column:amount"`
	// What of the arrivals no earlier dismissal covered, and its review.
	Undecided string `gorm:"column:undecided"`
	Review    string `gorm:"column:review"`
	// The arrivals alone, before netting.
	Arrived      string `gorm:"column:arrived"`
	Transactions int    `gorm:"column:transactions"`
}

// The transactions that paid the address the asset, held FOR KEY SHARE (with wait, e.g. NOWAIT).
func holdPayments(tx *gorm.DB, target arrivalTarget, wait string) error {
	var held []uuid.UUID
	if err := tx.Raw(`
		SELECT payment.id FROM chain_transactions AS payment
		 WHERE payment.id IN (
		       SELECT event.chain_transaction_id
		         FROM chain_effects AS effect
		         JOIN chain_events AS event
		           ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		        WHERE effect.blockchain_id = ? AND effect.chain_asset_id = ? AND effect.address = ?
		          AND effect.wallet_id IS NULL)
		 ORDER BY payment.id
		   FOR KEY SHARE OF payment `+wait, target.NetworkID, target.ChainAssetID, target.Stored).
		Scan(&held).Error; err != nil {
		return fmt.Errorf("hold the transactions that paid the address: %w", err)
	}
	return nil
}

// A NOWAIT hold that met a payment still held by its write or confirmation: refused by name, nothing decided.
func arrivedWhileWaiting(err error, where string) error {
	var busy *pgconn.PgError
	if errors.As(err, &busy) && busy.Code == "55P03" {
		return &UnrequestedArrivalRefusal{Code: ArrivalChanged, Message: "a payment arrived at " + where +
			" while the decision waited, and a write or a confirmation of it is still running; nothing was decided: " +
			"look again and run the decision again"}
	}
	return err
}

// Held by a decision that requests an asset at an address until it commits; an effect of it inserted meanwhile waits,
// then names the wallet (name_requested_effect_at_insert).
func lockArrivalNaming(tx *gorm.DB, depositWalletID, assetID uuid.UUID) error {
	if err := tx.Exec(`SELECT pg_advisory_xact_lock(unrequested_arrival_naming_key(?, ?))`, depositWalletID,
		assetID).Error; err != nil {
		return fmt.Errorf("wait for the address's writes of the asset: %w", err)
	}
	return nil
}

// The asset's live movements at the address, any lane's and any state's. Binds the floor, network, asset and address.
var addressMovements = movementsAt("?::bigint", "?")

// addressMovements with the floor and address read from SQL, as from a row per address; binds network and asset.
func movementsAt(floor, address string) string {
	return `
	SELECT effect.id, effect.amount, effect.wallet_id, effect.address, payment.id AS chain_transaction_id,
	       payment.blockchain_id, payment.tx_hash, event.block_position < ` + floor + ` AS earlier,
	       event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
	           AND payment.state = 'confirmed' AS settled
	  FROM chain_effects AS effect
	  JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
	  JOIN chain_transactions AS payment
	    ON payment.id = event.chain_transaction_id AND payment.blockchain_id = event.blockchain_id
	 WHERE effect.blockchain_id = ? AND effect.chain_asset_id = ? AND effect.address = ` + address + `
	   AND effect.kind IN ('balance_delta', 'fee') AND event.status <> 'orphaned' AND payment.state <> 'reverted'`
}

// Names the view's arrivals and everything the address did below its floor, as a requested asset's history posts.
func acceptArrival(tx *gorm.DB, target arrivalTarget, requested bool) (arrivalDecision, error) {
	var decision arrivalDecision
	if !requested {
		if err := tx.Exec(`
			INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
			SELECT ?, state.blockchain_id, state.chain_asset_id, state.allowlist_revision
			  FROM chain_asset_states AS state
			 WHERE state.chain_asset_id = ? AND state.blockchain_id = ?`, target.DepositWalletID, target.ChainAssetID,
			target.NetworkID).Error; err != nil {
			return decision, fmt.Errorf("request the asset for the address: %w", err)
		}
	}
	if err := tx.Raw(`
		WITH chosen AS (
		    SELECT chain_effect_id, bool_or(arrived) AS arrived
		      FROM (SELECT arrival.chain_effect_id, true AS arrived
		              FROM unrequested_arrivals AS arrival
		             WHERE arrival.deposit_wallet_id = ? AND arrival.chain_asset_id = ?
		            UNION ALL
		            SELECT movement.id, false FROM (`+addressMovements+`) AS movement
		             WHERE movement.wallet_id IS NULL AND movement.earlier) AS candidate
		     GROUP BY chain_effect_id
		), named AS (
		    UPDATE chain_effects AS effect SET wallet_id = ?
		      FROM chosen, chain_events AS event
		     WHERE chosen.chain_effect_id = effect.id AND effect.wallet_id IS NULL
		       AND event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		    RETURNING effect.id AS chain_effect_id, event.chain_transaction_id, event.blockchain_id, effect.amount,
		              chosen.arrived,
		              NOT EXISTS (SELECT 1 FROM unrequested_arrival_dismissals AS dismissal
		                           WHERE dismissal.chain_effect_id = effect.id) AS undecided
		), visible AS (
		    INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
		    SELECT DISTINCT chain_transaction_id, blockchain_id, 'deposit' FROM named
		    ON CONFLICT (chain_transaction_id, role) DO NOTHING
		)
		SELECT trim_scale(COALESCE(sum(amount), 0))::text AS amount,
		       trim_scale(COALESCE(sum(amount) FILTER (WHERE arrived AND undecided), 0))::text AS undecided,
		       unrequested_arrival_review(COALESCE(array_agg(chain_effect_id) FILTER (WHERE arrived AND undecided),
		                                           '{}')) AS review,
		       trim_scale(COALESCE(sum(amount) FILTER (WHERE arrived), 0))::text AS arrived,
		       count(DISTINCT chain_transaction_id) AS transactions
		  FROM named`, target.DepositWalletID, target.ChainAssetID, target.Floor, target.NetworkID, target.ChainAssetID,
		target.Stored, target.WalletID).Scan(&decision).Error; err != nil {
		return decision, fmt.Errorf("name the wallet on what arrived: %w", err)
	}
	return decision, nil
}

// The asset at the address: held confirmed, counted by the ledger, uncounted spends pending.
var custodySQL = custodyOf(addressMovements)

func custodyOf(movements string) string {
	return `
	SELECT held::text, counted::text, leaving::text, counted > held AS over_held, counted > held + leaving AS over,
	       earlier_pending, COALESCE(earlier_pending_tx, '') AS earlier_pending_tx
	  FROM (SELECT trim_scale(COALESCE(sum(amount) FILTER (WHERE settled), 0)) AS held,
	               trim_scale(COALESCE(sum(amount) FILTER (WHERE settled AND counted), 0)) AS counted,
	               trim_scale(COALESCE(sum(amount) FILTER (WHERE NOT settled AND NOT counted AND amount < 0), 0))
	                   AS leaving,
	               COALESCE(bool_or(earlier AND NOT settled), false) AS earlier_pending,
	               min(tx_hash) FILTER (WHERE earlier AND NOT settled) AS earlier_pending_tx
	          FROM (SELECT movement.amount, movement.settled, movement.earlier, movement.tx_hash,
	                       ` + depositrecon.LedgerCounts + ` AS counted
	                  FROM (` + movements + `) AS movement) AS classified) AS figure`
}

type custodyFigure struct {
	Held             string `gorm:"column:held"`
	Counted          string `gorm:"column:counted"`
	Leaving          string `gorm:"column:leaving"`
	OverHeld         bool   `gorm:"column:over_held"`
	Over             bool   `gorm:"column:over"`
	EarlierPending   bool   `gorm:"column:earlier_pending"`
	EarlierPendingTx string `gorm:"column:earlier_pending_tx"`
}

// An acceptance never makes the ledger count more of the asset at the address than the address holds.
func refuseAboveCustody(
	tx *gorm.DB, target arrivalTarget, decision arrivalDecision,
) (*UnrequestedArrivalRefusal, error) {
	var custody custodyFigure
	if err := tx.Raw(custodySQL, target.Floor, target.NetworkID, target.ChainAssetID, target.Stored).
		Scan(&custody).Error; err != nil {
		return nil, fmt.Errorf("read what the address holds: %w", err)
	}
	return custodyRefusal(target, decision, custody)
}

func custodyRefusal(
	target arrivalTarget, decision arrivalDecision, custody custodyFigure,
) (*UnrequestedArrivalRefusal, error) {
	credit, err := ledger.ParseExactAmount(decision.Amount)
	if err != nil {
		return nil, fmt.Errorf("read what the acceptance credits: %w", err)
	}
	symbol := target.Symbol
	switch {
	// Whatever moved before the floor: a walk still running can read a spend after the accept.
	case target.History != "completed":
		return &UnrequestedArrivalRefusal{Code: ArrivalHistoryIncomplete, Message: fmt.Sprintf(
			"what the address moved before this install allocated it is not known yet: its history is %s; accept "+
				"once it is completed (fiatless history; fiatless history-resume -wallet %s re-runs a failed "+
				"history), or dismiss the arrival", target.History, target.DepositWalletID)}, nil
	case custody.EarlierPending:
		return &UnrequestedArrivalRefusal{Code: ArrivalHistoryIncomplete, Message: fmt.Sprintf(
			"what the address holds is not known yet: it moved %s before this install allocated it and some of "+
				"those movements are still confirming (transaction %s); accept once they confirm, or dismiss the "+
				"arrival", symbol, custody.EarlierPendingTx)}, nil
	case credit.Coefficient().Sign() <= 0:
		return &UnrequestedArrivalRefusal{Code: ArrivalNotInCustody, Message: fmt.Sprintf(
			"the %s %s that arrived net to %s with what the address spent before this install allocated it: "+
				"nothing of it is left at the address to credit; dismiss the arrival",
			decision.Arrived, symbol, credit)}, nil
	case custody.OverHeld:
		return &UnrequestedArrivalRefusal{Code: ArrivalNotInCustody, Message: fmt.Sprintf(
			"accepting would credit %s %s and the ledger would count %s %s at the address, which holds %s %s "+
				"confirmed: money left the address that no lane of ours recorded; do not accept it, dismiss the "+
				"arrival and find where the money went", credit, symbol, custody.Counted, symbol, custody.Held, symbol)}, nil
	case custody.Over:
		return &UnrequestedArrivalRefusal{Code: ArrivalNotInCustody, Message: fmt.Sprintf(
			"accepting would credit %s %s and the ledger would count %s %s at the address, which holds %s %s "+
				"confirmed with %s %s of it leaving in transactions still confirming that the ledger does not "+
				"count; accept once they confirm, or dismiss the arrival", credit, symbol, custody.Counted, symbol,
			custody.Held, symbol, strings.TrimPrefix(custody.Leaving, "-"), symbol)}, nil
	}
	return nil, nil
}

// Covers each undecided arrival by effect, so what a reorg later takes stops counting.
func dismissArrival(tx *gorm.DB, incidentID, depositWalletID, assetID uuid.UUID) (arrivalDecision, error) {
	var decision arrivalDecision
	if err := tx.Raw(`
		WITH covered AS (
		    INSERT INTO unrequested_arrival_dismissals (chain_effect_id, incident_id)
		    SELECT arrival.chain_effect_id, ?
		      FROM unrequested_arrivals AS arrival
		     WHERE arrival.deposit_wallet_id = ? AND arrival.chain_asset_id = ?
		       AND NOT EXISTS (SELECT 1 FROM unrequested_arrival_dismissals AS earlier
		                        WHERE earlier.chain_effect_id = arrival.chain_effect_id)
		    RETURNING chain_effect_id
		)
		SELECT trim_scale(COALESCE(sum(effect.amount), 0))::text AS amount,
		       unrequested_arrival_review(COALESCE(array_agg(covered.chain_effect_id), '{}')) AS review
		  FROM covered JOIN chain_effects AS effect ON effect.id = covered.chain_effect_id`,
		incidentID, depositWalletID, assetID).Scan(&decision).Error; err != nil {
		return decision, fmt.Errorf("cover what is undecided: %w", err)
	}
	decision.Undecided = decision.Amount
	return decision, nil
}
