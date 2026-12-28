package publicapi

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"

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
	AddressType   string                       `json:"address_type"`
}

type assetCapabilitiesResponse struct {
	Deposit bool `json:"deposit"`
	Payout  bool `json:"payout"`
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

type payoutFailureResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// The same members, in the same order, as the body createWallet stores for a replay.
type walletResponse struct {
	ID         uuid.UUID `json:"id"`
	ExternalID string    `json:"external_id"`
	NetworkID  uuid.UUID `json:"network_id"`
	Network    string    `json:"network"`
	Address    string    `json:"address"`
	Assets     []string  `json:"assets"`
	CreatedAt  time.Time `json:"created_at"`
}

// Ledger-wide: there is no per-wallet balance; reconcile a wallet via /transactions?wallet_id=.
type ledgerBalanceResponse struct {
	NetworkID uuid.UUID          `json:"network_id"`
	Network   string             `json:"network"`
	AssetID   uuid.UUID          `json:"asset_id"`
	Asset     string             `json:"asset"`
	Confirmed ledger.ExactAmount `json:"confirmed"`
	Held      ledger.ExactAmount `json:"held"`
	Available ledger.ExactAmount `json:"available"`
	Spendable bool               `json:"spendable"`
}

type balancesResponse struct {
	Data []ledgerBalanceResponse `json:"data"`
}

type transactionConfirmationResponse struct {
	Current  *int64 `json:"current"`
	Required *int64 `json:"required"`
}

// One row per asset; the amount is signed, positive credits the ledger.
type transactionAmountResponse struct {
	AssetID uuid.UUID           `json:"asset_id"`
	Asset   string              `json:"asset"`
	Amount  ledger.ExactAmount  `json:"amount"`
	USDRate *ledger.ExactAmount `json:"usd_rate"`
}

// What one customer address received in one asset; HeldPayment is nil for a payment that never waited.
type transactionCreditResponse struct {
	WalletID    uuid.UUID            `json:"wallet_id"`
	ExternalID  string               `json:"external_id"`
	AssetID     uuid.UUID            `json:"asset_id"`
	Asset       string               `json:"asset"`
	Amount      ledger.ExactAmount   `json:"amount"`
	USDRate     *ledger.ExactAmount  `json:"usd_rate"`
	HeldPayment *heldPaymentResponse `json:"held_payment"`
}

type transactionResponse struct {
	ID            uuid.UUID                       `json:"id"`
	NetworkID     uuid.UUID                       `json:"network_id"`
	Network       string                          `json:"network"`
	TxHash        string                          `json:"tx_hash"`
	Amounts       []transactionAmountResponse     `json:"amounts"`
	Credits       []transactionCreditResponse     `json:"credits"`
	Types         []string                        `json:"types"`
	Status        string                          `json:"status"`
	BlockNumber   *int64                          `json:"block_number"`
	BlockHash     *string                         `json:"block_hash"`
	Confirmations transactionConfirmationResponse `json:"confirmations"`
	Fee           *ledger.ExactAmount             `json:"fee"`
	SenderAddress *string                         `json:"sender_address"`
	ConfirmedAt   *time.Time                      `json:"confirmed_at"`
	RevertedAt    *time.Time                      `json:"reverted_at"`
	CreatedAt     time.Time                       `json:"created_at"`
	UpdatedAt     time.Time                       `json:"updated_at"`
}

type withdrawalDestinationResponse struct {
	Address string `json:"address"`
	Tag     *int64 `json:"tag"`
}

type withdrawalResponse struct {
	ID            uuid.UUID                       `json:"id"`
	NetworkID     uuid.UUID                       `json:"network_id"`
	Network       string                          `json:"network"`
	AssetID       uuid.UUID                       `json:"asset_id"`
	Asset         string                          `json:"asset"`
	Amount        ledger.ExactAmount              `json:"amount"`
	Destination   withdrawalDestinationResponse   `json:"destination"`
	FeePolicy     *string                         `json:"fee_policy"`
	ExternalID    *string                         `json:"external_id"`
	Status        string                          `json:"status"`
	WaitingReason *models.WithdrawalWaitingReason `json:"waiting_reason"`
	TxHash        *string                         `json:"tx_hash"`
	Transaction   *transactionResponse            `json:"transaction"`
	Failure       *payoutFailureResponse          `json:"failure"`
	CreatedAt     time.Time                       `json:"created_at"`
	UpdatedAt     time.Time                       `json:"updated_at"`
	CompletedAt   *time.Time                      `json:"completed_at"`

	ApprovalReason *string `json:"approval_reason"`
}

type createWalletRequest struct {
	// A code or an id; the handler stores and hashes the id it resolves to.
	Network    string `json:"network"`
	ExternalID string `json:"external_id"`
}

type withdrawalDestinationRequest struct {
	Address string `json:"address"`
	Tag     *int64 `json:"tag"`
}

// network and asset are codes or ids; the handler hashes the ids they resolve to, and the default fee_policy.
type createWithdrawalRequest struct {
	Network     string                       `json:"network,omitempty"`
	Asset       string                       `json:"asset"`
	Amount      string                       `json:"amount"`
	Destination withdrawalDestinationRequest `json:"destination"`
	FeePolicy   string                       `json:"fee_policy,omitempty"`
	ExternalID  string                       `json:"external_id"`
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
		AddressType:   record.AddressType,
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
			Deposit: record.DepositEnabled,
			Payout:  record.WithdrawEnabled,
		},
	}
}

