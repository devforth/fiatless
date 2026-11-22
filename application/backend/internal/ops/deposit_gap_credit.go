package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"fiatless/internal/depositrecon"
	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Why a deposit gap was not credited.
const (
	DepositGapNotOpen       = "gap_not_open"
	DepositGapChanged       = "gap_changed"
	DepositGapAlarm         = "ledger_above_chain"
	DepositGapOrphaned      = "reading_orphaned"
	DepositGapAccountFrozen = "account_frozen"
	// A spend at the address names no wallet: the credit would count it as held.
	DepositGapUncountedSpend = "unnamed_spend_at_address"
)

const (
	depositGapConsoleAction = "admin_console.deposit_gaps.credit"
	depositGapAuditAction   = "deposit_gap.credit"
	DepositCreditedEvent    = "wallet.deposit_credited"
)

type DepositGapRefusal struct {
	Code    string
	Message string
}

func (r *DepositGapRefusal) Error() string { return r.Code + ": " + r.Message }

var (
	ErrInvalidDepositGapCredit = errors.New("invalid deposit gap credit")
	ErrDepositGapNotFound      = errors.New("no such deposit gap")
)

// Evidence only, in the family's own spelling: hex, 0x hex, or a Solana signature.
var depositGapTxHash = regexp.MustCompile(`^(0x)?[0-9A-Za-z]{32,128}$`)

type CreditDepositGapRequest struct {
	IncidentID uuid.UUID
	// The delta the operator saw: a gap that moved since is refused, never credited at its new size.
	ExpectedDelta string
	Reason        string
	// Optional: the transaction the operator found the deposit in.
	TxHash string
	// The audit row the console wrote before calling; it names the person.
	ConsoleAuditEventID uuid.UUID
	// The API key that called.
	Operator string
}

type DepositGapCredit struct {
	ID                  uuid.UUID `gorm:"column:id" json:"id"`
	NetworkID           uuid.UUID `gorm:"column:blockchain_id" json:"network_id"`
	DepositWalletID     uuid.UUID `gorm:"column:deposit_wallet_id" json:"deposit_wallet_id"`
	ChainAssetID        uuid.UUID `gorm:"column:chain_asset_id" json:"chain_asset_id"`
	Position            int64     `gorm:"column:position" json:"position"`
	BlockHash           *string   `gorm:"column:block_hash" json:"block_hash"`
	ChainBalance        string    `gorm:"column:chain_balance" json:"chain_balance"`
	LedgerBalance       string    `gorm:"column:ledger_balance" json:"ledger_balance"`
	Delta               string    `gorm:"column:delta" json:"delta"`
	PostingID           uuid.UUID `gorm:"column:posting_id" json:"posting_id"`
	AuditEventID        uuid.UUID `gorm:"column:audit_event_id" json:"audit_event_id"`
	ConsoleAuditEventID uuid.UUID `gorm:"column:console_audit_event_id" json:"console_audit_event_id"`
	CreditedBy          string    `gorm:"column:credited_by" json:"credited_by"`
	Reason              string    `gorm:"column:credit_reason" json:"reason"`
	TxHash              *string   `gorm:"column:credit_tx_hash" json:"tx_hash"`
	CreditedAt          time.Time `gorm:"column:closed_at" json:"credited_at"`
}

const depositGapCreditColumns = `gap.id, gap.blockchain_id, gap.deposit_wallet_id, gap.chain_asset_id, gap.position,
	gap.block_hash, trim_scale(gap.chain_balance)::text AS chain_balance,
	trim_scale(gap.ledger_balance)::text AS ledger_balance, trim_scale(gap.delta)::text AS delta, gap.posting_id,
	gap.audit_event_id, gap.console_audit_event_id, gap.credited_by, gap.credit_reason, gap.credit_tx_hash,
	gap.closed_at`

