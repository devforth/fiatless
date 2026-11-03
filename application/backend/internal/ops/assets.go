package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/assets"
	evmassets "fiatless/internal/chainsync/evm/runtimeassets"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/runtimeassets"
	solanaassets "fiatless/internal/chainsync/solana/runtimeassets"
	tronassets "fiatless/internal/chainsync/tron/runtimeassets"
	xrplassets "fiatless/internal/chainsync/xrpl/runtimeassets"
	"fiatless/internal/constants"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/tokenmeta"
)

var ErrAssetNotAdmitted = errors.New("asset has not been admitted on this network")

var ErrAssetAlreadyActive = errors.New("asset is already active")

var ErrAssetNotPending = errors.New("only a pending asset may be activated")

var ErrUnknownCoin = errors.New("no ledger coin matches")

var ErrCheckpointUnusable = errors.New("network has no usable canonical checkpoint to verify against")

var ErrContractUnreadable = errors.New("the token contract could not be read, so nothing was listed")

var ErrDecimalsMismatch = errors.New("decimals do not match the token contract, so nothing was listed")

type AdmitAssetRequest struct {
	BlockchainID uuid.UUID
	Standard     models.AssetStandard
	// Contract address, Solana mint, or the XRPL currency code.
	Contract     string
	TokenProgram string
	// Half of an XRPL asset's identity: two issuers' "USD" are different money.
	Issuer string
	// Must be omitted for an XRPL issued currency, which has no fixed scale.
	Decimals int
	// Reads the contract: a contract token is admitted only with the decimals the chain reports.
	Describer tokenmeta.Describer
	Coin      string
	Operator  string
	Reason    string
}

type ApproveXRPLIssuerRequest struct {
	BlockchainID uuid.UUID
	// Exact classic address; case-significant, never folded.
	Issuer string
	// Stated, not observed: it decides whether an unauthorized trust line is normal or a refusal.
	RequiresAuthorization bool
	Operator              string
	Reason                string
}

// Required before any issued currency is admitted (the chain_assets trigger checks it); the row is immutable.
func ApproveXRPLIssuer(
	ctx context.Context, db *gorm.DB, request ApproveXRPLIssuerRequest,
) error {
	if db == nil || ctx == nil {
		return errors.New("approve XRPL issuer requires a database and context")
	}
	if request.BlockchainID == uuid.Nil {
		return errors.New("approve XRPL issuer requires a blockchain id")
	}
	if strings.TrimSpace(request.Operator) == "" || strings.TrimSpace(request.Reason) == "" {
		return errors.New("approve XRPL issuer requires both an operator and a reason")
	}
	request.Operator, request.Reason = strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if refusal := auditTextRefusal(request.Operator, request.Reason, 200); refusal != "" {
		return errors.New("approve XRPL issuer: " + refusal)
	}
	probe, err := assets.NewXRPLIssued("USD", request.Issuer)
	if err != nil {
		return fmt.Errorf("approve XRPL issuer: %w", err)
	}
	var identity struct {
		Issuer string `json:"issuer"`
	}
	if err := json.Unmarshal(probe.IdentityJSON(), &identity); err != nil {
		return fmt.Errorf("approve XRPL issuer: %w", err)
	}

	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing struct {
			RequiresAuthorization *bool `gorm:"column:requires_authorization"`
		}
		if err := tx.Raw(`
			SELECT requires_authorization FROM xrpl_supported_issuers
			 WHERE blockchain_id = ? AND issuer_address = ?
		`, request.BlockchainID, identity.Issuer).Scan(&existing).Error; err != nil {
			return fmt.Errorf("read the XRPL issuer policy: %w", err)
		}
		if existing.RequiresAuthorization != nil {
			if *existing.RequiresAuthorization != request.RequiresAuthorization {
				return fmt.Errorf(
					"XRPL issuer %s is already approved with requires_authorization=%t; "+
						"the approval is immutable, withdraw it before approving again",
					identity.Issuer, *existing.RequiresAuthorization)
			}
			return nil
		}
		if err := tx.Exec(`
			INSERT INTO xrpl_supported_issuers (
				blockchain_id, issuer_address, requires_authorization, approved_by, reason
			) VALUES (?, ?, ?, ?, ?)
		`, request.BlockchainID, identity.Issuer, request.RequiresAuthorization,
			request.Operator, request.Reason).Error; err != nil {
			return fmt.Errorf("approve the XRPL issuer: %w", err)
		}
		_, err := recordAuditTx(tx, auditEntry{
			Operator:   request.Operator,
			Action:     "chain_asset.xrpl_issuer.approve",
			TargetType: "blockchain",
			TargetID:   request.BlockchainID.String(),
			After: map[string]any{
				"issuer":                 identity.Issuer,
				"requires_authorization": request.RequiresAuthorization,
			},
			Metadata: map[string]any{"reason": request.Reason},
		})
		return err
	})
}

