// Package assets is the console's "add a custom token" flow, MetaMask-style:
// describe the contract by asking it, admit it with the decimals the chain
// reports, enable it once a person has verified it. It adds no second way to
// list a token: admission and activation are ops.AdmitAsset and
// ops.EnableAsset, the CLI's own procedures under the same audit rows, and
// mainnet keeps the CLI (server/router.go mounts this only off mainnet, with
// the other operator routes).
package assets

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"fiatless/internal/apiauth"
	"fiatless/internal/apperr"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/ops"
	"fiatless/internal/reqctx"
	"fiatless/internal/routes"
	"fiatless/internal/tokenmeta"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Handler serves the token listing flow. describers maps every network a
// running runtime in this process can read contracts on to that runtime's
// describer; a network absent from it cannot be described, and this route
// never admits a token nothing here has read.
type Handler struct {
	db         *gorm.DB
	describers map[uuid.UUID]tokenmeta.Describer
	// revisions answers, per network, the allowlist revision that network's
	// scanner decodes with right now (chains.CollectLiveRevisions). After an
	// admission the route waits on it, so the operator is told whether the
	// token is already decoded or this backend still needs a restart.
	revisions map[uuid.UUID]func() int64
}

func NewHandler(db *gorm.DB, describers map[uuid.UUID]tokenmeta.Describer) *Handler {
	return &Handler{db: db, describers: describers, revisions: map[uuid.UUID]func() int64{}}
}

// SetLiveRevisions hands the handler the scanners' live revision reporters.
func (h *Handler) SetLiveRevisions(revisions map[uuid.UUID]func() int64) {
	if h == nil {
		return
	}
	h.revisions = revisions
	if h.revisions == nil {
		h.revisions = map[uuid.UUID]func() int64{}
	}
}

func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/blockchains/{blockchain_id}/tokens/describe", apperr.Wrap(h.Describe))
	router.Handle("POST /api/v1/blockchains/{blockchain_id}/assets", apperr.Wrap(h.Admit))
	router.Handle("POST /api/v1/blockchains/{blockchain_id}/assets/{chain_asset_id}/enable", apperr.Wrap(h.Enable))
}

// The 409 reasons an operator can act on.
const (
	reasonNoDescriber         = "no_describer"
	reasonNotAToken           = "not_a_token"
	reasonUnsupportedStandard = "unsupported_standard"
	reasonDecimalsMismatch    = "decimals_mismatch"
	reasonScannerBusy         = "scanner_busy"
	reasonCheckpointHalted    = "checkpoint_halted"
	reasonAllowlistRaced      = "allowlist_raced"
	reasonAlreadyActive       = "already_active"
	reasonAssetNotPending     = "asset_not_pending"
	reasonCheckpointUnusable  = "checkpoint_unusable"
)

// Adoption refuses while a scanner tick holds its checkpoint lease, and every
// tick releases the lease when it ends, so a short wait almost always
// succeeds. Variables so a test can shorten the wait.
var (
	scannerBusyBudget = 5 * time.Second
	scannerBusyStep   = 250 * time.Millisecond
)

// After a revision is published the scanner adopts it on its next claim; the
// Tron scanner ticks every three seconds and a tick can spend a few more
// fetching a block, so the route waits long enough to answer "adopted" in
// the common case and says "restart" only when the scanner really did not
// follow. Variables so a test can shorten the wait.
var (
	adoptionBudget = 12 * time.Second
	adoptionStep   = 200 * time.Millisecond
)

// The admission outcomes the console renders.
const (
	statusAdopted        = "adopted"
	statusPendingRestart = "pending_restart"
	statusAdmitted       = "admitted"
)

type describeResponse struct {
	BlockchainID    uuid.UUID `json:"blockchain_id"`
	Standard        string    `json:"standard"`
	Contract        string    `json:"contract"`
	Name            string    `json:"name"`
	Symbol          string    `json:"symbol"`
	Decimals        int       `json:"decimals"`
	ChainAssetID    uuid.UUID `json:"chain_asset_id"`
	AlreadyAdmitted bool      `json:"already_admitted"`
	State           *string   `json:"state"`
}

