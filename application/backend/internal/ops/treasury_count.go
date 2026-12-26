package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
)

// Why a Count was refused: the reading is not a settled position, or the gap is not what the operator saw.
const (
	CountNotSettled     = "not_settled"
	CountReadingMoved   = "reading_moved"
	CountStale          = "count_stale"
	CountNothingToCount = "nothing_to_count"
	CountNegativeGap    = "negative_gap"
)

const treasuryCountAction = "treasury.count"

const payoutOffChainMessage = "a reorg undid a payout of the asset, so the treasury holds money the ledger has paid: " +
	"wait until the payout lands again, or fail it"

type CountRefusal struct {
	Code string
	// For not_settled, the rule the position fails.
	Rule    string
	Message string
}

func (r *CountRefusal) Error() string { return r.Code + ": " + r.Message }

var (
	ErrInvalidCount       = errors.New("invalid treasury count")
	ErrCountAssetNotFound = errors.New("no treasury holds this asset on this network")
)

// The asset names its network.
type CountRequest struct {
	ChainAssetID uuid.UUID
	Position     int64
	ExpectedGap  string
	Reason       string
	// The audit row the console wrote before calling; it names the person.
	ConsoleAuditEventID uuid.UUID
	// The API key that called.
	Operator string
}

type TreasuryCount struct {
	ID              uuid.UUID `gorm:"column:id" json:"id"`
	NetworkID       uuid.UUID `gorm:"column:blockchain_id" json:"network_id"`
	ChainAssetID    uuid.UUID `gorm:"column:chain_asset_id" json:"asset_id"`
	Position        int64     `gorm:"column:position" json:"position"`
	BlockHash       *string   `gorm:"column:block_hash" json:"block_hash"`
	TreasuryCustody string    `gorm:"column:treasury_custody" json:"treasury_custody"`
	Counted         string    `gorm:"column:counted" json:"counted"`
	Gap             string    `gorm:"column:gap" json:"gap"`
	// Nil for a Count of zero, which credits nothing.
	PostingID           *uuid.UUID `gorm:"column:posting_id" json:"posting_id"`
	AuditEventID        *uuid.UUID `gorm:"column:audit_event_id" json:"audit_event_id"`
	ConsoleAuditEventID uuid.UUID  `gorm:"column:console_audit_event_id" json:"console_audit_event_id"`
	Reason              string     `gorm:"column:reason" json:"reason"`
	CreatedBy           string     `gorm:"column:created_by" json:"by"`
	CreatedAt           time.Time  `gorm:"column:created_at" json:"at"`
}

