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
	"fiatless/internal/ledger"
	"fiatless/internal/models"
)

// ErrAssetNotAdmitted reports that no chain_asset_states row exists for the
// asset, i.e. admit-asset has not been run for it.
var ErrAssetNotAdmitted = errors.New("asset has not been admitted on this network")

// ErrAssetAlreadyActive reports an asset that is already carrying traffic.
var ErrAssetAlreadyActive = errors.New("asset is already active")

// ErrCheckpointUnusable reports that the network cannot supply a verification
// point: activation records the exact chain position it was approved at, and
// an unscanned or halted chain has no honest answer.
var ErrCheckpointUnusable = errors.New("network has no usable canonical checkpoint to verify against")

// AdmitAssetRequest describes one token to add to a network's allowlist.
type AdmitAssetRequest struct {
	BlockchainID uuid.UUID
	// Standard is the canonical asset standard: evm_erc20, tron_trc20 or
	// solana_fungible.
	Standard models.AssetStandard
	// Contract is the token's on-chain identity: the contract address for
	// ERC-20/TRC-20, or the mint for a Solana fungible.
	Contract string
	// TokenProgram is Solana's token program id. Ignored elsewhere.
	TokenProgram string
	Decimals     int
	// Coin is the ledger coin this asset settles as, by code or uuid.
	Coin     string
	Operator string
	Reason   string
}

// AdmitAsset publishes a superseding allowlist revision containing the asset,
// leaving it INERT — the runtime can decode it, nothing may move it yet.
//
// This is the production caller of provisioning.AdmitCanonicalAsset, which had
// none: the admission machinery existed in full and could only be reached from
// tests, so a deployment could not list a token at all.
func AdmitAsset(ctx context.Context, db *gorm.DB, request AdmitAssetRequest) (provisioning.AdmissionResult, error) {
	var empty provisioning.AdmissionResult
	if db == nil || ctx == nil {
		return empty, errors.New("admit asset requires a database and context")
	}
	if request.BlockchainID == uuid.Nil {
		return empty, errors.New("admit asset requires a blockchain id")
	}
	if trimmed(request.Operator) == "" || trimmed(request.Reason) == "" {
		return empty, errors.New("admit asset requires both an operator and a reason")
	}
	asset, binding, err := canonicalAssetFor(request)
	if err != nil {
		return empty, err
	}
	coinID, err := resolveCoin(ctx, db, request.Coin)
	if err != nil {
		return empty, err
	}

	result, err := provisioning.AdmitCanonicalAsset(ctx, db, provisioning.AdmitAsset{
		BlockchainID: request.BlockchainID,
		Asset:        asset,
		AmountModel:  ledger.AmountModelAtomicInteger,
		Decimals:     request.Decimals,
		CoinID:       coinID,
		Owner:        request.Operator,
	}, binding)
	if err != nil {
		return empty, err
	}

	// Audit is written outside the admission transaction on purpose: the
	// revision is immutable once published, so a failure here must not roll
	// back a revision that other replicas may already have adopted. A missing
	// audit row is recoverable; a vanished revision is not.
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
	return result, nil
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
	// VerificationSource names how the operator satisfied themselves that the
	// asset is what it claims to be (a block explorer, the issuer, an internal
	// ticket). It is recorded with the activation and cannot be blank.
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
// the requested capabilities.
//
// Nothing else in the system does this: assets were admitted inert and the
// four-phase asset_activation_jobs machine had no runner, so an admitted token
// stayed unusable forever. The verification point is not taken on trust — it
// is read from the network's own canonical checkpoint, so an active asset
// always carries the real chain position it was approved at, which is what the
// schema's verification constraint is for.
func EnableAsset(ctx context.Context, db *gorm.DB, request EnableAssetRequest) (EnableAssetResult, error) {
	var result EnableAssetResult
	if db == nil || ctx == nil {
		return result, errors.New("enable asset requires a database and context")
	}
	if request.ChainAssetID == uuid.Nil || request.BlockchainID == uuid.Nil {
		return result, errors.New("enable asset requires a blockchain id and a chain asset id")
	}
	if trimmed(request.Operator) == "" || trimmed(request.Reason) == "" ||
		trimmed(request.VerificationSource) == "" {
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
				"asset %s is %s; only a pending asset may be activated (a quarantined or rejected asset must be re-admitted)",
				request.ChainAssetID, current.State)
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
		if trimmed(request.TokenProgram) == "" {
			return empty, binding, errors.New("a Solana asset requires its token program id")
		}
		asset, err := assets.NewSolanaFungible(request.TokenProgram, request.Contract)
		if err != nil {
			return empty, binding, err
		}
		// The identity constructor decides the standard from the program id, so
		// a Token-2022 mint submitted as solana_spl would be admitted under a
		// binding that cannot key it. Refuse rather than publish an immutable
		// revision the loader will not resolve.
		if asset.Standard().String() != string(models.AssetStandardSolanaSPL) {
			return empty, binding, fmt.Errorf(
				"token program %s produces %s, not solana_spl; Token-2022 admission is not supported yet",
				request.TokenProgram, asset.Standard())
		}
		return asset, solanaassets.Binding(), nil
	default:
		return empty, binding, fmt.Errorf(
			"unsupported asset standard %q: admit supports evm_erc20, tron_trc20 and solana_spl",
			request.Standard)
	}
}

func resolveCoin(ctx context.Context, db *gorm.DB, coin string) (uuid.UUID, error) {
	value := trimmed(coin)
	if value == "" {
		return uuid.Nil, errors.New("admit asset requires the ledger coin it settles as")
	}
	if parsed, err := uuid.Parse(value); err == nil {
		return parsed, nil
	}
	var found struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	result := db.WithContext(ctx).Raw(
		`SELECT id FROM coins WHERE lower(code) = lower(?)`, value).Scan(&found)
	if result.Error != nil {
		return uuid.Nil, fmt.Errorf("resolve coin: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return uuid.Nil, fmt.Errorf("no ledger coin matches %q", coin)
	}
	return found.ID, nil
}

func nullableString(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}