type admitRequest struct {
	Contract string `json:"contract"`
	Coin     string `json:"coin"`
	Decimals *int   `json:"decimals"`
	Reason   string `json:"reason"`
}

type admitResponse struct {
	ChainAssetID    uuid.UUID `json:"chain_asset_id"`
	Revision        int64     `json:"revision"`
	AssetCount      int       `json:"asset_count"`
	AlreadyAdmitted bool      `json:"already_admitted"`
	Status          string    `json:"status"`
	Message         string    `json:"message"`
}

type enableRequest struct {
	Deposit    bool   `json:"deposit"`
	Withdraw   bool   `json:"withdraw"`
	Sweep      bool   `json:"sweep"`
	VerifiedBy string `json:"verified_by"`
	Reason     string `json:"reason"`
}

type enableResponse struct {
	ChainAssetID      uuid.UUID `json:"chain_asset_id"`
	VerifiedPosition  int64     `json:"verified_position"`
	VerifiedBlockHash string    `json:"verified_block_hash"`
	AuditEventID      uuid.UUID `json:"audit_event_id"`
}

// Describe asks the contract what it is and says whether this deployment
// already lists it. It writes nothing.
func (h *Handler) Describe(w http.ResponseWriter, r *http.Request) error {
	blockchainID, err := blockchainPath(r)
	if err != nil {
		return err
	}
	contract := strings.TrimSpace(r.URL.Query().Get("contract"))
	if contract == "" {
		return apperr.E(apperr.Invalid, "contract is required", nil)
	}
	if _, err := h.network(r.Context(), blockchainID); err != nil {
		return err
	}
	description, done, err := h.describe(w, r, blockchainID, contract)
	if done {
		return err
	}
	chainAssetID, done, err := h.identity(w, r, blockchainID, description)
	if done {
		return err
	}
	state, err := h.assetState(r.Context(), blockchainID, chainAssetID)
	if err != nil {
		return err
	}
	return utils.RespondWithJSON(w, http.StatusOK, describeResponse{
		BlockchainID: blockchainID, Standard: string(description.Standard),
		Contract: description.Contract, Name: description.Name, Symbol: description.Symbol,
		Decimals: description.Decimals, ChainAssetID: chainAssetID,
		AlreadyAdmitted: state != nil, State: state,
	})
}

