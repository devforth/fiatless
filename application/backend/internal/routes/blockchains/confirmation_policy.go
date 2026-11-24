package blockchains

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"fiatless/internal/apiauth"
	"fiatless/internal/apperr"
	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/dbclock"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Console bounds: the floor guards against crediting on no finality; the ceiling only catches typos.
const (
	MinRequiredConfirmations = 1
	MaxRequiredConfirmations = 1000
)

type SetConfirmationPolicyRequest struct {
	RequiredConfirmationCount int64  `json:"required_confirmation_count"`
	ChangeReason              string `json:"change_reason"`
}

type SetConfirmationPolicyResponse struct {
	BlockchainID              uuid.UUID `json:"blockchain_id"`
	PolicyID                  uuid.UUID `json:"policy_id"`
	Version                   int64     `json:"version"`
	PreviousVersion           int64     `json:"previous_version"`
	Mode                      string    `json:"mode"`
	RequiredConfirmationCount int64     `json:"required_confirmation_count"`
	PreviousRequiredCount     int64     `json:"previous_required_confirmation_count"`
	ActivatedAt               time.Time `json:"activated_at"`
}

// Versions are immutable: insert the next one and move the head in one transaction.
// Existing transactions keep the version they captured; the new bar governs later detections.
func (h *Handler) SetConfirmationPolicy(w http.ResponseWriter, r *http.Request) error {
	blockchainID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		return apperr.E(apperr.Invalid, "blockchain id must be a uuid", err)
	}
	principal, ok := apiauth.PrincipalFromContext(r.Context())
	if !ok {
		return apperr.E(apperr.Unauthorized, "unauthorized", nil)
	}
	operator := "operator:" + principal.KeyID()

	var request SetConfirmationPolicyRequest
	if err := routes.DecodeJSON(r, &request); err != nil {
		return err
	}
	reason := strings.TrimSpace(request.ChangeReason)
	if reason == "" {
		return apperr.E(apperr.Invalid, "change_reason is required", nil)
	}
	if request.RequiredConfirmationCount < MinRequiredConfirmations ||
		request.RequiredConfirmationCount > MaxRequiredConfirmations {
		return apperr.E(apperr.Invalid, fmt.Sprintf(
			"required_confirmation_count must be between %d and %d",
			MinRequiredConfirmations, MaxRequiredConfirmations), nil)
	}

	var response SetConfirmationPolicyResponse
	err = h.repos.DB.Transaction(func(tx *gorm.DB) error {
		var head models.ConfirmationPolicyHead
		if err := tx.Where("blockchain_id = ?", blockchainID).
			Clauses(clause.Locking{Strength: "UPDATE"}).First(&head).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperr.E(apperr.NotFound,
					"this network has no confirmation policy; it is not provisioned", err)
			}
			return apperr.E(apperr.Internal, "could not read the confirmation policy head", err)
		}

		var current models.ConfirmationPolicy
		if err := tx.Where("id = ?", head.PolicyID).First(&current).Error; err != nil {
			return apperr.E(apperr.Internal, "could not read the active confirmation policy", err)
		}

		// Only count is editable: a phase mode whose phases the scanner never reports would confirm nothing.
		if current.Mode != models.ConfirmationPolicyModeCount {
			return apperr.E(apperr.Conflict, fmt.Sprintf(
				"this network confirms by %s, and only count-based policies are editable here",
				current.Mode), nil)
		}
		if current.RequiredConfirmationCount == nil {
			return apperr.E(apperr.Internal, "the active count policy carries no required count", nil)
		}
		previous := *current.RequiredConfirmationCount
		if previous == request.RequiredConfirmationCount {
			return apperr.E(apperr.Conflict, fmt.Sprintf(
				"this network already requires %d confirmations", previous), nil)
		}
		required := request.RequiredConfirmationCount
		if err := requireBitcoinCountAboveDepth(r.Context(), tx, blockchainID, required); err != nil {
			return err
		}

		// Database time: readers select activated_at <= their clock.
		now, err := dbclock.Transaction(tx)
		if err != nil {
			return apperr.E(apperr.Internal, "could not read the database clock", err)
		}
		version := current.Version + 1
		policyID := provisioning.ConfirmationPolicyID(blockchainID, version)
		policy := models.ConfirmationPolicy{
			ID: policyID, BlockchainID: blockchainID, Version: version,
			Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
			CreatedBy: operator, ChangeReason: reason,
			ActivatedAt: now, CreatedAt: now,
		}
		if err := tx.Create(&policy).Error; err != nil {
			return apperr.E(apperr.Internal, "could not record the new confirmation policy", err)
		}
		if err := tx.Model(&models.ConfirmationPolicyHead{}).
			Where("blockchain_id = ?", blockchainID).
			Updates(map[string]any{
				"policy_id":         policyID,
				"policy_version":    version,
				"activated_by":      operator,
				"activation_reason": reason,
				"activated_at":      now,
				"updated_at":        now,
			}).Error; err != nil {
			return apperr.E(apperr.Internal, "could not activate the new confirmation policy", err)
		}
		if err := repositories.RecordOperatorAudit(tx, operator, "confirmation_policy.configure", "blockchain",
			blockchainID.String(),
			map[string]any{"version": current.Version, "required_confirmation_count": previous},
			map[string]any{"version": version, "required_confirmation_count": required, "change_reason": reason},
		); err != nil {
			return apperr.E(apperr.Internal, "could not record the confirmation policy change", err)
		}

		response = SetConfirmationPolicyResponse{
			BlockchainID: blockchainID, PolicyID: policyID,
			Version: version, PreviousVersion: current.Version,
			Mode:                      string(models.ConfirmationPolicyModeCount),
			RequiredConfirmationCount: required, PreviousRequiredCount: previous,
			ActivatedAt: now,
		}
		return nil
	})
	if err != nil {
		return err
	}
	return utils.RespondWithJSON(w, http.StatusOK, response)
}

// The Bitcoin runtime refuses to start on such a count: a reorg it follows would take back confirmed coins.
func requireBitcoinCountAboveDepth(ctx context.Context, tx *gorm.DB, blockchainID uuid.UUID, required int64) error {
	var namespace string
	if err := tx.Raw(`SELECT namespace FROM chain_runtime_identities WHERE blockchain_id = ?`, blockchainID).
		Scan(&namespace).Error; err != nil {
		return apperr.E(apperr.Internal, "could not read the network's runtime identity", err)
	}
	if namespace != bitcoinruntime.Namespace {
		return nil
	}
	depth, err := bitcoinruntime.ConfiguredMaxReorgDepth(ctx)
	if err != nil {
		return apperr.E(apperr.Internal, "could not read the Bitcoin reorg depth", err)
	}
	if uint64(required) <= depth {
		return apperr.E(apperr.Invalid, fmt.Sprintf(
			"a Bitcoin network must require more than BITCOIN_CANONICAL_MAX_REORG_DEPTH (%d) confirmations: "+
				"a reorg that deep takes back coins already counted as confirmed", depth), nil)
	}
	return nil
}
