package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"fiatless/internal/models"
	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The code a case ended by this door carries.
const ReorgCaseClosedCode = "closed_by_operator"

var (
	ErrInvalidReorgCaseRequest = errors.New("invalid outbound reorg case request")
	ErrReorgCaseNotFound       = errors.New("no such outbound reorg case")
	ErrReorgCaseResolved       = errors.New("the outbound reorg case is already resolved")
)

type SupersedeReorgCaseRequest struct {
	CaseID   uuid.UUID
	Operator string
	Reason   string
}

type SupersededReorgCase struct {
	CaseID       uuid.UUID
	WithdrawalID uuid.UUID
	BlockchainID uuid.UUID
	TxHash       string
	AuditEventID uuid.UUID
}

// Ends an outbound reorg case no lane can close and thaws what only it froze; the payout keeps what it holds. The
// schema refuses a settled payout's case, a transaction back on chain, and an EVM case whose nonce is not taken.
func SupersedeReorgCase(
	ctx context.Context, db *gorm.DB, request SupersedeReorgCaseRequest,
) (SupersededReorgCase, error) {
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if db == nil || request.CaseID == uuid.Nil || operator == "" {
		return SupersededReorgCase{}, fmt.Errorf("%w: a case and an operator are required", ErrInvalidReorgCaseRequest)
	}
	if reason == "" || len(reason) > 200 || strings.IndexFunc(reason, unicode.IsControl) != -1 {
		return SupersededReorgCase{}, fmt.Errorf("%w: reason must be 1 to 200 printable characters",
			ErrInvalidReorgCaseRequest)
	}
	var superseded SupersededReorgCase
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var reorgCase struct {
			WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			Status       string    `gorm:"column:status"`
			TxHash       string    `gorm:"column:tx_hash"`
		}
		found := tx.Raw(`
			SELECT withdrawal_id, blockchain_id, status, tx_hash
			  FROM outbound_canonical_reorg_cases WHERE id = ? FOR UPDATE`, request.CaseID).Scan(&reorgCase)
		if found.Error != nil {
			return fmt.Errorf("lock the reorg case: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return ErrReorgCaseNotFound
		}
		if reorgCase.Status == string(models.OutboundCanonicalReorgStatusResolved) {
			return ErrReorgCaseResolved
		}
		// A payout has one unresolved case, so this ends the one locked above.
		ended, err := outbound.SupersedeReorgCase(tx, reorgCase.WithdrawalID, outbound.Supersession{
			ActorType: models.AuditActorTypeAdminUser, Actor: operator, Code: ReorgCaseClosedCode, Reason: reason,
		})
		if err != nil {
			return err
		}
		superseded = SupersededReorgCase{
			CaseID: ended.CaseID, WithdrawalID: reorgCase.WithdrawalID, BlockchainID: reorgCase.BlockchainID,
			TxHash: reorgCase.TxHash, AuditEventID: ended.AuditEventID,
		}
		return nil
	})
	if err != nil {
		return SupersededReorgCase{}, err
	}
	return superseded, nil
}