// Admit describes the contract again server-side and admits it with the
// decimals the chain reports: the request's decimals are a confirmation, and
// a disagreement is refused rather than resolved either way.
func (h *Handler) Admit(w http.ResponseWriter, r *http.Request) error {
	blockchainID, err := blockchainPath(r)
	if err != nil {
		return err
	}
	var payload *admitRequest
	if err := routes.DecodeJSON(r, &payload); err != nil {
		return err
	}
	if payload == nil {
		return apperr.E(apperr.Invalid, "a request body is required", nil)
	}
	contract := strings.TrimSpace(payload.Contract)
	if contract == "" {
		return apperr.E(apperr.Invalid, "contract is required", nil)
	}
	coin := strings.TrimSpace(payload.Coin)
	if coin == "" {
		return apperr.E(apperr.Invalid, "coin is required", nil)
	}
	if payload.Decimals == nil || *payload.Decimals < 0 {
		return apperr.E(apperr.Invalid, "decimals is required and must not be negative", nil)
	}
	reason, err := printable(payload.Reason, "reason")
	if err != nil {
		return err
	}
	principal, ok := apiauth.PrincipalFromContext(r.Context())
	if !ok {
		return apperr.E(apperr.Unauthorized, "unauthorized", nil)
	}
	chainName, err := h.network(r.Context(), blockchainID)
	if err != nil {
		return err
	}
	description, done, err := h.describe(w, r, blockchainID, contract)
	if done {
		return err
	}
	if *payload.Decimals != description.Decimals {
		return refuse(w, r, reasonDecimalsMismatch, fmt.Sprintf(
			"the contract reports %d decimals, the request says %d; the chain's answer is the truth, correct the request",
			description.Decimals, *payload.Decimals))
	}
	if _, done, err := h.identity(w, r, blockchainID, description); done {
		return err
	}

	// The API key identity, as the sweep gate records it: the console names
	// the human in its own audit row before the call reaches here.
	result, err := h.admit(r.Context(), ops.AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: description.Standard,
		Contract: description.Contract, TokenProgram: description.TokenProgram,
		Decimals: description.Decimals, Coin: coin,
		Operator: "operator:" + principal.KeyID(), Reason: reason,
	})
	switch {
	case errors.Is(err, ops.ErrUnknownCoin):
		return apperr.E(apperr.Invalid, err.Error(), nil)
	case errors.Is(err, provisioning.ErrScannerBusy):
		return refuse(w, r, reasonScannerBusy,
			"a scanner tick held the network's checkpoint lease for the whole wait; try again in a moment")
	case errors.Is(err, provisioning.ErrCheckpointHalted):
		return refuse(w, r, reasonCheckpointHalted,
			"the network's canonical checkpoint is halted; clear the halt before listing a token on it")
	case errors.Is(err, provisioning.ErrAllowlistRaced):
		return refuse(w, r, reasonAllowlistRaced,
			"another admission published a revision on this network at the same moment, twice; try again")
	case errors.Is(err, provisioning.ErrInvalidAdmission):
		return apperr.E(apperr.Invalid, err.Error(), nil)
	case err != nil:
		return apperr.E(apperr.Internal, "could not admit the asset", err)
	}
	// The operator reads a token and a network, never a revision number: the
	// revision is in the JSON for the audit trail and nowhere in the prose.
	token := description.Symbol
	if token == "" {
		token = description.Contract
	}
	if result.AlreadyAdmitted {
		return utils.RespondWithJSON(w, http.StatusOK, admitResponse{
			ChainAssetID: result.ChainAssetID, Revision: result.Revision,
			AssetCount: result.AssetCount, AlreadyAdmitted: true, Status: statusAdmitted,
			Message: fmt.Sprintf(
				"%s was already admitted on %s; nothing changed. If it is still pending, enable it on the network's page.",
				token, chainName),
		})
	}
	if h.waitForAdoption(r.Context(), blockchainID, result.Revision) {
		return utils.RespondWithJSON(w, http.StatusAccepted, admitResponse{
			ChainAssetID: result.ChainAssetID, Revision: result.Revision,
			AssetCount: result.AssetCount, AlreadyAdmitted: false, Status: statusAdopted,
			Message: fmt.Sprintf(
				"%s is admitted on %s and the scanner already decodes it. It stays inert until you enable it on the network's page.",
				token, chainName),
		})
	}
	return utils.RespondWithJSON(w, http.StatusAccepted, admitResponse{
		ChainAssetID: result.ChainAssetID, Revision: result.Revision,
		AssetCount: result.AssetCount, AlreadyAdmitted: false, Status: statusPendingRestart,
		Message: fmt.Sprintf(
			"%s is admitted on %s, but this backend has not picked it up. Restart the backend, then enable the token on the network's page.",
			token, chainName),
	})
}

// waitForAdoption reports whether the network's scanner in this process has
// moved to revision within the adoption budget. A network with no live
// reporter cannot be waited on and answers false at once.
func (h *Handler) waitForAdoption(ctx context.Context, blockchainID uuid.UUID, revision int64) bool {
	live, ok := h.revisions[blockchainID]
	if !ok || live == nil {
		return false
	}
	deadline := time.Now().Add(adoptionBudget)
	for {
		if live() >= revision {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(adoptionStep):
		}
	}
}