// Publishes a revision with the asset inert: decodable, but nothing may move it yet.
func AdmitAsset(ctx context.Context, db *gorm.DB, request AdmitAssetRequest) (provisioning.AdmissionResult, error) {
	var empty provisioning.AdmissionResult
	if db == nil || ctx == nil {
		return empty, errors.New("admit asset requires a database and context")
	}
	if request.BlockchainID == uuid.Nil {
		return empty, errors.New("admit asset requires a blockchain id")
	}
	if strings.TrimSpace(request.Operator) == "" || strings.TrimSpace(request.Reason) == "" {
		return empty, errors.New("admit asset requires both an operator and a reason")
	}
	request.Operator, request.Reason = strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if refusal := auditTextRefusal(request.Operator, request.Reason, 200); refusal != "" {
		return empty, errors.New("admit asset: " + refusal)
	}
	asset, binding, err := canonicalAssetFor(request)
	if err != nil {
		return empty, err
	}
	if err := confirmDecimals(ctx, request); err != nil {
		return empty, err
	}
	coin, err := resolveCoin(ctx, db, request.Coin)
	if err != nil {
		return empty, err
	}

	// The standard decides the amount model, never the caller: a wrong immutable revision cannot be corrected.
	amountModel, decimals := ledger.AmountModelAtomicInteger, request.Decimals
	if request.Standard == models.AssetStandardXRPLIssued {
		amountModel, decimals = ledger.AmountModelXRPLDecimal, 0
	}
	result, err := provisioning.AdmitCanonicalAsset(ctx, db, provisioning.AdmitAsset{
		BlockchainID: request.BlockchainID,
		Asset:        asset,
		AmountModel:  amountModel,
		Decimals:     decimals,
		CoinID:       coin.ID,
		Owner:        request.Operator,
	}, binding)
	if err != nil {
		return empty, err
	}

	// Outside the admission transaction: other replicas may already have adopted the revision.
	if err := recordAudit(ctx, db, auditEntry{
		Operator:   request.Operator,
		Action:     "chain_asset.admit",
		TargetType: "chain_asset",
		TargetID:   result.ChainAssetID.String(),
		After: map[string]any{
			"revision": result.Revision, "asset_count": result.AssetCount,
			"already_admitted": result.AlreadyAdmitted,
		},
		Metadata: map[string]any{
			"reason": request.Reason, "blockchain_id": request.BlockchainID.String(),
			"standard": string(request.Standard), "identity": asset.Key().String(),
		},
	}); err != nil {
		return result, fmt.Errorf("asset admitted as revision %d but audit failed: %w", result.Revision, err)
	}
	// After the audit, so a failure never costs the record; also runs when already admitted, to repair a missing row.
	if err := ensureLegacyToken(ctx, db, request, asset, coin); err != nil {
		return result, fmt.Errorf(
			"asset admitted as revision %d but the legacy token row failed: %w", result.Revision, err)
	}
	return result, nil
}