func toWalletResponse(record repositories.DepositWalletRecord) walletResponse {
	assets := append([]string(nil), record.Assets...)
	if assets == nil {
		assets = make([]string, 0)
	}
	return walletResponse{
		ID:         record.ID,
		ExternalID: record.ExternalID,
		NetworkID:  record.NetworkID,
		Network:    record.Network,
		Address:    record.Address,
		Assets:     assets,
		CreatedAt:  record.CreatedAt,
	}
}

func toLedgerBalanceResponse(record repositories.ExternalLedgerBalanceRecord) ledgerBalanceResponse {
	return ledgerBalanceResponse{
		NetworkID: record.NetworkID,
		Network:   record.Network,
		AssetID:   record.ChainAssetID,
		Asset:     record.Asset,
		Confirmed: record.Confirmed,
		Held:      record.Held,
		Available: record.Available,
		Spendable: record.Spendable,
	}
}

func toTransactionResponse(record repositories.ExternalTransactionRecord) transactionResponse {
	amounts := make([]transactionAmountResponse, 0, len(record.Amounts))
	for _, amount := range record.Amounts {
		amounts = append(amounts, transactionAmountResponse{
			AssetID: amount.ChainAssetID, Asset: amount.Asset, Amount: amount.Amount, USDRate: amount.USDRate,
		})
	}
	credits := make([]transactionCreditResponse, 0, len(record.Credits))
	for _, credit := range record.Credits {
		response := transactionCreditResponse{
			WalletID: credit.WalletID, ExternalID: credit.ExternalID, AssetID: credit.ChainAssetID, Asset: credit.Asset,
			Amount: credit.Amount, USDRate: credit.USDRate,
		}
		if credit.HeldPayment != nil {
			response.HeldPayment = new(toHeldPaymentResponse(*credit.HeldPayment))
		}
		credits = append(credits, response)
	}
	return transactionResponse{
		ID:            record.ID,
		NetworkID:     record.NetworkID,
		Network:       record.Network,
		TxHash:        record.TxHash,
		Amounts:       amounts,
		Credits:       credits,
		Types:         append([]string{}, record.Types...),
		Status:        repositories.TransactionStatus(record.State),
		BlockNumber:   record.InclusionPosition,
		BlockHash:     record.InclusionBlockHash,
		Confirmations: transactionConfirmationResponse{Current: record.CurrentConfirmationCount, Required: record.RequiredConfirmationCount},
		Fee:           record.Fee,
		SenderAddress: record.SenderAddress,
		ConfirmedAt:   record.ConfirmedAt,
		RevertedAt:    record.RevertedAt,
		CreatedAt:     record.CreatedAt,
		UpdatedAt:     record.UpdatedAt,
	}
}

func toWithdrawalResponse(record repositories.WithdrawalRecord) withdrawalResponse {
	response := withdrawalResponse{
		ID:        record.ID,
		NetworkID: record.NetworkID,
		Network:   record.Network,
		AssetID:   record.AssetID,
		Asset:     record.Asset,
		Amount:    record.Amount,
		Destination: withdrawalDestinationResponse{
			Address: record.DestinationAddress,
			Tag:     record.DestinationTag,
		},
		FeePolicy:     record.ShownFeePolicy(),
		ExternalID:    record.ExternalID,
		Status:        string(record.Status),
		WaitingReason: record.WaitingReason,
		TxHash:        record.TxHash,
		Failure:       withdrawalFailure(record),
		CreatedAt:     record.CreatedAt,
		UpdatedAt:     record.UpdatedAt,
		CompletedAt:   record.CompletedAt,

		ApprovalReason: record.ApprovalReason,
	}
	if record.Transaction != nil {
		transaction := toTransactionResponse(*record.Transaction)
		response.Transaction = &transaction
	}
	return response
}

func withdrawalFailure(record repositories.WithdrawalRecord) *payoutFailureResponse {
	if failure := record.Failure; failure != nil {
		return &payoutFailureResponse{Code: failure.Code, Message: failure.Message}
	}
	if record.Status != models.WithdrawalStatusFailed {
		return nil
	}
	return &payoutFailureResponse{Code: "payout_failed", Message: "payout failed"}
}
