package blockchains

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"fiatless/internal/apperr"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// operatorConsoleActor is who a console-driven policy change is attributed to.
// Provisioning writes "fiatless-<family>"; this says the change came through an
// operator door instead, and the console's own audit row carries which admin
// user asked for it.
const operatorConsoleActor = "operator-console"

// The confirmation bar an operator may set. The database already refuses zero
// and negative counts; these bounds are the console's, and they exist because
// the two directions fail differently.
//
// Below the floor a deposit is credited on almost no finality, and a reorg
// takes back money the merchant has already released -- the one failure this
// whole subsystem exists to prevent. The ceiling is not a safety limit but a
// mistake catcher: a fat-fingered 2500 on a three-second chain is a two-hour
// wait that reads as "deposits have stopped arriving".
const (
	MinRequiredConfirmations = 1
	MaxRequiredConfirmations = 1000
)

type setConfirmationPolicyRequest struct {
	RequiredConfirmationCount int64  `json:"required_confirmation_count"`
	ChangeReason              string `json:"change_reason"`
}

type setConfirmationPolicyResponse struct {
	BlockchainID              uuid.UUID `json:"blockchain_id"`
	PolicyID                  uuid.UUID `json:"policy_id"`
	Version                   int64     `json:"version"`
	PreviousVersion           int64     `json:"previous_version"`
	Mode                      string    `json:"mode"`
	RequiredConfirmationCount int64     `json:"required_confirmation_count"`
	PreviousRequiredCount     int64     `json:"previous_required_confirmation_count"`
	ActivatedAt               time.Time `json:"activated_at"`
}

// SetConfirmationPolicy activates a new confirmation policy version for one
// network.
//
// A policy version is immutable -- confirmation_policies carries a trigger that
// refuses UPDATE and DELETE -- so changing the bar means adding the next
// version and moving the head that names the live one. Both happen in one
// transaction: a head pointing at a version that does not exist, or a version
// nothing points at, are each worse than the change not happening.
//
// Nothing already confirmed moves. Every chain_transactions row froze its own
// effective_policy_version at detection and keeps being judged by it, so
// raising the bar cannot un-credit money that has already been released, and
// lowering it cannot retroactively credit anything. A new policy governs the
// transactions detected after it.
func (h *Handler) SetConfirmationPolicy(w http.ResponseWriter, r *http.Request) error {
	blockchainID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		return apperr.E(apperr.Invalid, "blockchain id must be a uuid", err)
	}

	var request setConfirmationPolicyRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		return apperr.E(apperr.Invalid, "request body must be a JSON object", err)
	}
	reason := strings.TrimSpace(request.ChangeReason)
	if reason == "" {
		// The column refuses a blank one, and a version whose reason is blank
		// is a change nobody can account for six months later.
		return apperr.E(apperr.Invalid, "change_reason is required", nil)
	}
	if request.RequiredConfirmationCount < MinRequiredConfirmations ||
		request.RequiredConfirmationCount > MaxRequiredConfirmations {
		return apperr.E(apperr.Invalid, fmt.Sprintf(
			"required_confirmation_count must be between %d and %d",
			MinRequiredConfirmations, MaxRequiredConfirmations), nil)
	}

	var response setConfirmationPolicyResponse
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

		// Only the count is editable. The four phase modes exist in the schema
		// and in the confirmation worker, but nothing provisions one today
		// (chainsync/provisioning/seed.go writes count for every family), and a
		// mode whose phases this network's scanner never reports is a mode
		// under which no transaction ever confirms.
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
			// Refused rather than accepted as a no-op: a version whose only
			// content is "unchanged" makes the history harder to read for
			// nothing.
			return apperr.E(apperr.Conflict, fmt.Sprintf(
				"this network already requires %d confirmations", previous), nil)
		}

		now := time.Now().UTC()
		version := current.Version + 1
		policyID := provisioning.ConfirmationPolicyID(blockchainID, version)
		required := request.RequiredConfirmationCount
		policy := models.ConfirmationPolicy{
			ID: policyID, BlockchainID: blockchainID, Version: version,
			Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
			CreatedBy: operatorConsoleActor, ChangeReason: reason,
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
				"activated_by":      operatorConsoleActor,
				"activation_reason": reason,
				"activated_at":      now,
				"updated_at":        now,
			}).Error; err != nil {
			return apperr.E(apperr.Internal, "could not activate the new confirmation policy", err)
		}

		response = setConfirmationPolicyResponse{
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