// The console reads the legacy tokens table: mirror the seeder's row, insert-only and keyed the same way.
func ensureLegacyToken(
	ctx context.Context, db *gorm.DB, request AdmitAssetRequest,
	asset assets.CanonicalAsset, coin models.Coin,
) error {
	tokenType, err := legacyTokenType(ctx, db, request)
	if err != nil || tokenType == "" {
		return err
	}
	// The normalised identity, not the operator's spelling: lowercase hex on EVM, exact Base58 on Tron.
	var identity struct {
		ContractAddress string `json:"contract_address"`
	}
	if err := json.Unmarshal(asset.IdentityJSON(), &identity); err != nil {
		return err
	}
	contract := identity.ContractAddress
	tokens := repositories.NewSQLTokenRepository(db)
	existing, err := tokens.GetTokenByBlockchainAndContractAddress(ctx, request.BlockchainID, &contract)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if existing != nil {
		return nil
	}
	return tokens.AddToken(ctx, &models.Token{
		ID:              constants.DeriveTokenID(request.BlockchainID, contract),
		CoinID:          coin.ID,
		ContractAddress: &contract,
		Type:            tokenType,
		Name:            coin.Name,
		Symbol:          coin.Symbol,
		Decimals:        request.Decimals,
		BlockchainID:    request.BlockchainID,
		LogoURL:         coin.LogoURL,
	})
}

// SPL and XRPL issued assets have no legacy type: "" means no legacy row.
func legacyTokenType(ctx context.Context, db *gorm.DB, request AdmitAssetRequest) (models.TokenType, error) {
	switch request.Standard {
	case models.AssetStandardTronTRC20:
		return models.TokenTypeTRC20, nil
	case models.AssetStandardEVMERC20:
		// The seed files BSC deployments as BEP-20 under chain code "bsc"; every other EVM chain is ERC-20.
		var code string
		if err := db.WithContext(ctx).Raw(`
			SELECT ch.code FROM chains ch JOIN blockchains b ON b.chain_id = ch.id WHERE b.id = ?
		`, request.BlockchainID).Scan(&code).Error; err != nil {
			return "", fmt.Errorf("resolve chain code: %w", err)
		}
		if strings.EqualFold(code, "bsc") {
			return models.TokenTypeBEP20, nil
		}
		return models.TokenTypeERC20, nil
	default:
		return "", nil
	}
}

type EnableAssetRequest struct {
	BlockchainID       uuid.UUID
	ChainAssetID       uuid.UUID
	Deposit            bool
	Withdraw           bool
	Operator           string
	Reason             string
	VerificationSource string
}

type EnableAssetResult struct {
	ChainAssetID     uuid.UUID
	VerifiedPosition int64
	VerifiedHash     string
	AuditEventID     uuid.UUID
}

