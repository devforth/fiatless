// Package assets is the console's add-token flow; it only calls ops.AdmitAsset and ops.EnableAsset.
package assets

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/apperr"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/jsonresponse"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Never admits a token no describer in this process has read.
type Handler struct {
	db         *gorm.DB
	describers map[uuid.UUID]tokenmeta.Describer
}

func NewHandler(db *gorm.DB, describers map[uuid.UUID]tokenmeta.Describer) *Handler {
	return &Handler{db: db, describers: describers}
}

func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/networks/{network_id}/assets/describe", apperr.Wrap(h.Describe))
	router.Handle("POST /api/v1/networks/{network_id}/assets", apperr.Wrap(h.Admit))
	router.Handle("POST /api/v1/networks/{network_id}/assets/{asset_id}/enable", apperr.Wrap(h.Enable))
}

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

const (
	statusAdopted  = "adopted"
	statusAdmitted = "admitted"
)

type DescribeResponse struct {
	BlockchainID    uuid.UUID `json:"network_id"`
	Standard        string    `json:"standard"`
	Contract        string    `json:"contract"`
	Name            string    `json:"name"`
	Symbol          string    `json:"symbol"`
	Decimals        int       `json:"decimals"`
	ChainAssetID    uuid.UUID `json:"asset_id"`
	AlreadyAdmitted bool      `json:"already_admitted"`
	State           *string   `json:"state"`
}

