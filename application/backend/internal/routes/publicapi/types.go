package publicapi

import (
	"encoding/json"
	"strings"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"

	"github.com/google/uuid"
)

type networkConfirmationsResponse struct {
	Required int64 `json:"required"`
}

type networkResponse struct {
	ID            uuid.UUID                    `json:"id"`
	Code          string                       `json:"code"`
	Family        string                       `json:"family"`
	Name          string                       `json:"name"`
	NativeSymbol  string                       `json:"native_symbol"`
	Testnet       bool                         `json:"testnet"`
	ExplorerTxURL *string                      `json:"explorer_tx_url"`
	Confirmations networkConfirmationsResponse `json:"confirmations"`
}

type assetCapabilitiesResponse struct {
	Deposit  bool `json:"deposit"`
	Withdraw bool `json:"withdraw"`
}

type assetResponse struct {
	ID        uuid.UUID `json:"id"`
	Code      string    `json:"code"`
	Network   string    `json:"network"`
	NetworkID uuid.UUID `json:"network_id"`
	// Not models.AssetStandard: the models name standards no asset can be listed with.
	Standard        string                    `json:"standard"`
	Decimals        *int                      `json:"decimals"`
	OnchainIdentity json.RawMessage           `json:"onchain_identity"`
	Name            string                    `json:"name"`
	Symbol          string                    `json:"symbol"`
	LogoURL         *string                   `json:"logo_url"`
	Capabilities    assetCapabilitiesResponse `json:"capabilities"`
}

type walletHistorySyncResponse struct {
	Status      models.DepositHistorySyncStatus `json:"status"`
	CompletedAt *time.Time                      `json:"completed_at"`
	Failure     *asyncFailureResponse           `json:"failure"`
}

type asyncFailureResponse struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

type walletResponse struct {
	ID          uuid.UUID                  `json:"id"`
	ExternalID  string                     `json:"external_id"`
	NetworkID   uuid.UUID                  `json:"network_id"`
	Address     *string                    `json:"address"`
	AddressType string                     `json:"address_type"`
	RoutingTag  *string                    `json:"routing_tag"`
	Status      models.DepositWalletStatus `json:"status"`
	HistorySync walletHistorySyncResponse  `json:"history_sync"`
	AssetIDs    []uuid.UUID                `json:"asset_ids"`
	Failure     *asyncFailureResponse      `json:"failure"`
	CreatedAt   time.Time                  `json:"created_at"`
	UpdatedAt   time.Time                  `json:"updated_at"`
}

// Project scoped: there is no per-wallet balance; reconcile a wallet via /transactions?wallet_id=.
type projectBalanceResponse struct {
	NetworkID uuid.UUID          `json:"network_id"`
	AssetID   uuid.UUID          `json:"asset_id"`
	Confirmed ledger.ExactAmount `json:"confirmed"`
	Held      ledger.ExactAmount `json:"held"`
	Available ledger.ExactAmount `json:"available"`
	Spendable bool               `json:"spendable"`
}

type projectBalancesResponse struct {
	NetworkID uuid.UUID                `json:"network_id"`
	Balances  []projectBalanceResponse `json:"balances"`
}

type transactionInclusionResponse struct {
	Position *int64  `json:"position"`
	Hash     *string `json:"hash"`
}

type transactionConfirmationResponse struct {
	Current           *int64    `json:"current"`
	Required          *int64    `json:"required"`
	Remaining         *int64    `json:"remaining"`
	ProgressPercent   *int16    `json:"progress_percent"`
	InclusionPosition *int64    `json:"inclusion_position"`
	ProcessedPosition *int64    `json:"processed_position"`
	RequiredPosition  *int64    `json:"required_position"`
	PolicyID          uuid.UUID `json:"policy_id"`
	PolicyVersion     int64     `json:"policy_version"`
	CalculatedAt      time.Time `json:"calculated_at"`
	ScannerStale      bool      `json:"scanner_stale"`
	ScannerLag        *int64    `json:"scanner_lag"`
}