func EnableAsset(ctx context.Context, db *gorm.DB, request EnableAssetRequest) (EnableAssetResult, error) {
	var result EnableAssetResult
	if db == nil || ctx == nil {
		return result, errors.New("enable asset requires a database and context")
	}
	if request.ChainAssetID == uuid.Nil || request.BlockchainID == uuid.Nil {
		return result, errors.New("enable asset requires a blockchain id and a chain asset id")
	}
	if strings.TrimSpace(request.Operator) == "" || strings.TrimSpace(request.Reason) == "" ||
		strings.TrimSpace(request.VerificationSource) == "" {
		return result, errors.New("enable asset requires an operator, a reason and a verification source")
	}
	request.Operator, request.Reason = strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	request.VerificationSource = strings.TrimSpace(request.VerificationSource)
	if refusal := auditTextRefusal(request.Operator, request.Reason, 200); refusal != "" {
		return result, errors.New("enable asset: " + refusal)
	}
	if !printableText(request.VerificationSource) {
		return result, errors.New("enable asset: the verification source must be 1 to 200 printable characters")
	}
	if !request.Deposit && !request.Withdraw {
		return result, errors.New("enable asset requires at least one capability")
	}

	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current struct {
			State           string  `gorm:"column:state"`
			ReasonCode      *string `gorm:"column:reason_code"`
			DepositEnabled  bool    `gorm:"column:deposit_enabled"`
			WithdrawEnabled bool    `gorm:"column:withdraw_enabled"`
		}
		found := tx.Raw(`
			SELECT state, reason_code, deposit_enabled, withdraw_enabled
			  FROM chain_asset_states
			 WHERE chain_asset_id = ? AND blockchain_id = ?
			   FOR UPDATE
		`, request.ChainAssetID, request.BlockchainID).Scan(&current)
		if found.Error != nil {
			return fmt.Errorf("load asset state: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("%w: %s", ErrAssetNotAdmitted, request.ChainAssetID)
		}
		if current.State == string(models.ChainAssetStateActive) {
			return fmt.Errorf("%w: %s (deposit_enabled=%t, withdraw_enabled=%t)", ErrAssetAlreadyActive,
				request.ChainAssetID, current.DepositEnabled, current.WithdrawEnabled)
		}
		if current.State != string(models.ChainAssetStatePendingValidation) &&
			current.State != "pending_backfill" {
			return fmt.Errorf(
				"asset %s is %s; %w (no command returns a quarantined or rejected asset to pending)",
				request.ChainAssetID, current.State, ErrAssetNotPending)
		}

		position, hash, err := verificationPoint(tx, request.BlockchainID)
		if err != nil {
			return err
		}

		verification, err := json.Marshal(map[string]any{
			"source":   request.VerificationSource,
			"actor":    request.Operator,
			"reason":   request.Reason,
			"approved": "operator",
		})
		if err != nil {
			return err
		}

		updated := tx.Exec(`
			UPDATE chain_asset_states
			   SET state = 'active', reason_code = NULL,
			       deposit_enabled = ?, withdraw_enabled = ?,
			       verified_position = ?, verified_block_hash = ?,
			       verification = ?::jsonb, updated_at = clock_timestamp()
			 WHERE chain_asset_id = ? AND blockchain_id = ? AND state <> 'active'
		`, request.Deposit, request.Withdraw,
			position, nullableString(hash), string(verification),
			request.ChainAssetID, request.BlockchainID)
		if updated.Error != nil {
			return fmt.Errorf("activate asset: %w", updated.Error)
		}
		if updated.RowsAffected != 1 {
			return fmt.Errorf("%w: %s", ErrAssetAlreadyActive, request.ChainAssetID)
		}

		auditID, err := recordAuditTx(tx, auditEntry{
			Operator:   request.Operator,
			Action:     "chain_asset.enable",
			TargetType: "chain_asset",
			TargetID:   request.ChainAssetID.String(),
			Before:     map[string]any{"state": current.State, "reason_code": current.ReasonCode},
			After: map[string]any{
				"state": "active", "deposit_enabled": request.Deposit,
				"withdraw_enabled": request.Withdraw, "verified_position": position,
			},
			Metadata: map[string]any{
				"reason": request.Reason, "verification_source": request.VerificationSource,
				"blockchain_id": request.BlockchainID.String(),
			},
		})
		if err != nil {
			return err
		}
		result = EnableAssetResult{
			ChainAssetID: request.ChainAssetID, VerifiedPosition: position,
			VerifiedHash: hash, AuditEventID: auditID,
		}
		return nil
	})
	if err != nil {
		return EnableAssetResult{}, err
	}
	return result, nil
}

var ErrAssetNotActive = errors.New("asset is not active")

type EnableCapabilityRequest struct {
	ChainAssetID uuid.UUID
	Operator     string
	Reason       string
}

type EnableCapabilityResult struct {
	ChainAssetID uuid.UUID
	BlockchainID uuid.UUID
	// False when the capability was already on: nothing was written.
	Enabled      bool
	AuditEventID uuid.UUID
}

// Turns deposits on for an active asset whose deposits are off; enable-asset grants them only on activation.
func EnableAssetDeposit(
	ctx context.Context, db *gorm.DB, request EnableCapabilityRequest,
) (EnableCapabilityResult, error) {
	return enableCapability(ctx, db, request, "deposit")
}

// Turns payouts on for an active asset whose payouts are off, as EnableAssetDeposit does deposits.
func EnableAssetWithdraw(
	ctx context.Context, db *gorm.DB, request EnableCapabilityRequest,
) (EnableCapabilityResult, error) {
	return enableCapability(ctx, db, request, "withdraw")
}

