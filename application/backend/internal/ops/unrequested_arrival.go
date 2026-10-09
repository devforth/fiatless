package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"fiatless/internal/depositrecon"
	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// What an operator decides about money a customer address did not request.
const (
	ArrivalAccept  = "accept"
	ArrivalDismiss = "dismiss"
)

// Why the door refused.
const (
	ArrivalNotOpen        = "arrival_not_open"
	ArrivalNotDepositable = "asset_not_depositable"
	ArrivalChanged        = "arrival_changed"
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
	Operator       string
	Reason         string
}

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
	if reason == "" || len(reason) > 200 || strings.IndexFunc(reason, unicode.IsControl) != -1 {
		return ResolvedArrival{}, false, fmt.Errorf("%w: reason must be 1 to 200 printable characters",
			ErrInvalidUnrequestedArrival)
	}
	expected, err := ledger.ParseExactAmount(strings.TrimSpace(request.ExpectedAmount))
	if err != nil || expected.Coefficient().Sign() <= 0 {
		return ResolvedArrival{}, false, fmt.Errorf("%w: the amount must be a positive exact amount",
			ErrInvalidUnrequestedArrival)
	}
	var resolved ResolvedArrival
	decided, settled := false, false
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var incident struct {
			NetworkID       uuid.UUID `gorm:"column:blockchain_id"`
			DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
			ChainAssetID    uuid.UUID `gorm:"column:chain_asset_id"`
			WalletID        uuid.UUID `gorm:"column:wallet_id"`
			ExternalID      string    `gorm:"column:external_id"`
			Stored          string    `gorm:"column:stored"`
		}
		found := tx.Raw(`
			SELECT incident.blockchain_id, incident.deposit_wallet_id, incident.chain_asset_id, deposit.wallet_id,
			       deposit.external_id,
			       CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END AS stored
			  FROM unrequested_arrival_incidents AS incident
			  JOIN deposit_wallets AS deposit ON deposit.id = incident.deposit_wallet_id
			  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = incident.blockchain_id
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
				   FOR KEY SHARE OF payment`, incident.NetworkID, incident.ChainAssetID, incident.Stored).
				Scan(&held).Error; err != nil {
				return fmt.Errorf("hold the transactions that paid the address: %w", err)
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
		// An acceptance credits everything that arrived; a dismissal covers what is undecided.
		var decision arrivalDecision
		var err error
		if request.Outcome == ArrivalAccept {
			decision, err = acceptArrival(tx, incident.NetworkID, incident.DepositWalletID, incident.WalletID,
				incident.ChainAssetID, current.Requested)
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
		amount := decision.Amount
		metadata := map[string]any{
			"reason": reason, "blockchain_id": incident.NetworkID.String(),
			"deposit_wallet_id": incident.DepositWalletID.String(), "chain_asset_id": incident.ChainAssetID.String(),
			"amount": amount, "expected_amount": expected.String(),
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

type arrivalDecision struct {
	Amount string `gorm:"column:amount"`
	// What of it no earlier dismissal covered.
	Undecided    string `gorm:"column:undecided"`
	Transactions int    `gorm:"column:transactions"`
}

// What the writer does for a requested asset, on the view's arrivals only: never our own transfers at the address.
func acceptArrival(
	tx *gorm.DB, networkID, depositWalletID, walletID, assetID uuid.UUID, requested bool,
) (arrivalDecision, error) {
	var decision arrivalDecision
	if !requested {
		if err := tx.Exec(`
			INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
			SELECT ?, state.blockchain_id, state.chain_asset_id, state.allowlist_revision
			  FROM chain_asset_states AS state
			 WHERE state.chain_asset_id = ? AND state.blockchain_id = ?`, depositWalletID, assetID, networkID).
			Error; err != nil {
			return decision, fmt.Errorf("request the asset for the address: %w", err)
		}
	}
	if err := tx.Raw(`
		WITH named AS (
		    UPDATE chain_effects AS effect SET wallet_id = ?
		      FROM unrequested_arrivals AS arrival
		     WHERE arrival.chain_effect_id = effect.id AND effect.wallet_id IS NULL
		       AND arrival.deposit_wallet_id = ? AND arrival.chain_asset_id = ?
		    RETURNING arrival.chain_transaction_id, arrival.blockchain_id, effect.amount, NOT EXISTS (
		              SELECT 1 FROM unrequested_arrival_dismissals AS dismissal
		               WHERE dismissal.chain_effect_id = effect.id) AS undecided
		), visible AS (
		    INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
		    SELECT DISTINCT chain_transaction_id, blockchain_id, 'deposit' FROM named
		    ON CONFLICT (chain_transaction_id, role) DO NOTHING
		)
		SELECT trim_scale(COALESCE(sum(amount), 0))::text AS amount,
		       trim_scale(COALESCE(sum(amount) FILTER (WHERE undecided), 0))::text AS undecided,
		       count(DISTINCT chain_transaction_id) AS transactions
		  FROM named`, walletID, depositWalletID, assetID).Scan(&decision).Error; err != nil {
		return decision, fmt.Errorf("name the wallet on what arrived: %w", err)
	}
	return decision, nil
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
		SELECT trim_scale(COALESCE(sum(effect.amount), 0))::text AS amount
		  FROM covered JOIN chain_effects AS effect ON effect.id = covered.chain_effect_id`,
		incidentID, depositWalletID, assetID).Scan(&decision).Error; err != nil {
		return decision, fmt.Errorf("cover what is undecided: %w", err)
	}
	decision.Undecided = decision.Amount
	return decision, nil
}
