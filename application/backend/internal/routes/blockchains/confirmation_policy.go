package blockchains

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/apperr"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/jsonresponse"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/routes"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Console bounds: the floor guards against crediting on no finality; the ceiling only catches typos.
const (
	MinRequiredConfirmations = 1
	MaxRequiredConfirmations = 1000
)

// The count decides when deposits are final, so a person decides it: the console's audit row records it as sent.
type SetConfirmationPolicyRequest struct {
	RequiredConfirmationCount int64     `json:"required_confirmation_count"`
	ChangeReason              string    `json:"change_reason"`
	ConsoleAuditEventID       uuid.UUID `json:"console_audit_event_id"`
}

const (
	confirmationPolicyAction        = "confirmation_policy.configure"
	confirmationPolicyConsoleAction = "admin_console.confirmation_policy.configure"
)

type SetConfirmationPolicyResponse struct {
	BlockchainID              uuid.UUID `json:"network_id"`
	PolicyID                  uuid.UUID `json:"policy_id"`
	Version                   int64     `json:"version"`
	PreviousVersion           int64     `json:"previous_version"`
	RequiredConfirmationCount int64     `json:"required_confirmation_count"`
	PreviousRequiredCount     int64     `json:"previous_required_confirmation_count"`
	ActivatedAt               time.Time `json:"at"`
}

type Handler struct{ db *gorm.DB }

func NewHandler(db *gorm.DB) *Handler { return &Handler{db: db} }

// A network's confirmation count is an operator's to change.
func (h *Handler) RegisterConfirmationPolicy(router *routes.Router) {
	router.Handle("POST /api/v1/networks/{network_id}/confirmation-policy",
		apperr.Wrap(h.SetConfirmationPolicy))
}

// Versions are immutable: insert the next one and move the head in one transaction.
// A higher count also governs every transaction still confirming, and one that lands again (the writer's); a confirmed
// one keeps the version it captured, and so does every one when the count is lowered.
func (h *Handler) SetConfirmationPolicy(w http.ResponseWriter, r *http.Request) error {
	blockchainID, err := uuid.Parse(r.PathValue("network_id"))
	if err != nil {
		return apperr.E(apperr.Invalid, "network id must be a uuid", err)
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
	if !ops.PrintableText(reason) {
		return apperr.E(apperr.Invalid, "change_reason must be 1 to 200 printable characters", nil)
	}
	if request.RequiredConfirmationCount < MinRequiredConfirmations ||
		request.RequiredConfirmationCount > MaxRequiredConfirmations {
		return apperr.E(apperr.Invalid, fmt.Sprintf(
			"required_confirmation_count must be between %d and %d",
			MinRequiredConfirmations, MaxRequiredConfirmations), nil)
	}
	if request.ConsoleAuditEventID == uuid.Nil {
		return apperr.E(apperr.Invalid, "console_audit_event_id is required", nil)
	}
	door := ops.ConsoleDoor{Operator: operator, Reason: reason, ConsoleAuditEventID: request.ConsoleAuditEventID}

	var response SetConfirmationPolicyResponse
	err = h.db.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		person, err := ops.ConsoleDoorActor(tx, confirmationPolicyConsoleAction, blockchainID.String(), door,
			map[string]any{"required_confirmation_count": request.RequiredConfirmationCount,
				"change_reason": request.ChangeReason}, confirmationPolicyAction)
		if err != nil {
			return apperr.E(apperr.Invalid, err.Error(), err)
		}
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

		// Database time, as every stamp the database compares.
		now, err := dbclock.Transaction(tx)
		if err != nil {
			return apperr.E(apperr.Internal, "could not read the database clock", err)
		}
		version := current.Version + 1
		policyID := provisioning.ConfirmationPolicyID(blockchainID, version)
		policy := models.ConfirmationPolicy{
			ID: policyID, BlockchainID: blockchainID, Version: version, RequiredConfirmationCount: &required,
			CreatedBy: operator, ChangeReason: reason,
			ActivatedAt: now, CreatedAt: now,
		}
		if err := tx.Create(&policy).Error; err != nil {
			return apperr.E(apperr.Internal, "could not record the new confirmation policy", err)
		}
		if err := tx.Model(&models.ConfirmationPolicyHead{}).
			Where("blockchain_id = ?", blockchainID).
			Updates(map[string]any{"policy_id": policyID, "policy_version": version}).Error; err != nil {
			return apperr.E(apperr.Internal, "could not activate the new confirmation policy", err)
		}
		if err := ops.RaiseConfirmingCount(tx, policy); err != nil {
			return apperr.E(apperr.Internal, "could not raise the count of the transactions still confirming", err)
		}
		if _, err := ops.RecordConsoleDoorAudit(tx, door, person, confirmationPolicyAction, "blockchain",
			blockchainID.String(),
			map[string]any{"version": current.Version, "required_confirmation_count": previous},
			map[string]any{"version": version, "required_confirmation_count": required, "change_reason": reason},
		); err != nil {
			return apperr.E(apperr.Internal, "could not record the confirmation policy change", err)
		}

		response = SetConfirmationPolicyResponse{
			BlockchainID: blockchainID, PolicyID: policyID,
			Version: version, PreviousVersion: current.Version,
			RequiredConfirmationCount: required, PreviousRequiredCount: previous,
			ActivatedAt: now,
		}
		return nil
	})
	if err != nil {
		return err
	}
	return jsonresponse.RespondWithJSON(w, http.StatusOK, response)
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
	if uint64(required) <= depth { //nolint:gosec // G115: the door held it to 1..1000
		return apperr.E(apperr.Invalid, fmt.Sprintf(
			"a Bitcoin network must require more than BITCOIN_CANONICAL_MAX_REORG_DEPTH (%d) confirmations: "+
				"a reorg that deep takes back coins already counted as confirmed", depth), nil)
	}
	return nil
}
