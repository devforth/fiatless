package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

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
)

// ErrAssetNotAdmitted reports that no chain_asset_states row exists for the
// asset, i.e. admit-asset has not been run for it.
var ErrAssetNotAdmitted = errors.New("asset has not been admitted on this network")

// ErrAssetAlreadyActive reports an asset that is already carrying traffic.
var ErrAssetAlreadyActive = errors.New("asset is already active")

// ErrAssetNotPending reports an asset in a state activation cannot leave from:
// quarantined or rejected must be re-admitted, not enabled.
var ErrAssetNotPending = errors.New("only a pending asset may be activated")

// ErrUnknownCoin reports a ledger coin that matches no coins row, by code or
// by id.
var ErrUnknownCoin = errors.New("no ledger coin matches")

// ErrCheckpointUnusable reports that the network cannot supply a verification
// point: activation records the chain position it was approved at.
var ErrCheckpointUnusable = errors.New("network has no usable canonical checkpoint to verify against")

// AdmitAssetRequest describes one token to add to a network's allowlist.
type AdmitAssetRequest struct {
	BlockchainID uuid.UUID
	// Standard is evm_erc20, tron_trc20, solana_spl or xrpl_issued.
	Standard models.AssetStandard
	// Contract is the token's on-chain identity: the contract address, the
	// Solana mint, or the CURRENCY CODE of an XRPL issued currency.
	Contract string
	// TokenProgram is Solana's token program id. Ignored elsewhere.
	TokenProgram string
	// Issuer is the XRPL account that issues the currency; it is half of the
	// asset's identity, since two issuers' "USD" are different money.
	Issuer string
	// Decimals is the token's own scale. It must be omitted for an XRPL issued
	// currency, which has none.
	Decimals int
	// Coin is the ledger coin this asset settles as, by code or uuid.
	Coin     string
	Operator string
	Reason   string
}

// ApproveXRPLIssuerRequest names one XRPL account whose issued currencies this
// deployment is willing to hold.
type ApproveXRPLIssuerRequest struct {
	BlockchainID uuid.UUID
	// Issuer is the exact classic address. Case significant, never folded.
	Issuer string
	// RequiresAuthorization is whether the issuer sets RequireAuth. Stated rather
	// than observed because it decides whether an unset authorization flag on a
	// trust line is normal or a refusal; reading it wrong burns a fee for nothing.
	RequiresAuthorization bool
	Operator              string
	Reason                string
}

// ApproveXRPLIssuer records the policy the chain_assets INSERT trigger checks
// against xrpl_supported_issuers; without it every issued currency is refused.
// Approving is separate from admitting because it is a different decision.
// Idempotent by (blockchain, issuer); a different RequireAuth answer is
// refused rather than updated, because the row is immutable.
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
	// Validated through the same constructor that builds an admitted asset's
	// identity, so an address this accepts is one admission can key.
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

// AdmitAsset publishes a superseding allowlist revision containing the asset,
// leaving it inert: the runtime can decode it, nothing may move it yet.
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
	asset, binding, err := canonicalAssetFor(request)
	if err != nil {
		return empty, err
	}
	coin, err := resolveCoin(ctx, db, request.Coin)
	if err != nil {
		return empty, err
	}

	// The amount model follows the standard, never the caller: an XRPL issued
	// currency is a decimal with no fixed scale, and an immutable revision that
	// said otherwise could never be corrected.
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

	// Audit is written outside the admission transaction: the revision is
	// immutable once published, and a failure here must not roll back one other
	// replicas may already have adopted.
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
	// The legacy projection comes after the audit so a failure here never
	// costs the record of the admission. It also runs on the AlreadyAdmitted
	// path: that is how a re-run repairs a missing row.
	if err := ensureLegacyToken(ctx, db, request, asset, coin); err != nil {
		return result, fmt.Errorf(
			"asset admitted as revision %d but the legacy token row failed: %w", result.Revision, err)
	}
	return result, nil
}