// Credits one open deposit gap to its wallet's customer as an operator adjustment, closes the incident with the
// evidence, and tells the merchant. Never automatic. A repeat returns the first credit and writes nothing
// (credited false): one incident is credited once.
func CreditDepositGap(
	ctx context.Context, db *gorm.DB, request CreditDepositGapRequest,
) (credit DepositGapCredit, credited bool, err error) {
	reason, operator, txHash := strings.TrimSpace(request.Reason), strings.TrimSpace(request.Operator),
		strings.TrimSpace(request.TxHash)
	if db == nil || request.IncidentID == uuid.Nil || request.ConsoleAuditEventID == uuid.Nil || operator == "" {
		return DepositGapCredit{}, false, fmt.Errorf(
			"%w: incident, console audit event and operator are required", ErrInvalidDepositGapCredit)
	}
	if refusal := auditTextRefusal(operator, reason, 200); refusal != "" {
		return DepositGapCredit{}, false, fmt.Errorf("%w: %s", ErrInvalidDepositGapCredit, refusal)
	}
	if txHash != "" && !depositGapTxHash.MatchString(txHash) {
		return DepositGapCredit{}, false, fmt.Errorf("%w: tx_hash is not a transaction hash",
			ErrInvalidDepositGapCredit)
	}
	expected, err := ledger.ParseExactAmount(strings.TrimSpace(request.ExpectedDelta))
	if err != nil || expected.Coefficient().Sign() <= 0 {
		return DepositGapCredit{}, false, fmt.Errorf("%w: expected_delta must be a positive exact amount",
			ErrInvalidDepositGapCredit)
	}

	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var wallet uuid.UUID
		if err := tx.Raw(`SELECT deposit_wallet_id FROM deposit_gap_incidents WHERE id = ?`, request.IncidentID).
			Row().Scan(&wallet); errors.Is(err, sql.ErrNoRows) {
			return ErrDepositGapNotFound
		} else if err != nil {
			return fmt.Errorf("find the deposit gap: %w", err)
		}
		// The comparison's lock first, as it takes it: neither reads a ledger the other is changing.
		if err := depositrecon.LockWallet(tx, wallet); err != nil {
			return err
		}
		var gap struct {
			DepositGapCredit
			Kind       string `gorm:"column:kind"`
			Status     string `gorm:"column:status"`
			Canonical  bool   `gorm:"column:canonical"`
			ExternalID string `gorm:"column:external_id"`
		}
		if err := tx.Raw(`
			SELECT `+depositGapCreditColumns+`, gap.kind, gap.status, deposit.external_id,
			       gap.block_hash IS NULL OR EXISTS (
			           SELECT 1 FROM chain_blocks AS block
			            WHERE block.blockchain_id = gap.blockchain_id AND block.position = gap.position
			              AND block.block_hash = gap.block_hash AND block.status = 'canonical') AS canonical
			  FROM deposit_gap_incidents AS gap
			  JOIN deposit_wallets AS deposit ON deposit.id = gap.deposit_wallet_id
			 WHERE gap.id = ?
			   FOR UPDATE OF gap`, request.IncidentID).Scan(&gap).Error; err != nil {
			return fmt.Errorf("lock the deposit gap: %w", err)
		}
		delta, err := ledger.ParseExactAmount(gap.Delta)
		if err != nil {
			return fmt.Errorf("read the deposit gap: %w", err)
		}
		switch {
		case gap.Status == "credited" || gap.Status == "superseded":
			credit = gap.DepositGapCredit
			return nil
		case gap.Status != "open":
			return &DepositGapRefusal{Code: DepositGapNotOpen,
				Message: "the chain and the ledger agree again; there is nothing to credit"}
		case gap.Kind != depositrecon.KindDepositGap:
			return &DepositGapRefusal{Code: DepositGapAlarm, Message: fmt.Sprintf(
				"the ledger counts %s more than the chain holds; this is an alarm, not a credit", delta.Abs())}
		case delta.Cmp(expected) != 0:
			return &DepositGapRefusal{Code: DepositGapChanged, Message: fmt.Sprintf(
				"the gap is now %s, not %s; review it again", delta, expected)}
		case !gap.Canonical:
			return &DepositGapRefusal{Code: DepositGapOrphaned,
				Message: "the block the gap was read at left the chain; wait for a new reading"}
		}
		// A movement recorded since the comparison, as a history walk adds, is in the ledger or about to be.
		var now struct {
			Ledger               string  `gorm:"column:ledger"`
			UncountedSpend       *string `gorm:"column:uncounted_spend"`
			UncountedBeforeFloor string  `gorm:"column:uncounted_before_floor"`
			Settled              bool    `gorm:"column:settled"`
		}
		if err := tx.Raw(depositrecon.LedgerAtGapSQL, request.IncidentID).Scan(&now).Error; err != nil {
			return fmt.Errorf("read the ledger at the deposit gap: %w", err)
		}
		if !now.Settled {
			return &DepositGapRefusal{Code: DepositGapChanged, Message: "the wallet's history is being walked, or " +
				"a movement at or below the gap's block is still confirming; wait for the next comparison"}
		}
		counted, err := ledger.ParseExactAmount(now.Ledger)
		if err != nil {
			return fmt.Errorf("read the ledger at the deposit gap: %w", err)
		}
		if seen, err := ledger.ParseExactAmount(gap.LedgerBalance); err != nil || counted.Cmp(seen) != 0 {
			return &DepositGapRefusal{Code: DepositGapChanged, Message: fmt.Sprintf(
				"the ledger counts %s at the gap's block now, not %s; wait for the next comparison", counted,
				gap.LedgerBalance)}
		}
		// The gap is the chain less every recorded movement: a spend the ledger never debited would count as held.
		if now.UncountedSpend != nil {
			return &DepositGapRefusal{Code: DepositGapUncountedSpend, Message: fmt.Sprintf(
				"transaction %s spent from the address and names no wallet, so the ledger never debited it: a key "+
					"outside this install signs for the address, and crediting the gap would count money that left "+
					"it; do not credit the gap: see LedgerAboveChain in docs/runbooks/lane-backlog-alerts.md",
				*now.UncountedSpend)}
		}
		// Below the floor the address's earlier life nets: only what it never received can be short.
		beforeFloor, err := ledger.ParseExactAmount(now.UncountedBeforeFloor)
		if err != nil {
			return fmt.Errorf("read the address's life before its floor: %w", err)
		}
		if beforeFloor.Coefficient().Sign() < 0 {
			return &DepositGapRefusal{Code: DepositGapUncountedSpend, Message: fmt.Sprintf(
				"before this install allocated the address, its movements that name no wallet spent %s more than "+
					"they brought in, so crediting the gap would count that money as held; do not credit the gap: see "+
					"LedgerAboveChain in docs/runbooks/lane-backlog-alerts.md", beforeFloor.Abs())}
		}
		person, err := depositGapConsoleActor(tx, request, expected, reason, txHash)
		if err != nil {
			return err
		}
		if err := requestCreditedAsset(tx, gap.DepositWalletID, gap.NetworkID, gap.ChainAssetID); err != nil {
			return err
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator:   person,
			Action:     depositGapAuditAction,
			TargetType: "deposit_gap_incident",
			TargetID:   request.IncidentID.String(),
			Before:     map[string]any{"status": "open"},
			After:      map[string]any{"status": "credited", "delta": delta.String()},
			Metadata: map[string]any{
				"reason": reason, "tx_hash": txHash, "blockchain_id": gap.NetworkID.String(),
				"deposit_wallet_id": gap.DepositWalletID.String(), "chain_asset_id": gap.ChainAssetID.String(),
				"position": gap.Position, "block_hash": gap.BlockHash, "chain_balance": gap.ChainBalance,
				"ledger_balance": gap.LedgerBalance, "delta": delta.String(),
				"console_audit_event_id": request.ConsoleAuditEventID.String(), "api_key": operator,
			},
		})
		if err != nil {
			return err
		}
		posting, err := creditAdjustment(tx, gap.NetworkID, gap.ChainAssetID, delta, auditID, person, reason)
		var frozen *CountRefusal
		if errors.As(err, &frozen) {
			return &DepositGapRefusal{Code: DepositGapAccountFrozen, Message: frozen.Message}
		}
		if err != nil {
			return err
		}
		if err := tx.Raw(`
			UPDATE deposit_gap_incidents AS gap
			   SET status = 'credited', closed_at = clock_timestamp(), posting_id = ?, audit_event_id = ?,
			       console_audit_event_id = ?, credited_by = ?, credit_reason = ?, credit_tx_hash = NULLIF(?, '')
			 WHERE id = ? AND status = 'open'
			RETURNING `+depositGapCreditColumns,
			posting, auditID, request.ConsoleAuditEventID, person, reason, txHash, request.IncidentID).
			Scan(&credit).Error; err != nil {
			return fmt.Errorf("close the deposit gap: %w", err)
		}
		credited = true
		return depositCreditedEvent(tx, credit, gap.ExternalID)
	})
	if err != nil {
		return DepositGapCredit{}, false, err
	}
	return credit, credited, nil
}

