package ops

import (
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

// RaiseConfirmingCount moves the network's transactions still confirming to the policy its head now names, when that
// asks for more. The writer reads the head FOR SHARE, so none is detected under the old count after this.
func RaiseConfirmingCount(tx *gorm.DB, policy models.ConfirmationPolicy) error {
	return tx.Exec(`
		UPDATE chain_transactions
		   SET effective_policy_id = @policy, effective_policy_version = @version,
		       required_confirmation_count = @required,
		       remaining_confirmation_count = @required - current_confirmation_count,
		       progress_percent = current_confirmation_count * 100 / @required,
		       required_position = inclusion_position + @required - 1, updated_at = clock_timestamp()
		 WHERE blockchain_id = @network AND state IN ('detected', 'confirming')
		   AND required_confirmation_count < @required`, map[string]any{"policy": policy.ID, "version": policy.Version,
		"required": *policy.RequiredConfirmationCount, "network": policy.BlockchainID}).Error
}