// One row per asset; the amount is signed, positive credits the project.
type transactionAmountResponse struct {
	AssetID uuid.UUID          `json:"asset_id"`
	Amount  ledger.ExactAmount `json:"amount"`
}

type transactionWalletResponse struct {
	WalletID   uuid.UUID                   `json:"wallet_id"`
	ExternalID string                      `json:"external_id"`
	Amounts    []transactionAmountResponse `json:"amounts"`
}

type transactionResponse struct {
	ID               uuid.UUID                         `json:"id"`
	NetworkID        uuid.UUID                         `json:"network_id"`
	TxHash           string                            `json:"tx_hash"`
	Amounts          []transactionAmountResponse       `json:"amounts"`
	Wallets          []transactionWalletResponse       `json:"wallets"`
	Sources          []models.ProjectTransactionSource `json:"sources"`
	Status           models.ChainTransactionState      `json:"status"`
	Inclusion        *transactionInclusionResponse     `json:"inclusion"`
	Confirmations    transactionConfirmationResponse   `json:"confirmations"`
	Fee              *ledger.ExactAmount               `json:"fee"`
	RawFee           *string                           `json:"raw_fee"`
	SenderAddress    *string                           `json:"sender_address"`
	RecipientAddress *string                           `json:"recipient_address"`
	ConfirmedAt      *time.Time                        `json:"confirmed_at"`
	RevertedAt       *time.Time                        `json:"reverted_at"`
	CreatedAt        time.Time                         `json:"created_at"`
	UpdatedAt        time.Time                         `json:"updated_at"`
}

type withdrawalDestinationResponse struct {
	Address string  `json:"address"`
	Type    string  `json:"type"`
	Tag     *int64  `json:"tag"`
	Memo    *string `json:"memo"`
}

type withdrawalResponse struct {
	ID                 uuid.UUID                       `json:"id"`
	NetworkID          uuid.UUID                       `json:"network_id"`
	AssetID            uuid.UUID                       `json:"asset_id"`
	Source             string                          `json:"source"`
	Amount             ledger.ExactAmount              `json:"amount"`
	Destination        withdrawalDestinationResponse   `json:"destination"`
	FeePolicy          string                          `json:"fee_policy"`
	ExternalID         *string                         `json:"external_id"`
	Status             string                          `json:"status"`
	LastSettledStatus  models.WithdrawalStatus         `json:"last_settled_status"`
	WaitingReason      *models.WithdrawalWaitingReason `json:"waiting_reason"`
	ChainTransactionID *uuid.UUID                      `json:"chain_transaction_id"`
	TxHash             *string                         `json:"tx_hash"`
	Transaction        *transactionResponse            `json:"transaction"`
	Failure            *asyncFailureResponse           `json:"failure"`
	CreatedAt          time.Time                       `json:"created_at"`
	UpdatedAt          time.Time                       `json:"updated_at"`
	CompletedAt        *time.Time                      `json:"completed_at"`
}

type createWalletRequest struct {
	// A code or an id; the handler stores and hashes the id it resolves to.
	Network     string      `json:"network"`
	ExternalID  string      `json:"external_id"`
	AddressType string      `json:"address_type,omitempty"`
	AssetIDs    []uuid.UUID `json:"asset_ids,omitempty"`
}

type withdrawalDestinationRequest struct {
	Address string  `json:"address"`
	Type    string  `json:"type,omitempty"`
	Tag     *int64  `json:"tag"`
	Memo    *string `json:"memo"`
}

type createWithdrawalRequest struct {
	Source      string                       `json:"source"`
	AssetID     uuid.UUID                    `json:"asset_id"`
	Amount      string                       `json:"amount"`
	Destination withdrawalDestinationRequest `json:"destination"`
	FeePolicy   string                       `json:"fee_policy"`
	// omitempty: a request without one hashes as it did before the field existed, so its key still replays.
	ExternalID *string `json:"external_id,omitempty"`
}