// ensureLegacyToken mirrors the seeder's initTokens for an admitted asset.
// The console's Coin and Tokens pages and GET /api/v1/coins/{id}/tokens read
// the legacy tokens table, not chain_assets, so without this row a token
// admitted from the console is listed nowhere an operator looks. The row is
// keyed the way the seeder keys it (constants.DeriveTokenID over blockchain
// and contract), inserted only when absent and never updated.
// chain_assets.legacy_token_id and the manifest are left alone: both are
// immutable, and the loader only requires the two to agree, which they do
// while both are NULL.
func ensureLegacyToken(
	ctx context.Context, db *gorm.DB, request AdmitAssetRequest,
	asset assets.CanonicalAsset, coin models.Coin,
) error {
	tokenType, err := legacyTokenType(ctx, db, request)
	if err != nil || tokenType == "" {
		return err
	}
	// The normalised identity, not the operator's spelling: lowercase hex on
	// EVM, the exact Base58 on Tron.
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

// legacyTokenType maps an admission standard onto the tokens.type values the
// legacy readers switch on. An SPL mint and an XRPL issued currency have no
// legacy type (kernel.TokenType is TRC-20, TRC-10, NATIVE, ERC-20 and BEP-20),
// so they get no legacy row rather than an invented value: "" means skip.
func legacyTokenType(ctx context.Context, db *gorm.DB, request AdmitAssetRequest) (models.TokenType, error) {
	switch request.Standard {
	case models.AssetStandardTronTRC20:
		return models.TokenTypeTRC20, nil
	case models.AssetStandardEVMERC20:
		// The seed files a BSC deployment as BEP-20 under the chain code
		// "bsc"; every other EVM chain is ERC-20.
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

// EnableAssetRequest activates an admitted asset and grants capabilities.
type EnableAssetRequest struct {
	BlockchainID uuid.UUID
	ChainAssetID uuid.UUID
	Deposit      bool
	Withdraw     bool
	Sweep        bool
	Operator     string
	Reason       string
	// VerificationSource names how the operator verified the asset is what it
	// claims to be; recorded with the activation and cannot be blank.
	VerificationSource string
}

// EnableAssetResult reports the activation and the chain position it was
// verified at.
type EnableAssetResult struct {
	ChainAssetID     uuid.UUID
	VerifiedPosition int64
	VerifiedHash     string
	AuditEventID     uuid.UUID
}

// EnableAsset moves an admitted asset from pending_validation to active with
// the requested capabilities. The verification point is read from the
// network's own canonical checkpoint, so an active asset carries the real
// chain position it was approved at.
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
	if !request.Deposit && !request.Withdraw && !request.Sweep {
		return result, errors.New("enable asset requires at least one capability")
	}

	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current struct {
			State      string  `gorm:"column:state"`
			ReasonCode *string `gorm:"column:reason_code"`
		}
		found := tx.Raw(`
			SELECT state, reason_code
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
			return fmt.Errorf("%w: %s", ErrAssetAlreadyActive, request.ChainAssetID)
		}
		if current.State != string(models.ChainAssetStatePendingValidation) &&
			current.State != "pending_backfill" {
			return fmt.Errorf(
				"asset %s is %s; %w (a quarantined or rejected asset must be re-admitted)",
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
			       deposit_enabled = ?, withdraw_enabled = ?, sweep_enabled = ?,
			       verified_position = ?, verified_block_hash = ?,
			       verification = ?::jsonb, updated_at = clock_timestamp()
			 WHERE chain_asset_id = ? AND blockchain_id = ? AND state <> 'active'
		`, request.Deposit, request.Withdraw, request.Sweep,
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
				"withdraw_enabled": request.Withdraw, "sweep_enabled": request.Sweep,
				"verified_position": position,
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

// ErrAssetNotActive reports an asset whose state is not 'active'. Only an
// active asset may carry a capability (ck_chain_asset_states_capabilities).
var ErrAssetNotActive = errors.New("asset is not active")

// SetAssetSweepGateRequest flips one active asset's consolidation gate.
type SetAssetSweepGateRequest struct {
	ChainAssetID uuid.UUID
	Enabled      bool
	// Operator and Reason are the audit row; both are required.
	Operator string
	Reason   string
}

// AssetSweepGate is the asset's state row after the flip, plus the audit
// event that committed with it.
type AssetSweepGate struct {
	ChainAssetID uuid.UUID `gorm:"column:chain_asset_id" json:"chain_asset_id"`
	BlockchainID uuid.UUID `gorm:"column:blockchain_id" json:"blockchain_id"`
	State        string    `gorm:"column:state" json:"state"`
	SweepEnabled bool      `gorm:"column:sweep_enabled" json:"sweep_enabled"`
	UpdatedAt    time.Time `gorm:"column:updated_at" json:"updated_at"`
	AuditEventID uuid.UUID `gorm:"-" json:"audit_event_id"`
}

// SetAssetSweepGate sets chain_asset_states.sweep_enabled, the switch every
// sweep selector reads (evmsweep's session candidates and claim queries), so
// the change takes effect on the lane's next tick with no restart. The state
// is checked in Go so the operator gets a named refusal, but the invariant is
// the database's: ck_chain_asset_states_capabilities forbids a non-active
// asset from carrying the gate whatever this code does. The audit row commits
// in the same transaction as the flip.
func SetAssetSweepGate(
	ctx context.Context, db *gorm.DB, request SetAssetSweepGateRequest,
) (AssetSweepGate, error) {
	if db == nil || request.ChainAssetID == uuid.Nil {
		return AssetSweepGate{}, errors.New("set asset sweep gate requires a database and an asset")
	}
	if strings.TrimSpace(request.Operator) == "" || strings.TrimSpace(request.Reason) == "" {
		return AssetSweepGate{}, errors.New("set asset sweep gate requires an operator and a reason")
	}

	var result AssetSweepGate
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current struct {
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			State        string    `gorm:"column:state"`
			SweepEnabled bool      `gorm:"column:sweep_enabled"`
		}
		found := tx.Raw(`
			SELECT blockchain_id, state, sweep_enabled
			  FROM chain_asset_states
			 WHERE chain_asset_id = ?
			   FOR UPDATE
		`, request.ChainAssetID).Scan(&current)
		if found.Error != nil {
			return fmt.Errorf("load asset state: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("%w: %s", ErrAssetNotAdmitted, request.ChainAssetID)
		}
		if current.State != string(models.ChainAssetStateActive) {
			return fmt.Errorf("%w: %s is %s", ErrAssetNotActive, request.ChainAssetID, current.State)
		}

		// The row is locked above, so its state cannot move under this update;
		// ck_chain_asset_states_capabilities is what refuses a non-active asset
		// if the check above is ever bypassed.
		updated := tx.Raw(`
			UPDATE chain_asset_states
			   SET sweep_enabled = ?, updated_at = clock_timestamp()
			 WHERE chain_asset_id = ?
			RETURNING chain_asset_id, blockchain_id, state, sweep_enabled, updated_at
		`, request.Enabled, request.ChainAssetID).Scan(&result)
		if updated.Error != nil {
			return fmt.Errorf("set asset sweep gate: %w", updated.Error)
		}

		auditID, err := recordAuditTx(tx, auditEntry{
			Operator:   request.Operator,
			Action:     "chain_asset.sweep_gate",
			TargetType: "chain_asset",
			TargetID:   request.ChainAssetID.String(),
			Before:     map[string]any{"sweep_enabled": current.SweepEnabled},
			After:      map[string]any{"sweep_enabled": request.Enabled},
			Metadata: map[string]any{
				"reason": request.Reason, "blockchain_id": current.BlockchainID.String(),
			},
		})
		if err != nil {
			return err
		}
		result.AuditEventID = auditID
		return nil
	})
	if err != nil {
		return AssetSweepGate{}, err
	}
	return result, nil
}

// verificationPoint reads the position the network has actually ingested
// through. An asset cannot be verified against a chain nobody has read.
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
		// The identity constructor decides the standard from the program id, so
		// a Token-2022 mint submitted as solana_spl would be published under a
		// binding the loader cannot key.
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
			// An operator who passed -decimals believes the asset has a scale.
			return empty, binding, errors.New(
				"an XRPL issued currency has no decimals: its value is an exact decimal with its own exponent")
		}
		// NewXRPLIssued refuses XRP itself and a non-canonical address, and
		// preserves the case of a three-character code, whose ASCII bytes are
		// the protocol identity.
		asset, err := assets.NewXRPLIssued(request.Contract, request.Issuer)
		return asset, xrplassets.Binding(), err
	default:
		return empty, binding, fmt.Errorf(
			"unsupported asset standard %q: admit supports evm_erc20, tron_trc20, solana_spl and xrpl_issued",
			request.Standard)
	}
}

// resolveCoin returns the coins row the asset settles as, by code or by id:
// the id keys the admission, the display columns feed the legacy token row.
func resolveCoin(ctx context.Context, db *gorm.DB, coin string) (models.Coin, error) {
	value := strings.TrimSpace(coin)
	if value == "" {
		return models.Coin{}, errors.New("admit asset requires the ledger coin it settles as")
	}
	var found models.Coin
	var result *gorm.DB
	// An id is checked too: a coin nobody has created fails here by name
	// rather than as a foreign-key error inside the admission transaction.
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

// AssetIdentity is the identity admission would key for this standard,
// contract and (on Solana) token program: the console derives a chain asset
// id from it before admitting, through the same constructor AdmitAsset uses.
// A standard admission cannot key (a Token-2022 mint, an XRPL currency with
// no issuer) is refused by name.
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