// capability is "deposit" or "withdraw" from this package, never input: it names the column.
func enableCapability(
	ctx context.Context, db *gorm.DB, request EnableCapabilityRequest, capability string,
) (EnableCapabilityResult, error) {
	column := capability + "_enabled"
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if db == nil || ctx == nil || request.ChainAssetID == uuid.Nil || operator == "" || reason == "" {
		return EnableCapabilityResult{}, fmt.Errorf(
			"enable asset %s requires a chain asset id, an operator and a reason", capability)
	}
	if err := terminalReason(reason); err != nil {
		return EnableCapabilityResult{}, fmt.Errorf("%w; nothing changed", err)
	}
	if _, err := terminalOperator(operator); err != nil {
		return EnableCapabilityResult{}, fmt.Errorf("%w; nothing changed", err)
	}
	result := EnableCapabilityResult{ChainAssetID: request.ChainAssetID}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current struct {
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			State        string    `gorm:"column:state"`
			Enabled      bool      `gorm:"column:enabled"`
		}
		found := tx.Raw(`
			SELECT blockchain_id, state, `+column+` AS enabled FROM chain_asset_states
			 WHERE chain_asset_id = ? FOR UPDATE`, request.ChainAssetID).Scan(&current)
		if found.Error != nil {
			return fmt.Errorf("load asset state: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("%w: %s", ErrAssetNotAdmitted, request.ChainAssetID)
		}
		result.BlockchainID = current.BlockchainID
		if current.State != string(models.ChainAssetStateActive) {
			return fmt.Errorf("%w: %s is %s", ErrAssetNotActive, request.ChainAssetID, current.State)
		}
		if current.Enabled {
			return nil
		}
		if err := tx.Exec(`
			UPDATE chain_asset_states SET `+column+` = TRUE, updated_at = clock_timestamp()
			 WHERE chain_asset_id = ?`, request.ChainAssetID).Error; err != nil {
			return fmt.Errorf("turn %s on: %w", column, err)
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: "chain_asset.enable_" + capability,
			TargetType: "chain_asset", TargetID: request.ChainAssetID.String(),
			Before:   map[string]any{column: false},
			After:    map[string]any{column: true},
			Metadata: map[string]any{"reason": reason, "blockchain_id": current.BlockchainID.String()},
		})
		if err != nil {
			return err
		}
		result.Enabled, result.AuditEventID = true, auditID
		return nil
	})
	if err != nil {
		return EnableCapabilityResult{}, err
	}
	return result, nil
}

// Nothing is verified against a chain nobody has read.
func verificationPoint(tx *gorm.DB, blockchainID uuid.UUID) (int64, string, error) {
	var checkpoint struct {
		NextPosition  int64   `gorm:"column:next_position"`
		LastBlockHash *string `gorm:"column:last_block_hash"`
		Halted        bool    `gorm:"column:halted"`
	}
	found := tx.Raw(`
		SELECT next_position, last_block_hash, (halted_at IS NOT NULL) AS halted
		  FROM chain_sync_checkpoints
		 WHERE blockchain_id = ?
		 ORDER BY next_position DESC
		 LIMIT 1
	`, blockchainID).Scan(&checkpoint)
	if found.Error != nil {
		return 0, "", fmt.Errorf("load canonical checkpoint: %w", found.Error)
	}
	if found.RowsAffected != 1 {
		return 0, "", fmt.Errorf("%w: no checkpoint for %s", ErrCheckpointUnusable, blockchainID)
	}
	if checkpoint.Halted {
		return 0, "", fmt.Errorf("%w: %s is halted", ErrCheckpointUnusable, blockchainID)
	}
	if checkpoint.NextPosition < 1 {
		return 0, "", fmt.Errorf("%w: %s has ingested nothing", ErrCheckpointUnusable, blockchainID)
	}
	return checkpoint.NextPosition - 1, derefString(checkpoint.LastBlockHash), nil
}