func toNetworkResponse(record repositories.ExternalNetworkRecord) networkResponse {
	explorer := record.ExplorerURL
	if explorer != nil {
		// The stored template's placeholder, spelled as the API names a transaction's hash.
		template := strings.ReplaceAll(*explorer, "{{tx_id}}", "{tx_hash}")
		explorer = &template
	}
	return networkResponse{
		ID:            record.ID,
		Code:          record.Code,
		Family:        record.Family,
		Name:          record.Name,
		NativeSymbol:  record.NativeSymbol,
		Testnet:       record.Testnet,
		ExplorerTxURL: explorer,
		Confirmations: networkConfirmationsResponse{Required: record.RequiredConfirmations},
	}
}

func toAssetResponse(record repositories.ExternalAssetRecord) assetResponse {
	identity := record.Identity
	if record.Standard == models.AssetStandardNative {
		// A native asset has no identity on chain beyond its network.
		identity = nil
	}
	return assetResponse{
		ID:              record.ID,
		Code:            record.Code,
		Network:         record.Network,
		NetworkID:       record.NetworkID,
		Standard:        string(record.Standard),
		Decimals:        record.Decimals,
		OnchainIdentity: identity,
		Name:            record.Name,
		Symbol:          record.Symbol,
		LogoURL:         record.LogoURL,
		Capabilities: assetCapabilitiesResponse{
			Deposit:  record.DepositEnabled,
			Withdraw: record.WithdrawEnabled,
		},
	}
}

func toWalletResponse(record repositories.DepositWalletRecord) walletResponse {
	assetIDs := append([]uuid.UUID(nil), record.AssetIDs...)
	if assetIDs == nil {
		assetIDs = make([]uuid.UUID, 0)
	}
	addressType := record.RequestedAddressType
	if record.ActualAddressType != nil {
		addressType = *record.ActualAddressType
	}
	return walletResponse{
		ID:          record.ID,
		ExternalID:  record.ExternalID,
		NetworkID:   record.NetworkID,
		Address:     record.Address,
		AddressType: addressType,
		RoutingTag:  record.RoutingTag,
		Status:      record.Status,
		HistorySync: walletHistorySyncResponse{
			Status:      record.HistorySyncStatus,
			CompletedAt: record.HistorySyncCompletedAt,
			Failure:     toFailureResponse(record.HistorySyncFailure),
		},
		AssetIDs:  assetIDs,
		Failure:   walletFailure(record),
		CreatedAt: record.CreatedAt,
		UpdatedAt: record.UpdatedAt,
	}
}

func toProjectBalanceResponse(record repositories.ExternalProjectBalanceRecord) projectBalanceResponse {
	return projectBalanceResponse{
		NetworkID: record.NetworkID,
		AssetID:   record.ChainAssetID,
		Confirmed: record.Confirmed,
		Held:      record.Held,
		Available: record.Available,
		Spendable: record.Spendable,
	}
}

func toTransactionResponse(record repositories.ExternalTransactionRecord) transactionResponse {
	var inclusion *transactionInclusionResponse
	if record.InclusionPosition != nil || record.InclusionBlockHash != nil {
		inclusion = &transactionInclusionResponse{
			Position: record.InclusionPosition,
			Hash:     record.InclusionBlockHash,
		}
	}
	sources := append([]models.ProjectTransactionSource{}, record.Sources...)
	wallets := make([]transactionWalletResponse, 0, len(record.Wallets))
	for _, wallet := range record.Wallets {
		wallets = append(wallets, transactionWalletResponse{
			WalletID:   wallet.WalletID,
			ExternalID: wallet.ExternalID,
			Amounts:    toTransactionAmountResponses(wallet.Amounts),
		})
	}
	return transactionResponse{
		ID:        record.ID,
		NetworkID: record.NetworkID,
		TxHash:    record.TxHash,
		Amounts:   toTransactionAmountResponses(record.Amounts),
		Wallets:   wallets,
		Sources:   sources,
		Status:    record.State,
		Inclusion: inclusion,
		Confirmations: transactionConfirmationResponse{
			Current:           record.CurrentConfirmationCount,
			Required:          record.RequiredConfirmationCount,
			Remaining:         record.RemainingConfirmationCount,
			ProgressPercent:   record.ProgressPercent,
			InclusionPosition: record.InclusionPosition,
			ProcessedPosition: record.ProcessedPosition,
			RequiredPosition:  record.RequiredPosition,
			PolicyID:          record.EffectivePolicyID,
			PolicyVersion:     record.EffectivePolicyVersion,
			CalculatedAt:      record.ConfirmationCalculatedAt,
			ScannerStale:      record.ScannerStale,
			ScannerLag:        record.ScannerLag,
		},
		Fee:              record.Fee,
		RawFee:           record.RawFee,
		SenderAddress:    record.SenderAddress,
		RecipientAddress: record.RecipientAddress,
		ConfirmedAt:      record.ConfirmedAt,
		RevertedAt:       record.RevertedAt,
		CreatedAt:        record.CreatedAt,
		UpdatedAt:        record.UpdatedAt,
	}
}