// Enable activates an admitted asset with the capabilities requested,
// recording how the operator verified it and the chain position it was
// verified at.
func (h *Handler) Enable(w http.ResponseWriter, r *http.Request) error {
	blockchainID, err := blockchainPath(r)
	if err != nil {
		return err
	}
	chainAssetID, err := uuid.Parse(r.PathValue("chain_asset_id"))
	if err != nil || chainAssetID == uuid.Nil {
		return apperr.E(apperr.Invalid, "invalid chain asset id", err)
	}
	var payload *enableRequest
	if err := routes.DecodeJSON(r, &payload); err != nil {
		return err
	}
	if payload == nil {
		return apperr.E(apperr.Invalid, "a request body is required", nil)
	}
	if !payload.Deposit && !payload.Withdraw && !payload.Sweep {
		return apperr.E(apperr.Invalid, "at least one of deposit, withdraw or sweep is required", nil)
	}
	verifiedBy, err := printable(payload.VerifiedBy, "verified_by")
	if err != nil {
		return err
	}
	reason, err := printable(payload.Reason, "reason")
	if err != nil {
		return err
	}
	principal, ok := apiauth.PrincipalFromContext(r.Context())
	if !ok {
		return apperr.E(apperr.Unauthorized, "unauthorized", nil)
	}
	if h == nil || h.db == nil {
		return apperr.E(apperr.Internal, "asset control plane is unavailable", nil)
	}
	result, err := ops.EnableAsset(r.Context(), h.db, ops.EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: chainAssetID,
		Deposit: payload.Deposit, Withdraw: payload.Withdraw, Sweep: payload.Sweep,
		Operator: "operator:" + principal.KeyID(), Reason: reason, VerificationSource: verifiedBy,
	})
	switch {
	case errors.Is(err, ops.ErrAssetNotAdmitted):
		return apperr.E(apperr.NotFound, "asset not found on this network; admit it first", err)
	case errors.Is(err, ops.ErrAssetAlreadyActive):
		return refuse(w, r, reasonAlreadyActive, err.Error())
	case errors.Is(err, ops.ErrAssetNotPending):
		return refuse(w, r, reasonAssetNotPending, err.Error())
	case errors.Is(err, ops.ErrCheckpointUnusable):
		return refuse(w, r, reasonCheckpointUnusable,
			"the network has no usable checkpoint to record the verification point: the chain must be "+
				"scanning, so restart the backend after admission and wait for the scanner to ingest a "+
				"block (a halted chain needs its halt cleared first)")
	case err != nil:
		return apperr.E(apperr.Internal, "could not enable the asset", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, enableResponse{
		ChainAssetID: result.ChainAssetID, VerifiedPosition: result.VerifiedPosition,
		VerifiedBlockHash: result.VerifiedHash, AuditEventID: result.AuditEventID,
	})
}

// describe asks the network's runtime about the contract, answering the
// request itself when the network cannot be described here or the contract is
// not a token. done reports that the response has been decided.
func (h *Handler) describe(
	w http.ResponseWriter, r *http.Request, blockchainID uuid.UUID, contract string,
) (tokenmeta.Description, bool, error) {
	var none tokenmeta.Description
	describer, ok := h.describers[blockchainID]
	if !ok {
		return none, true, refuse(w, r, reasonNoDescriber,
			"no running runtime in this process can describe tokens for this network; "+
				"its node connection is what reads the contract, so enable the chain here first")
	}
	description, err := describer.Describe(r.Context(), contract)
	switch {
	case errors.Is(err, tokenmeta.ErrInvalidContract):
		return none, true, apperr.E(apperr.Invalid, err.Error(), nil)
	case errors.Is(err, tokenmeta.ErrNotAToken):
		return none, true, refuse(w, r, reasonNotAToken, err.Error())
	case err != nil:
		// The cause names the node; the public sentence must not.
		return none, true, apperr.E(apperr.Unavailable,
			"the network's node did not answer; try again in a moment", err)
	}
	return description, false, nil
}

// admit runs ops.AdmitAsset, waiting out a scanner tick that holds the
// checkpoint lease and retrying one concurrent publish. Nothing is written
// by a refused attempt, so a retry starts clean.
func (h *Handler) admit(ctx context.Context, request ops.AdmitAssetRequest) (provisioning.AdmissionResult, error) {
	if h == nil || h.db == nil {
		return provisioning.AdmissionResult{}, errors.New("asset control plane is unavailable")
	}
	deadline := time.Now().Add(scannerBusyBudget)
	raced := false
	for {
		result, err := ops.AdmitAsset(ctx, h.db, request)
		switch {
		case errors.Is(err, provisioning.ErrScannerBusy) && time.Now().Before(deadline):
			select {
			case <-ctx.Done():
				return result, ctx.Err()
			case <-time.After(scannerBusyStep):
			}
			continue
		case errors.Is(err, provisioning.ErrAllowlistRaced) && !raced:
			raced = true
			continue
		}
		return result, err
	}
}