// Credited, an asset the address did not request is the customer's, as an accept makes it: later movements of it there
// name the wallet, so the native sweep that counts the credit counts what spends it too.
func requestCreditedAsset(tx *gorm.DB, depositWalletID, networkID, assetID uuid.UUID) error {
	var requested bool
	if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM deposit_wallet_requested_assets
	                                  WHERE deposit_wallet_id = ? AND chain_asset_id = ?)`, depositWalletID, assetID).
		Row().Scan(&requested); err != nil {
		return fmt.Errorf("read the address's requested assets: %w", err)
	}
	if requested {
		return nil
	}
	if err := lockArrivalNaming(tx, depositWalletID, assetID); err != nil {
		return err
	}
	if err := tx.Exec(`
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
		SELECT ?, state.blockchain_id, state.chain_asset_id, state.allowlist_revision
		  FROM chain_asset_states AS state
		 WHERE state.chain_asset_id = ? AND state.blockchain_id = ? AND state.state = 'active' AND state.deposit_enabled
		ON CONFLICT (deposit_wallet_id, chain_asset_id) DO NOTHING`, depositWalletID, assetID, networkID).Error; err != nil {
		return fmt.Errorf("request the credited asset for the address: %w", err)
	}
	return nil
}

// The merchant credits the customer once per credit_id, as the webhook catalog documents.
func depositCreditedEvent(tx *gorm.DB, credit DepositGapCredit, externalID string) error {
	data := map[string]any{
		"wallet_id": credit.DepositWalletID.String(), "network_id": credit.NetworkID.String(),
		"external_id": externalID, "credit_id": credit.ID.String(),
		"amounts": []map[string]string{{"asset_id": credit.ChainAssetID.String(), "amount": credit.Delta}},
	}
	if credit.TxHash != nil {
		data["tx_hash"] = *credit.TxHash
	}
	payload, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("encode the deposit credit event: %w", err)
	}
	if err := tx.Exec(`
		INSERT INTO outbox_events (
			id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version, payload, occurred_at,
			available_at, created_at
		) VALUES (gen_random_uuid(), ?, ?, 'deposit_wallet', ?, 1, ?::jsonb, ?, ?, clock_timestamp())`,
		"deposit_gap:"+credit.ID.String()+":"+DepositCreditedEvent, DepositCreditedEvent,
		credit.DepositWalletID.String(), string(payload), credit.CreditedAt, credit.CreditedAt).Error; err != nil {
		return fmt.Errorf("record the deposit credit event: %w", err)
	}
	return nil
}

// The console writes this row as fiatless_admin right before it calls: it must record this very credit. The hash sits
// under "transaction": the console redacts any key naming a hash.
func depositGapConsoleActor(
	tx *gorm.DB, request CreditDepositGapRequest, expected ledger.ExactAmount, reason, txHash string,
) (string, error) {
	var audit struct {
		ActorType, ActorID, Action, TargetID string
		Delta, Reason, TxHash                sql.NullString
		Fresh                                bool
	}
	err := tx.Raw(`
		SELECT audit.actor_type, audit.actor_id, audit.action, audit.target_id,
		       audit.after_state ->> 'expected_delta', audit.after_state ->> 'reason',
		       audit.after_state ->> 'transaction',
		       audit.occurred_at BETWEEN clock_timestamp() - interval '5 minutes' AND clock_timestamp()
		  FROM audit_events AS audit WHERE audit.id = ?`, request.ConsoleAuditEventID).
		Row().Scan(&audit.ActorType, &audit.ActorID, &audit.Action, &audit.TargetID, &audit.Delta, &audit.Reason,
		&audit.TxHash, &audit.Fresh)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: console audit event %s does not exist", ErrInvalidDepositGapCredit,
			request.ConsoleAuditEventID)
	}
	if err != nil {
		return "", fmt.Errorf("read the console audit event: %w", err)
	}
	if audit.ActorType != "admin_user" || audit.Action != depositGapConsoleAction {
		return "", fmt.Errorf("%w: audit event %s is not a console operator's deposit gap credit",
			ErrInvalidDepositGapCredit, request.ConsoleAuditEventID)
	}
	delta, deltaErr := ledger.ParseExactAmount(audit.Delta.String)
	// The incident is credited once, so an event naming it backs one credit at most.
	if !strings.EqualFold(audit.TargetID, request.IncidentID.String()) || deltaErr != nil ||
		delta.Cmp(expected) != 0 || audit.Reason.String != reason || audit.TxHash.String != txHash {
		return "", fmt.Errorf("%w: console audit event %s records another credit", ErrInvalidDepositGapCredit,
			request.ConsoleAuditEventID)
	}
	if !audit.Fresh {
		return "", fmt.Errorf("%w: console audit event %s is not from the last few minutes",
			ErrInvalidDepositGapCredit, request.ConsoleAuditEventID)
	}
	return audit.ActorID, nil
}
