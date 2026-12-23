package outbound

import (
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Hands the case the caller just opened to an operator: no worker claims it, and it moves no money.
func ParkNewCase(tx *gorm.DB, caseID uuid.UUID, reason string) *gorm.DB {
	return tx.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'operator_attention', next_attempt_at = NULL,
		       attention_reason_code = ?, attention_requested_at = clock_timestamp(),
		       last_safe_error_code = ?, last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'pending'
	`, reason, reason, caseID)
}
