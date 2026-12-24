package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/assets"
	evmassets "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/runtimeassets"
	solanaassets "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtimeassets"
	tronassets "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtimeassets"
	xrplassets "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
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
	ConsoleBound
}

// What an HTTP door checked: the console's row and the person it names, kept on the change's audit row.
type ConsoleBound struct {
	Person              string
	ConsoleAuditEventID uuid.UUID
}

// The change's audit row names the person, with the key and the console's row beside it, when a door checked one.
func (bound ConsoleBound) on(entry auditEntry) auditEntry {
	if bound.ConsoleAuditEventID != uuid.Nil {
		entry.Metadata["api_key"], entry.Metadata["console_audit_event_id"] = entry.Operator,
			bound.ConsoleAuditEventID.String()
		entry.Operator = bound.Person
	}
	return entry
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
	if err := recordAudit(ctx, db, request.on(auditEntry{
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
	})); err != nil {
		return result, fmt.Errorf("asset admitted as revision %d but audit failed: %w", result.Revision, err)
	}
	return result, nil
}

type EnableAssetRequest struct {
	BlockchainID       uuid.UUID
	ChainAssetID       uuid.UUID
	Deposit            bool
	Withdraw           bool
	Operator           string
	Reason             string
	VerificationSource string
	// A person said this asset goes live beside another active asset of its coin on the network.
	SameCoinConfirmed bool
	ConsoleBound
}