// identity derives the id admission would give this token, through the same
// constructor AdmitAsset uses, so the console can say "already admitted"
// before anything is written. A description admission cannot key (a
// Token-2022 mint) is refused here with admission's own sentence, before
// either route writes anything. done reports that the response has been decided.
func (h *Handler) identity(
	w http.ResponseWriter, r *http.Request, blockchainID uuid.UUID, description tokenmeta.Description,
) (uuid.UUID, bool, error) {
	asset, err := ops.AssetIdentity(description.Standard, description.Contract, description.TokenProgram)
	if err != nil {
		return uuid.Nil, true, refuse(w, r, reasonUnsupportedStandard, err.Error())
	}
	return provisioning.DeriveCanonicalAssetID(blockchainID, asset.Key().String()), false, nil
}

// assetState is the chain_asset_states.state for the asset, nil when the
// asset was never admitted on the network.
func (h *Handler) assetState(ctx context.Context, blockchainID, chainAssetID uuid.UUID) (*string, error) {
	var found struct {
		State string `gorm:"column:state"`
	}
	result := h.db.WithContext(ctx).Raw(`
		SELECT state FROM chain_asset_states
		 WHERE chain_asset_id = ? AND blockchain_id = ?
	`, chainAssetID, blockchainID).Scan(&found)
	if result.Error != nil {
		return nil, apperr.E(apperr.Internal, "could not read the asset's state", result.Error)
	}
	if result.RowsAffected != 1 {
		return nil, nil
	}
	return &found.State, nil
}

// network checks the blockchain exists and names it the way the console
// does, "Tron (NILE)", for the sentence the operator reads after admitting.
func (h *Handler) network(ctx context.Context, blockchainID uuid.UUID) (string, error) {
	if h == nil || h.db == nil {
		return "", apperr.E(apperr.Internal, "asset control plane is unavailable", nil)
	}
	var found struct {
		Chain   string `gorm:"column:chain"`
		Network string `gorm:"column:network"`
	}
	result := h.db.WithContext(ctx).Raw(`
		SELECT chain.name AS chain, network.network AS network
		  FROM blockchains AS network
		  JOIN chains AS chain ON chain.id = network.chain_id
		 WHERE network.id = ?
	`, blockchainID).Scan(&found)
	if result.Error != nil {
		return "", apperr.E(apperr.Internal, "could not read the network", result.Error)
	}
	if result.RowsAffected != 1 {
		return "", apperr.E(apperr.NotFound, "network not found", nil)
	}
	if found.Network == "" {
		return found.Chain, nil
	}
	return found.Chain + " (" + found.Network + ")", nil
}

// refuse is the 409 the console shows verbatim: a stable reason code and the
// sentence that says what to do about it.
func refuse(w http.ResponseWriter, r *http.Request, reason, message string) error {
	return utils.RespondWithJSON(w, http.StatusConflict, map[string]string{
		"reason":     reason,
		"message":    message,
		"request_id": reqctx.RequestID(r.Context()),
	})
}

func blockchainPath(r *http.Request) (uuid.UUID, error) {
	blockchainID, err := uuid.Parse(r.PathValue("blockchain_id"))
	if err != nil || blockchainID == uuid.Nil {
		return uuid.Nil, apperr.E(apperr.Invalid, "invalid blockchain id", err)
	}
	return blockchainID, nil
}

// printable is the rule for operator text on every control-plane route: 1 to
// 200 printable characters.
func printable(value, field string) (string, error) {
	text := strings.TrimSpace(value)
	if text == "" || len(text) > 200 || strings.IndexFunc(text, unicode.IsControl) != -1 {
		return "", apperr.E(apperr.Invalid, field+" must be 1 to 200 printable characters", nil)
	}
	return text, nil
}