// Credits a settled positive treasury gap as one operator_adjustment, pinned at the reading's position so the
// treasury branch never posts what it counted. One transaction, under the lock the branch and catch-up take.
// A gap of zero on an asset waiting for its first Count starts its counting: the pin and the gate, nothing credited.
func CountTreasury(
	ctx context.Context, db *gorm.DB, request CountRequest, paths treasurycustody.Paths,
) (TreasuryCount, error) {
	if db == nil || request.ChainAssetID == uuid.Nil || request.ConsoleAuditEventID == uuid.Nil ||
		request.Position < 0 {
		return TreasuryCount{}, fmt.Errorf("%w: asset, position and console audit event are required",
			ErrInvalidCount)
	}
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if refusal := auditTextRefusal(operator, reason, 200); refusal != "" {
		return TreasuryCount{}, fmt.Errorf("%w: %s", ErrInvalidCount, refusal)
	}
	expected, err := ledger.ParseExactAmount(strings.TrimSpace(request.ExpectedGap))
	if err != nil || expected.Coefficient().Sign() < 0 {
		return TreasuryCount{}, fmt.Errorf("%w: expected_gap must be a non-negative exact amount", ErrInvalidCount)
	}

	var count TreasuryCount
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var network uuid.UUID
		switch err := tx.Raw(`SELECT blockchain_id FROM chain_assets WHERE id = ?`, request.ChainAssetID).
			Row().Scan(&network); {
		case errors.Is(err, sql.ErrNoRows):
			return ErrCountAssetNotFound
		case err != nil:
			return fmt.Errorf("read the asset's network: %w", err)
		}
		if err := treasurycustody.LockExclusive(tx, network); err != nil {
			return err
		}
		// A repeat of a count that wrote no audit row finds its reading counted already.
		person, err := consoleDoorActor(tx, ErrInvalidCount, "a console operator's count", request.ConsoleAuditEventID,
			"admin_console.treasury.count", request.ChainAssetID.String(), map[string]any{
				"network_id": network, "position": request.Position, "expected_gap": request.ExpectedGap,
				"reason": request.Reason,
			}, treasuryCountAction)
		if err != nil {
			return err
		}
		var held bool
		if err := tx.Raw(`
			SELECT EXISTS (
			    SELECT 1 FROM chain_assets AS asset
			      JOIN wallet_meta AS meta ON meta.blockchain_id = asset.blockchain_id
			     WHERE asset.id = ? AND asset.blockchain_id = ?)`,
			request.ChainAssetID, network).Row().Scan(&held); err != nil {
			return fmt.Errorf("read the treasury's asset: %w", err)
		}
		if !held {
			return ErrCountAssetNotFound
		}

		var reading struct {
			Position  int64   `gorm:"column:position"`
			BlockHash *string `gorm:"column:block_hash"`
			Balance   string  `gorm:"column:treasury_balance"`
		}
		found := tx.Raw(`
			SELECT position, block_hash, treasury_balance::text AS treasury_balance
			  FROM treasury_custody WHERE blockchain_id = ? AND chain_asset_id = ?
			   FOR SHARE`, network, request.ChainAssetID).Scan(&reading)
		if found.Error != nil {
			return fmt.Errorf("read the treasury's custody: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return &CountRefusal{Code: CountNotSettled, Rule: treasurycustody.GapNotRead,
				Message: "nothing has read this treasury on chain yet"}
		}
		if reading.Position != request.Position {
			return &CountRefusal{Code: CountReadingMoved, Message: fmt.Sprintf(
				"the treasury was read again at position %d; review the new gap", reading.Position)}
		}
		var pinned bool
		if err := tx.Raw(`
			SELECT EXISTS (
			    SELECT 1 FROM treasury_counts
			     WHERE blockchain_id = ? AND chain_asset_id = ? AND position >= ?)`,
			network, request.ChainAssetID, reading.Position).Row().Scan(&pinned); err != nil {
			return fmt.Errorf("read the treasury's counts: %w", err)
		}
		if pinned {
			return &CountRefusal{Code: CountStale, Message: "this reading has already been counted"}
		}

		hash := ""
		if reading.BlockHash != nil {
			hash = *reading.BlockHash
		}
		evaluation, err := treasurycustody.Evaluate(
			tx, paths, network, request.ChainAssetID, reading.Position, hash)
		if err != nil {
			return err
		}
		if !evaluation.Settled() {
			return &CountRefusal{Code: CountNotSettled, Rule: evaluation.Reason,
				Message: "the reading's position is not settled: " + evaluation.Reason}
		}
		custody, err := ledger.ParseExactAmount(reading.Balance)
		if err != nil {
			return fmt.Errorf("read the treasury's custody: %w", err)
		}
		gap, err := custody.Sub(evaluation.TreasuryCounted)
		if err != nil {
			return fmt.Errorf("compute the treasury gap: %w", err)
		}
		start := false
		if gap.IsZero() && expected.IsZero() {
			if err := tx.Raw(`
				SELECT EXISTS (
				    SELECT 1 FROM treasury_funding_status
				     WHERE blockchain_id = ? AND chain_asset_id = ? AND reason = 'needs_count')`,
				network, request.ChainAssetID).Row().Scan(&start); err != nil {
				return fmt.Errorf("read the treasury's funding status: %w", err)
			}
		}
		switch {
		case gap.Coefficient().Sign() < 0:
			return &CountRefusal{Code: CountNegativeGap, Message: fmt.Sprintf(
				"the ledger counts %s more than the treasury holds; this is an alarm, not a count", gap.Abs())}
		case gap.IsZero() && !start:
			return &CountRefusal{Code: CountNothingToCount, Message: "the ledger already counts what the treasury holds"}
		case gap.Cmp(expected) != 0:
			return &CountRefusal{Code: CountStale, Message: fmt.Sprintf(
				"the gap is now %s, not %s; review it again", gap, expected)}
		}

		var auditID, postingID *uuid.UUID
		if !start {
			audit, err := recordAuditTx(tx, auditEntry{
				Operator:   operator,
				Action:     treasuryCountAction,
				TargetType: "chain_asset",
				TargetID:   request.ChainAssetID.String(),
				Before:     map[string]any{"treasury_counted": evaluation.TreasuryCounted.String()},
				After:      map[string]any{"treasury_counted": custody.String()},
				Metadata: map[string]any{
					"reason": reason, "blockchain_id": network.String(), "position": reading.Position,
					"block_hash": reading.BlockHash, "treasury_custody": custody.String(), "gap": gap.String(),
					"console_audit_event_id": request.ConsoleAuditEventID.String(), "counted_by": person,
				},
			})
			if err != nil {
				return err
			}
			posting, err := creditAdjustment(tx, network, request.ChainAssetID, gap, true, audit, person, reason)
			if err != nil {
				return err
			}
			auditID, postingID = &audit, &posting
		}
		if err := tx.Raw(`
			INSERT INTO treasury_counts (
				blockchain_id, chain_asset_id, position, block_hash, custody_balance, counted, gap,
				posting_id, audit_event_id, console_audit_event_id, reason, created_by
			) VALUES (?, ?, ?, ?, ?::numeric, ?::numeric, ?::numeric, ?, ?, ?, ?, ?)
			RETURNING id, blockchain_id, chain_asset_id, position, block_hash,
			          custody_balance::text AS treasury_custody, counted::text AS counted, gap::text AS gap,
			          posting_id, audit_event_id, console_audit_event_id, reason, created_by, created_at`,
			network, request.ChainAssetID, reading.Position, reading.BlockHash, custody.String(),
			evaluation.TreasuryCounted.String(), gap.String(), postingID, auditID,
			request.ConsoleAuditEventID, reason, person).Scan(&count).Error; err != nil {
			return fmt.Errorf("record the treasury count: %w", err)
		}
		// The first Count on a family with the branch opens its gate; the pin keeps the branch above it.
		if err := tx.Exec(`
			INSERT INTO treasury_funding_gates (blockchain_id, chain_asset_id, opened_position)
			SELECT ?, ?, ? WHERE EXISTS (SELECT 1 FROM treasury_funding_networks WHERE blockchain_id = ?)
			ON CONFLICT (blockchain_id, chain_asset_id) DO NOTHING`,
			network, request.ChainAssetID, reading.Position, network).Error; err != nil {
			return fmt.Errorf("open the treasury gate: %w", err)
		}
		return nil
	})
	if err != nil {
		return TreasuryCount{}, err
	}
	return count, nil
}

