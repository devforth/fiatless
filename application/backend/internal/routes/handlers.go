package routes

import (
	"context"
	"net/http"

	"fiatless/internal/apperr"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// ToTokenResponse maps a token model to the wire response shape shared by every
// token endpoint (per-chain and cross-chain).
func ToTokenResponse(t models.Token) GetTokenResponse {
	return GetTokenResponse{
		ID:              t.ID,
		CoinID:          t.CoinID,
		ContractAddress: t.ContractAddress,
		Type:            t.Type,
		Name:            t.Name,
		Symbol:          t.Symbol,
		BlockchainID:    t.BlockchainID,
		LogoURL:         t.LogoURL,
		CreatedAt:       t.CreatedAt,
	}
}

// ToTokenResponses maps a slice of token models to the list response.
func ToTokenResponses(tokens []models.Token) GetTokensResponse {
	resp := GetTokensResponse{}
	for _, t := range tokens {
		resp.Tokens = append(resp.Tokens, ToTokenResponse(t))
	}
	return resp
}

// ListTokensForBlockchain is the shared body of every per-chain
// GET /{chain}/tokens handler: filter by blockchain (active-only unless
// includeInactive) and map to the response.
func ListTokensForBlockchain(ctx context.Context, repos *repositories.Repositories, blockchainID uuid.UUID, includeInactive bool) (GetTokensResponse, error) {
	filter := &models.Token{BlockchainID: blockchainID}
	var tokens []models.Token
	var err error
	if !includeInactive {
		tokens, err = repos.Token.GetActiveTokens(ctx, filter)
	} else {
		tokens, err = repos.Token.GetTokens(ctx, filter)
	}
	if err != nil {
		return GetTokensResponse{}, err
	}
	return ToTokenResponses(tokens), nil
}

// RespondMainWalletAddress writes the shared GET /{chain}/main-wallet/address
// response. The chain-specific main-wallet lookup stays in each handler.
func RespondMainWalletAddress(w http.ResponseWriter, address string) error {
	return utils.RespondWithJSON(w, http.StatusOK, GetMainWalletAddressResponse{Address: address})
}

// RespondValidateAddress is the shared body of POST /{chain}/validate-address:
// it runs the chain-specific parse func and returns the standard valid/invalid
// result. A nil parse error means the address is valid.
func RespondValidateAddress(w http.ResponseWriter, body *ValidateAddressRequestBody, parse func(string) error) error {
	if body == nil {
		return apperr.E(apperr.Invalid, "request body is required", nil)
	}
	if err := parse(body.Address); err != nil {
		return utils.RespondWithJSON(w, http.StatusOK, ValidateAddressResponse{Valid: false, Error: "invalid address"})
	}
	return utils.RespondWithJSON(w, http.StatusOK, ValidateAddressResponse{Valid: true})
}

// ValidateAmount rejects non-positive, over-precision, or absurdly large amounts
// before they reach money math. The exponent bounds keep every realistic amount
// while capping pathological input such as scientific-notation blowups
// ("1e100000") that decimal.NewFromString accepts but which explode on conversion
// to a big integer.
func ValidateAmount(amount decimal.Decimal) error {
	if amount.LessThanOrEqual(decimal.Zero) {
		return apperr.E(apperr.Invalid, "amount must be greater than 0", nil)
	}
	if amount.Exponent() < -18 || amount.Exponent() > 30 {
		return apperr.E(apperr.Invalid, "amount out of range", nil)
	}
	return nil
}