func toTransactionAmountResponses(records []repositories.ExternalTransactionAmountRecord) []transactionAmountResponse {
	amounts := make([]transactionAmountResponse, 0, len(records))
	for _, amount := range records {
		amounts = append(amounts, transactionAmountResponse{AssetID: amount.ChainAssetID, Amount: amount.Amount})
	}
	return amounts
}

func toWithdrawalResponse(record repositories.WithdrawalRecord) withdrawalResponse {
	effectiveStatus := record.EffectiveStatus
	if effectiveStatus == "" {
		effectiveStatus = string(record.Status)
	}
	lastSettledStatus := record.LastSettledStatus
	if lastSettledStatus == "" {
		lastSettledStatus = record.Status
	}
	response := withdrawalResponse{
		ID:        record.ID,
		NetworkID: record.NetworkID,
		AssetID:   record.AssetID,
		Source:    record.Source,
		Amount:    record.Amount,
		Destination: withdrawalDestinationResponse{
			Address: record.DestinationAddress,
			Type:    record.DestinationType,
			Tag:     record.DestinationTag,
			Memo:    record.DestinationMemo,
		},
		FeePolicy:          record.FeePolicy,
		ExternalID:         record.ExternalID,
		Status:             effectiveStatus,
		LastSettledStatus:  lastSettledStatus,
		WaitingReason:      record.WaitingReason,
		ChainTransactionID: record.ChainTransactionID,
		TxHash:             record.TxHash,
		Failure:            withdrawalFailure(record),
		CreatedAt:          record.CreatedAt,
		UpdatedAt:          record.UpdatedAt,
		CompletedAt:        record.CompletedAt,
	}
	if record.Transaction != nil {
		transaction := toTransactionResponse(*record.Transaction)
		response.Transaction = &transaction
	}
	return response
}

func walletFailure(record repositories.DepositWalletRecord) *asyncFailureResponse {
	if failure := toFailureResponse(record.Failure); failure != nil {
		return failure
	}
	if record.Status != models.DepositWalletStatusFailed {
		return nil
	}
	return &asyncFailureResponse{
		Code:      "wallet_allocation_failed",
		Message:   "wallet allocation failed",
		Retryable: false,
	}
}

func withdrawalFailure(record repositories.WithdrawalRecord) *asyncFailureResponse {
	if failure := toFailureResponse(record.Failure); failure != nil {
		return failure
	}
	if record.Status != models.WithdrawalStatusFailed {
		return nil
	}
	return &asyncFailureResponse{
		Code:      "withdrawal_failed",
		Message:   "withdrawal failed",
		Retryable: false,
	}
}

func toFailureResponse(failure *repositories.ExternalFailure) *asyncFailureResponse {
	if failure == nil {
		return nil
	}
	return &asyncFailureResponse{
		Code:      failure.Code,
		Message:   failure.Message,
		Retryable: failure.Retryable,
	}
}