func canonicalAssetFor(request AdmitAssetRequest) (assets.CanonicalAsset, runtimeassets.TokenBinding, error) {
	var (
		empty   assets.CanonicalAsset
		binding runtimeassets.TokenBinding
	)
	switch request.Standard {
	case models.AssetStandardEVMERC20:
		asset, err := assets.NewEVMERC20(request.Contract)
		return asset, evmassets.Binding(), err
	case models.AssetStandardTronTRC20:
		asset, err := assets.NewTronTRC20(request.Contract)
		return asset, tronassets.Binding(), err
	case models.AssetStandardSolanaSPL:
		if strings.TrimSpace(request.TokenProgram) == "" {
			return empty, binding, errors.New("a Solana asset requires its token program id")
		}
		asset, err := assets.NewSolanaFungible(request.TokenProgram, request.Contract)
		if err != nil {
			return empty, binding, err
		}
		// A Token-2022 mint submitted as solana_spl would be published under a binding the loader cannot key.
		if asset.Standard().String() != string(models.AssetStandardSolanaSPL) {
			return empty, binding, fmt.Errorf(
				"token program %s produces %s, not solana_spl; Token-2022 admission is not supported yet",
				request.TokenProgram, asset.Standard())
		}
		return asset, solanaassets.Binding(), nil
	case models.AssetStandardXRPLIssued:
		if strings.TrimSpace(request.Issuer) == "" {
			return empty, binding, errors.New(
				"an XRPL issued currency requires its issuer: the currency code alone names no asset")
		}
		if request.Decimals != 0 {
			return empty, binding, errors.New(
				"an XRPL issued currency has no decimals: its value is an exact decimal with its own exponent")
		}
		asset, err := assets.NewXRPLIssued(request.Contract, request.Issuer)
		return asset, xrplassets.Binding(), err
	default:
		return empty, binding, fmt.Errorf(
			"unsupported asset standard %q: admit supports evm_erc20, tron_trc20, solana_spl and xrpl_issued",
			request.Standard)
	}
}

// Chain assets are immutable, so a typed decimals the contract disagrees with would be permanent.
func confirmDecimals(ctx context.Context, request AdmitAssetRequest) error {
	if request.Standard == models.AssetStandardXRPLIssued {
		return nil
	}
	if request.Describer == nil {
		return fmt.Errorf("%w: nothing in this process reads %s contracts on network %s; "+
			"configure that network's node and run it again", ErrContractUnreadable, request.Standard, request.BlockchainID)
	}
	described, err := request.Describer.Describe(ctx, request.Contract)
	if err != nil {
		return fmt.Errorf("%w: %w; check the contract address and the network's node, then run it again",
			ErrContractUnreadable, err)
	}
	if described.Decimals != request.Decimals {
		return fmt.Errorf("%w: the contract reports %d decimals, the request says %d; "+
			"the chain's answer is the truth, correct the request", ErrDecimalsMismatch, described.Decimals, request.Decimals)
	}
	return nil
}

func resolveCoin(ctx context.Context, db *gorm.DB, coin string) (models.Coin, error) {
	value := strings.TrimSpace(coin)
	if value == "" {
		return models.Coin{}, errors.New("admit asset requires the ledger coin it settles as")
	}
	var found models.Coin
	var result *gorm.DB
	if parsed, err := uuid.Parse(value); err == nil {
		result = db.WithContext(ctx).Raw(
			`SELECT id, name, symbol, logo_url FROM coins WHERE id = ?`, parsed).Scan(&found)
	} else {
		result = db.WithContext(ctx).Raw(
			`SELECT id, name, symbol, logo_url FROM coins WHERE lower(code) = lower(?)`, value).Scan(&found)
	}
	if result.Error != nil {
		return models.Coin{}, fmt.Errorf("resolve coin: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return models.Coin{}, fmt.Errorf("%w %q", ErrUnknownCoin, coin)
	}
	return found, nil
}

// The identity AdmitAsset would key, so the console can derive the id before admitting.
func AssetIdentity(standard models.AssetStandard, contract, tokenProgram string) (assets.CanonicalAsset, error) {
	asset, _, err := canonicalAssetFor(AdmitAssetRequest{
		Standard: standard, Contract: contract, TokenProgram: tokenProgram,
	})
	return asset, err
}

func nullableString(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}
