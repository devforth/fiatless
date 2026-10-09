package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"fiatless/internal/depositrecon"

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
	Outcome  string
	Operator string
	Reason   string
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
// nothing. A repeat returns the first decision and writes nothing (decided false).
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
	var resolved ResolvedArrival
	decided, settled := false, false
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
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
		var transactions []uuid.UUID
		if request.Outcome == ArrivalAccept {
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
				Scan(&transactions).Error; err != nil {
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
			Arrived      string     `gorm:"column:arrived"`
			Undecided    string     `gorm:"column:undecided"`
			Left         bool       `gorm:"column:undecided_left"`
			Requested    bool       `gorm:"column:requested"`
			Depositable  bool       `gorm:"column:depositable"`
		}
		if err := tx.Raw(`
			SELECT incident.status, trim_scale(incident.amount)::text AS amount, incident.decided_by,
			       incident.decision_reason, incident.audit_event_id,
			       trim_scale(counts.arrived)::text AS arrived,
			       trim_scale(counts.arrived - counts.dismissed)::text AS undecided,
			       counts.arrived - counts.dismissed > 0 AS undecided_left,
			       EXISTS (SELECT 1 FROM deposit_wallet_requested_assets AS requested
			                WHERE requested.deposit_wallet_id = incident.deposit_wallet_id
			                  AND requested.chain_asset_id = incident.chain_asset_id) AS requested,
			       EXISTS (SELECT 1 FROM chain_asset_states AS state
			                WHERE state.chain_asset_id = incident.chain_asset_id
			                  AND state.blockchain_id = incident.blockchain_id
			                  AND state.state = 'active' AND state.deposit_enabled) AS depositable
			  FROM unrequested_arrival_incidents AS incident
			 CROSS JOIN LATERAL (SELECT `+depositrecon.ArrivalCounts+`) AS counts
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
			return &UnrequestedArrivalRefusal{Code: ArrivalNotDepositable, Message: "the asset is not active for " +
				"deposits on this network; enable it for deposits first, or dismiss the arrival"}
		}
		// An acceptance credits everything that arrived; a dismissal covers what is undecided.
		amount := current.Undecided
		if request.Outcome == ArrivalAccept {
			amount = current.Arrived
		}
		metadata := map[string]any{
			"reason": reason, "blockchain_id": incident.NetworkID.String(),
			"deposit_wallet_id": incident.DepositWalletID.String(), "chain_asset_id": incident.ChainAssetID.String(),
			"amount": amount,
		}
		if request.Outcome == ArrivalAccept {
			metadata["transactions"] = len(transactions)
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
		if request.Outcome == ArrivalAccept {
			if err := acceptArrival(tx, incident.NetworkID, incident.DepositWalletID, incident.WalletID,
				incident.ChainAssetID, incident.Stored, current.Requested, transactions); err != nil {
				return err
			}
			resolved.Transactions = len(transactions)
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

// What the writer does for a requested asset; the confirmation worker then posts and announces each payment.
func acceptArrival(
	tx *gorm.DB, networkID, depositWalletID, walletID, assetID uuid.UUID, stored string, requested bool,
	transactions []uuid.UUID,
) error {
	if !requested {
		if err := tx.Exec(`
			INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
			SELECT ?, state.blockchain_id, state.chain_asset_id, state.allowlist_revision
			  FROM chain_asset_states AS state
			 WHERE state.chain_asset_id = ? AND state.blockchain_id = ?`, depositWalletID, assetID, networkID).
			Error; err != nil {
			return fmt.Errorf("request the asset for the address: %w", err)
		}
	}
	held := make([]string, 0, len(transactions))
	for _, id := range transactions {
		held = append(held, id.String())
	}
	// Only the held transactions: one written since is raised again when it confirms.
	array := "{" + strings.Join(held, ",") + "}"
	if err := tx.Exec(`
		UPDATE chain_effects AS effect SET wallet_id = ?
		  FROM chain_events AS event
		 WHERE event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		   AND event.chain_transaction_id = ANY(?::uuid[])
		   AND effect.blockchain_id = ? AND effect.chain_asset_id = ? AND effect.address = ?
		   AND effect.wallet_id IS NULL`, walletID, array, networkID, assetID, stored).Error; err != nil {
		return fmt.Errorf("name the wallet on what arrived: %w", err)
	}
	if err := tx.Exec(`
		INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
		SELECT held.id, ?, 'deposit' FROM unnest(?::uuid[]) AS held(id)
		ON CONFLICT (chain_transaction_id, role) DO NOTHING`, networkID, array).Error; err != nil {
		return fmt.Errorf("make the payments the install's own: %w", err)
	}
	return nil
}