// Another asset of the coin is active on the network: a deposit of either is the coin's to a merchant.
var ErrSameCoinActive = errors.New("another asset of this coin is active on the network")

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
			  FROM chain_assets
			 WHERE id = ? AND blockchain_id = ?
			   FOR NO KEY UPDATE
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
		// One enable of the coin's assets on the network at a time, so two cannot both find none active.
		var active []string
		if err := tx.Exec(`
			SELECT pg_advisory_xact_lock(hashtextextended(
			           'fiatless:coin-assets:' || asset.blockchain_id::text || ':' || asset.coin_id::text, 0))
			  FROM chain_assets AS asset WHERE asset.id = ?`, request.ChainAssetID).Error; err != nil {
			return fmt.Errorf("serialize the coin's assets: %w", err)
		}
		if err := tx.Raw(`
			SELECT other.id::text FROM chain_assets AS asset
			  JOIN chain_assets AS other ON other.blockchain_id = asset.blockchain_id AND other.coin_id = asset.coin_id
			   AND other.id <> asset.id AND other.state = 'active'
			 WHERE asset.id = ? ORDER BY other.id LIMIT 1`, request.ChainAssetID).Scan(&active).Error; err != nil {
			return fmt.Errorf("read the coin's active assets: %w", err)
		}
		if len(active) > 0 && !request.SameCoinConfirmed {
			return fmt.Errorf("%w: asset %s; say so to enable this one beside it", ErrSameCoinActive, active[0])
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
			UPDATE chain_assets
			   SET state = 'active', reason_code = NULL,
			       deposit_enabled = ?, withdraw_enabled = ?, verified_position = ?,
			       verification = ?::jsonb, updated_at = clock_timestamp()
			 WHERE id = ? AND blockchain_id = ? AND state <> 'active'
		`, request.Deposit, request.Withdraw, position, string(verification),
			request.ChainAssetID, request.BlockchainID)
		if updated.Error != nil {
			return fmt.Errorf("activate asset: %w", updated.Error)
		}
		if updated.RowsAffected != 1 {
			return fmt.Errorf("%w: %s", ErrAssetAlreadyActive, request.ChainAssetID)
		}
		if err := nameArrivals(tx, request.BlockchainID, request.ChainAssetID); err != nil {
			return err
		}

		auditID, err := recordAuditTx(tx, request.on(auditEntry{
			Operator:   request.Operator,
			Action:     "chain_asset.enable",
			TargetType: "chain_asset",
			TargetID:   request.ChainAssetID.String(),
			Before:     map[string]any{"state": current.State, "reason_code": current.ReasonCode},
			After: map[string]any{
				"state": "active", "deposit_enabled": request.Deposit,
				"withdraw_enabled": request.Withdraw, "verified_position": position,
				"verified_block_hash": nullableString(hash), "beside_active_asset": len(active) > 0,
			},
			Metadata: map[string]any{
				"reason": request.Reason, "verification_source": request.VerificationSource,
				"blockchain_id": request.BlockchainID.String(),
			},
		}))
		if err != nil {
			return err
		}
		result = EnableAssetResult{
			ChainAssetID: request.ChainAssetID, VerifiedPosition: position,
			VerifiedHash: hash, AuditEventID: auditID,
		}
		return nil
	})
	var refused *pgconn.PgError
	if errors.As(err, &refused) && refused.Code == "40P01" {
		return EnableAssetResult{}, fmt.Errorf("%w: %w", ErrArrivalsBusy, err)
	}
	if err != nil {
		return EnableAssetResult{}, err
	}
	return result, nil
}

// What the asset moved at the network's deposit addresses before it was active. By index per address: a token just
// listed has no statistics yet. Binds the asset and the network.
const unownedArrivals = `
	  FROM deposit_wallets AS deposit
	  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = deposit.blockchain_id
	 CROSS JOIN LATERAL (
	       SELECT effect.id, effect.event_id FROM chain_effects AS effect
	        WHERE effect.chain_asset_id = ? AND effect.wallet_id IS NULL
	          AND effect.address = effect_address_spelling(runtime.namespace, deposit.address)
	       OFFSET 0) AS arrival
	 WHERE deposit.blockchain_id = ?`

// Names what the asset already moved at the network's deposit addresses as the customers' own, spends and fees
// included, as a write of it now would (name_requested_effect_at_insert): the worker's late pass posts and announces it.
func nameArrivals(tx *gorm.DB, networkID, assetID uuid.UUID) error {
	// The transactions before the naming lock: a writer holds its transaction while it waits for that lock.
	if err := tx.Exec(`
		SELECT payment.id FROM chain_transactions AS payment
		 WHERE payment.id IN (SELECT event.chain_transaction_id
		                        FROM (SELECT arrival.event_id `+unownedArrivals+`) AS arrival
		                        JOIN chain_events AS event ON event.id = arrival.event_id)
		 ORDER BY payment.id
		   FOR KEY SHARE`, assetID, networkID).Error; err != nil {
		return fmt.Errorf("hold the transactions that moved the asset: %w", err)
	}
	// A write of the asset in flight commits first; a later one reads it active.
	if err := tx.Exec(`SELECT pg_advisory_xact_lock(unrequested_arrival_naming_key(NULL, ?))`, assetID).
		Error; err != nil {
		return fmt.Errorf("wait for the asset's writes: %w", err)
	}
	if err := tx.Exec(`
		WITH named AS (
			UPDATE chain_effects AS effect SET wallet_id = arrival.wallet_id
			  FROM (SELECT arrival.id, deposit.wallet_id `+unownedArrivals+`) AS arrival
			 WHERE effect.id = arrival.id AND effect.wallet_id IS NULL
			RETURNING effect.event_id
		)
		INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
		SELECT DISTINCT event.chain_transaction_id, event.blockchain_id, 'deposit'
		  FROM named JOIN chain_events AS event ON event.id = named.event_id
		 WHERE event.chain_transaction_id IS NOT NULL
		ON CONFLICT (chain_transaction_id, role) DO NOTHING`, assetID, networkID).Error; err != nil {
		return fmt.Errorf("name what the asset moved at the customers' addresses: %w", err)
	}
	return nil
}

// The scanner was writing the asset's payments, and one of the two had to give way; nothing changed.
var ErrArrivalsBusy = errors.New("a payment of the asset was being written")

var ErrAssetNotActive = errors.New("asset is not active")

// The capabilities the asset door switches, as GET /assets names them.
const (
	CapabilityDeposit = "deposit"
	CapabilityPayout  = "payout"
)

// Why the capability door refused.
const (
	CapabilityAssetNotActive = "asset_not_active"
	CapabilityNativeAsset    = "native_asset"
	CapabilityUnchanged      = "capability_unchanged"
	CapabilityPayoutSigning  = "payout_signing"

	capabilityConsoleAction = "admin_console.assets.capability"
)

type SetAssetCapabilityRequest struct {
	ChainAssetID uuid.UUID
	Capability   string
	Enabled      bool
	ConsoleDoor
}

type AssetCapabilities struct {
	ChainAssetID uuid.UUID `json:"asset_id"`
	NetworkID    uuid.UUID `json:"network_id"`
	Deposit      bool      `json:"deposit"`
	Payout       bool      `json:"payout"`
	DoorAnswer
}

// Turns a token's deposits or payouts on or off. Deposits off only tells merchants not to offer it (GET /assets): a
// payment of it is credited all the same. Payouts off: no payout of it is requested or claimed. The network's own coin
// pays every fee there, so its own stay on.
func SetAssetCapability(
	ctx context.Context, db *gorm.DB, request SetAssetCapabilityRequest,
) (AssetCapabilities, error) {
	door, err := request.ConsoleDoor.checked()
	if err != nil {
		return AssetCapabilities{}, err
	}
	column := map[string]string{CapabilityDeposit: "deposit_enabled", CapabilityPayout: "withdraw_enabled"}[request.Capability]
	if db == nil || request.ChainAssetID == uuid.Nil || column == "" {
		return AssetCapabilities{}, fmt.Errorf("%w: an asset and a capability, deposit or payout, are required",
			ErrInvalidConsoleDoor)
	}
	result := AssetCapabilities{ChainAssetID: request.ChainAssetID}
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current struct {
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			State        string    `gorm:"column:state"`
			Standard     string    `gorm:"column:standard"`
			Deposit      bool      `gorm:"column:deposit_enabled"`
			Payout       bool      `gorm:"column:withdraw_enabled"`
		}
		// A claim reads the asset FOR SHARE until its payout is signing, so this waits for it to commit; a row that
		// only names the asset key-shares it, which this never waits for.
		found := tx.Raw(`
			SELECT blockchain_id, state, standard, deposit_enabled, withdraw_enabled FROM chain_assets
			 WHERE id = ? FOR NO KEY UPDATE`, request.ChainAssetID).Scan(&current)
		if found.Error != nil {
			return fmt.Errorf("load asset state: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("%w: asset %s", ErrConsoleDoorNotFound, request.ChainAssetID)
		}
		after := map[string]any{"capability": request.Capability, "enabled": request.Enabled, "reason": door.Reason}
		person, err := ConsoleDoorActor(tx, capabilityConsoleAction, request.ChainAssetID.String(), door, after,
			"chain_asset.capability")
		if err != nil {
			return err
		}
		result.NetworkID, result.Deposit, result.Payout = current.BlockchainID, current.Deposit, current.Payout
		was := map[string]bool{CapabilityDeposit: current.Deposit, CapabilityPayout: current.Payout}[request.Capability]
		switch {
		case current.State != string(models.ChainAssetStateActive):
			return &DoorRefusal{Code: CapabilityAssetNotActive, Message: fmt.Sprintf(
				"the asset is %s; enable it first", current.State)}
		case current.Standard == string(models.AssetStandardNative):
			return &DoorRefusal{Code: CapabilityNativeAsset, Message: "the network's own coin pays every fee there, " +
				"so its deposits and payouts stay on; Hold sends stops every payout"}
		case was == request.Enabled:
			return &DoorRefusal{Code: CapabilityUnchanged, Message: fmt.Sprintf("its %ss are already %s",
				request.Capability, map[bool]string{true: "on", false: "off"}[was])}
		}
		if request.Capability == CapabilityPayout && !request.Enabled {
			// A claimed payout reads the flag again until it is sent: none may be between the two.
			var signing int64
			if err := tx.Raw(`
				SELECT count(*) FROM withdrawals
				 WHERE chain_asset_id = ? AND kind <> 'sweep' AND status = 'signing'`, request.ChainAssetID).
				Scan(&signing).Error; err != nil {
				return fmt.Errorf("count the asset's payouts being signed: %w", err)
			}
			if signing > 0 {
				return &DoorRefusal{Code: CapabilityPayoutSigning, Message: fmt.Sprintf(
					"%d payout(s) of it are being signed; try again once they are sent", signing)}
			}
		}
		if err := tx.Exec(`UPDATE chain_assets SET `+column+` = ?, updated_at = clock_timestamp() WHERE id = ?`,
			request.Enabled, request.ChainAssetID).Error; err != nil {
			return fmt.Errorf("switch %s: %w", column, err)
		}
		answer, err := recordDoorAudit(tx, door, person, auditEntry{
			Action: "chain_asset.capability", TargetType: "chain_asset", TargetID: request.ChainAssetID.String(),
			Before:   map[string]any{column: was},
			After:    map[string]any{column: request.Enabled},
			Metadata: map[string]any{"blockchain_id": current.BlockchainID.String()},
		})
		if err != nil {
			return err
		}
		if request.Capability == CapabilityDeposit {
			result.Deposit = request.Enabled
		} else {
			result.Payout = request.Enabled
		}
		result.DoorAnswer = answer
		return nil
	})
	if err != nil {
		return AssetCapabilities{}, err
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
		return models.Coin{}, fmt.Errorf("%w %.100q", ErrUnknownCoin, coin)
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