// A Count credits what the treasury holds; a deposit gap's credit is its customer's, so not the treasury's.
func creditAdjustment(
	tx *gorm.DB, networkID, assetID uuid.UUID, gap ledger.ExactAmount, atTreasury bool, auditID uuid.UUID,
	person, reason string,
) (uuid.UUID, error) {
	account, offChain, err := lockLedgerAccount(tx, networkID, assetID)
	if err != nil {
		return uuid.Nil, err
	}
	if offChain {
		return uuid.Nil, &CountRefusal{Code: CountNotSettled, Rule: treasurycustody.ReasonPayoutOffChain,
			Message: payoutOffChainMessage}
	}
	postingID := uuid.New()
	if err := tx.Exec(`
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
			role, source_type, at_treasury, audit_event_id, description, created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, 'credit', ?::numeric, 'adjustment', 'operator_adjustment', ?, ?, ?, ?,
		          clock_timestamp(), clock_timestamp())`,
		postingID, account, networkID, assetID, gap.String(), atTreasury, auditID, reason, person).Error; err != nil {
		return uuid.Nil, fmt.Errorf("credit the treasury gap: %w", err)
	}
	return postingID, nil
}

// The asset's account, made if it has none: until the transaction ends nothing else posts the asset. offChain says a
// reorg undid a payout of it.
func lockLedgerAccount(tx *gorm.DB, networkID, assetID uuid.UUID) (id uuid.UUID, offChain bool, err error) {
	if err := tx.Exec(`
		INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id)
		VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, uuid.New(), networkID, assetID).Error; err != nil {
		return uuid.Nil, false, fmt.Errorf("ensure the ledger account: %w", err)
	}
	err = tx.Raw(`
		SELECT id, `+outbound.PayoutOffChain("ledger_accounts.blockchain_id", "ledger_accounts.chain_asset_id")+` AS off_chain
		  FROM ledger_accounts
		 WHERE blockchain_id = ? AND chain_asset_id = ? FOR UPDATE`, networkID, assetID).Row().Scan(&id, &offChain)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, false, ErrCountAssetNotFound
	}
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("lock the ledger account: %w", err)
	}
	return id, offChain, nil
}