// A token listed under a coin's code is that coin's money to a merchant, so a person lists it: the console's audit row
// records the request as sent.
type AdmitRequest struct {
	Contract            string    `json:"contract"`
	Coin                string    `json:"coin"`
	Decimals            *int      `json:"decimals"`
	Reason              string    `json:"reason"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

type AdmitResponse struct {
	ChainAssetID    uuid.UUID `json:"asset_id"`
	Revision        int64     `json:"revision"`
	AssetCount      int       `json:"asset_count"`
	AlreadyAdmitted bool      `json:"already_admitted"`
	Status          string    `json:"status"`
	Message         string    `json:"message"`
}

type EnableRequest struct {
	Deposit    bool   `json:"deposit"`
	Withdraw   bool   `json:"withdraw"`
	VerifiedBy string `json:"verification_source"`
	Reason     string `json:"reason"`
	// Set to go live beside another active asset of the coin on the network.
	ConfirmSameCoin     *bool     `json:"confirm_same_coin"`
	ConsoleAuditEventID uuid.UUID `json:"console_audit_event_id"`
}

const (
	reasonCoinAlreadyActive = "coin_already_active"

	admitAction         = "chain_asset.admit"
	admitConsoleAction  = "admin_console.assets.admit"
	enableAction        = "chain_asset.enable"
	enableConsoleAction = "admin_console.assets.enable"
)

// The person the console's row names, when the row records this very request, fresh and unused.
func (h *Handler) person(r *http.Request, consoleAction, target string, door ops.ConsoleDoor, decision map[string]any,
	doneAction string) (string, error) {
	if door.ConsoleAuditEventID == uuid.Nil {
		return "", apperr.E(apperr.Invalid, "console_audit_event_id is required", nil)
	}
	person, err := ops.ConsoleDoorActor(h.db.WithContext(r.Context()), consoleAction, target, door, decision, doneAction)
	if errors.Is(err, ops.ErrInvalidConsoleDoor) {
		return "", apperr.E(apperr.Invalid, err.Error(), err)
	}
	return person, err
}

type EnableResponse struct {
	ChainAssetID      uuid.UUID `json:"asset_id"`
	VerifiedPosition  int64     `json:"verified_position"`
	VerifiedBlockHash string    `json:"verified_block_hash"`
	AuditEventID      uuid.UUID `json:"audit_event_id"`
}

func (h *Handler) Describe(w http.ResponseWriter, r *http.Request) error {
	blockchainID, err := blockchainPath(r)
	if err != nil {
		return err
	}
	contract, err := routes.QueryValue(r, "contract")
	if err != nil {
		return err
	}
	if contract = strings.TrimSpace(contract); contract == "" {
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
	return jsonresponse.RespondWithJSON(w, http.StatusOK, DescribeResponse{
		BlockchainID: blockchainID, Standard: string(description.Standard),
		Contract: description.Contract, Name: description.Name, Symbol: description.Symbol,
		Decimals: description.Decimals, ChainAssetID: chainAssetID,
		AlreadyAdmitted: state != nil, State: state,
	})
}

// Decimals come from the chain; the request's value only confirms them, and a mismatch is refused.
func (h *Handler) Admit(w http.ResponseWriter, r *http.Request) error {
	blockchainID, err := blockchainPath(r)
	if err != nil {
		return err
	}
	var payload *AdmitRequest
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
	// A coin's code, 64 characters at most, or its id; Postgres would refuse a NUL with a 500.
	coin := strings.TrimSpace(payload.Coin)
	if routes.PlainValue(coin, 64) != nil {
		return apperr.E(apperr.Invalid, "coin must be a coin's code or id: 1-64 characters, none a control, format, "+
			"separator or replacement character", nil)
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
	door := ops.ConsoleDoor{Operator: "operator:" + principal.KeyID(), Reason: reason,
		ConsoleAuditEventID: payload.ConsoleAuditEventID}
	person, err := h.person(r, admitConsoleAction, blockchainID.String(), door, map[string]any{
		"contract": payload.Contract, "coin": payload.Coin, "decimals": payload.Decimals, "reason": payload.Reason,
	}, admitAction)
	if err != nil {
		return err
	}
	chainName, err := h.network(r.Context(), blockchainID)
	if err != nil {
		return err
	}
	description, done, err := h.describe(w, r, blockchainID, contract)
	if done {
		return err
	}
	if _, done, err := h.identity(w, r, blockchainID, description); done {
		return err
	}

	// Admission reads the contract again and refuses the request's decimals unless the chain reports them.
	// It waits out a scanner tick and runs again after a lock race or a concurrent publication.
	result, err := ops.AdmitAsset(r.Context(), h.db, ops.AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: description.Standard,
		Contract: description.Contract, TokenProgram: description.TokenProgram,
		Decimals: *payload.Decimals, Describer: h.describers[blockchainID], Coin: coin,
		Operator: door.Operator, Reason: reason, Person: person, ConsoleAuditEventID: door.ConsoleAuditEventID,
	})
	switch {
	case errors.Is(err, ops.ErrDecimalsMismatch):
		return refuse(w, r, reasonDecimalsMismatch, err.Error())
	case errors.Is(err, ops.ErrContractUnreadable):
		return apperr.E(apperr.Unavailable, "the network's node did not answer; try again in a moment", err)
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
			"other admissions on this network published first on every attempt; try again")
	case errors.Is(err, provisioning.ErrInvalidAdmission):
		return apperr.E(apperr.Invalid, err.Error(), nil)
	case err != nil:
		return apperr.E(apperr.Internal, "could not admit the asset", err)
	}
	token := description.Symbol
	if token == "" {
		token = description.Contract
	}
	if result.AlreadyAdmitted {
		return jsonresponse.RespondWithJSON(w, http.StatusOK, AdmitResponse{
			ChainAssetID: result.ChainAssetID, Revision: result.Revision,
			AssetCount: result.AssetCount, AlreadyAdmitted: true, Status: statusAdmitted,
			Message: fmt.Sprintf(
				"%s was already admitted on %s; nothing changed. If it is still pending, enable it on the network's page.",
				token, chainName),
		})
	}
	// The checkpoint adopted the revision with the admission, so the scanner reloads before its next block.
	return jsonresponse.RespondWithJSON(w, http.StatusAccepted, AdmitResponse{
		ChainAssetID: result.ChainAssetID, Revision: result.Revision,
		AssetCount: result.AssetCount, AlreadyAdmitted: false, Status: statusAdopted,
		Message: fmt.Sprintf(
			"%s is admitted on %s, and the scanner decodes it from its next block. It stays inert until you enable it on the network's page.",
			token, chainName),
	})
}

func (h *Handler) Enable(w http.ResponseWriter, r *http.Request) error {
	blockchainID, err := blockchainPath(r)
	if err != nil {
		return err
	}
	chainAssetID, err := uuid.Parse(r.PathValue("asset_id"))
	if err != nil || chainAssetID == uuid.Nil {
		return apperr.E(apperr.Invalid, "invalid asset id", err)
	}
	var payload *EnableRequest
	if err := routes.DecodeJSON(r, &payload); err != nil {
		return err
	}
	if payload == nil {
		return apperr.E(apperr.Invalid, "a request body is required", nil)
	}
	if !payload.Deposit && !payload.Withdraw {
		return apperr.E(apperr.Invalid, "at least one of deposit or withdraw is required", nil)
	}
	verifiedBy, err := printable(payload.VerifiedBy, "verification_source")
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
	door := ops.ConsoleDoor{Operator: "operator:" + principal.KeyID(), Reason: reason,
		ConsoleAuditEventID: payload.ConsoleAuditEventID}
	decision := map[string]any{"deposit": payload.Deposit, "withdraw": payload.Withdraw,
		"verification_source": payload.VerifiedBy, "reason": payload.Reason}
	if payload.ConfirmSameCoin != nil {
		decision["confirm_same_coin"] = *payload.ConfirmSameCoin
	}
	person, err := h.person(r, enableConsoleAction, chainAssetID.String(), door, decision, enableAction)
	if err != nil {
		return err
	}
	result, err := ops.EnableAsset(r.Context(), h.db, ops.EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: chainAssetID,
		Deposit: payload.Deposit, Withdraw: payload.Withdraw,
		Operator: door.Operator, Reason: reason, VerificationSource: verifiedBy,
		SameCoinConfirmed: payload.ConfirmSameCoin != nil && *payload.ConfirmSameCoin,
		Person:            person, ConsoleAuditEventID: door.ConsoleAuditEventID,
	})
	switch {
	case errors.Is(err, ops.ErrSameCoinActive):
		return refuse(w, r, reasonCoinAlreadyActive, err.Error())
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
	case errors.Is(err, ops.ErrArrivalsBusy):
		return refuse(w, r, reasonScannerBusy,
			"the scanner was writing a payment of the token; nothing changed, try again in a moment")
	case err != nil:
		return apperr.E(apperr.Internal, "could not enable the asset", err)
	}
	return jsonresponse.RespondWithJSON(w, http.StatusOK, EnableResponse{
		ChainAssetID: result.ChainAssetID, VerifiedPosition: result.VerifiedPosition,
		VerifiedBlockHash: result.VerifiedHash, AuditEventID: result.AuditEventID,
	})
}

// done reports that the response has been decided.
func (h *Handler) describe(
	w http.ResponseWriter, r *http.Request, blockchainID uuid.UUID, contract string,
) (tokenmeta.Description, bool, error) {
	var none tokenmeta.Description
	describer, ok := h.describers[blockchainID]
	if !ok {
		return none, true, refuse(w, r, reasonNoDescriber,
			"no running runtime in this process can describe tokens for this network: XRPL holds XRP only and "+
				"Bitcoin has no tokens; for another network, enable the chain here first")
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

// Same constructor as AdmitAsset, so "already admitted" matches what admission would key.
func (h *Handler) identity(
	w http.ResponseWriter, r *http.Request, blockchainID uuid.UUID, description tokenmeta.Description,
) (uuid.UUID, bool, error) {
	asset, err := ops.AssetIdentity(description.Standard, description.Contract, description.TokenProgram)
	if err != nil {
		return uuid.Nil, true, refuse(w, r, reasonUnsupportedStandard, err.Error())
	}
	return provisioning.DeriveCanonicalAssetID(blockchainID, asset.Key().String()), false, nil
}

func (h *Handler) assetState(ctx context.Context, blockchainID, chainAssetID uuid.UUID) (*string, error) {
	var found struct {
		State string `gorm:"column:state"`
	}
	result := h.db.WithContext(ctx).Raw(`
		SELECT state FROM chain_assets WHERE id = ? AND blockchain_id = ?
	`, chainAssetID, blockchainID).Scan(&found)
	if result.Error != nil {
		return nil, apperr.E(apperr.Internal, "could not read the asset's state", result.Error)
	}
	if result.RowsAffected != 1 {
		return nil, nil
	}
	return &found.State, nil
}

func (h *Handler) network(ctx context.Context, blockchainID uuid.UUID) (string, error) {
	if h == nil || h.db == nil {
		return "", apperr.E(apperr.Internal, "asset control plane is unavailable", nil)
	}
	var name string
	result := h.db.WithContext(ctx).Raw(`SELECT `+sqlfrag.NetworkName("network")+` FROM blockchains AS network
		 WHERE network.id = ?`, blockchainID).Scan(&name)
	if result.Error != nil {
		return "", apperr.E(apperr.Internal, "could not read the network", result.Error)
	}
	if result.RowsAffected != 1 {
		return "", apperr.E(apperr.NotFound, "network not found", nil)
	}
	return name, nil
}

// A refusal's reason is its error.code.
func refuse(w http.ResponseWriter, r *http.Request, reason, message string) error {
	apperr.WriteError(w, r, http.StatusConflict, apperr.Detail{Code: reason, Message: message})
	return nil
}

func blockchainPath(r *http.Request) (uuid.UUID, error) {
	blockchainID, err := uuid.Parse(r.PathValue("network_id"))
	if err != nil || blockchainID == uuid.Nil {
		return uuid.Nil, apperr.E(apperr.Invalid, "invalid network id", err)
	}
	return blockchainID, nil
}

func printable(value, field string) (string, error) {
	text := strings.TrimSpace(value)
	if !ops.PrintableText(text) {
		return "", apperr.E(apperr.Invalid, field+" must be 1 to 200 printable characters", nil)
	}
	return text, nil
}
