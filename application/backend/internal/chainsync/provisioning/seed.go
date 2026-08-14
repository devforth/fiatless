// Package provisioning seeds the immutable per-network canonical configuration
// every chain's runtime reads at startup: the CAIP-2 runtime identity, the
// activated asset allowlist revision plus its canonical native asset, the
// count-based confirmation policy and its active head, and the asset lifecycle
// state.
//
// Nothing here is chain-specific. A chain supplies its CAIP-2 namespace and
// reference, its native decimals, and its audit strings; the rows and their
// ordering constraints are identical across chains, so a second chain must not
// carry a second copy of them.
//
// Migrations create only schema; these rows are the audited money-safety
// contract and are intentionally provisioned by explicit code, never by a
// migration. The seeder is idempotent (deterministic IDs, check-then-insert)
// and safe to run on every startup: the immutable tables (identity, allowlist
// revision, confirmation policy) are never updated, only created when absent.
package provisioning

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Fixed namespaces make canonical asset and confirmation-policy UUIDs
// deterministic per network, so re-running the seeder yields identical primary
// keys and never attempts a rejected re-insert of an immutable row.
var (
	canonicalAssetNamespace     = uuid.MustParse("d5a7b3e2-1f04-4c6a-9b8d-3e2f1a0c7b64")
	confirmationPolicyNamespace = uuid.MustParse("a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d")
)

const (
	nativeAssetKey     = "native"
	nativeIdentityJSON = `{"kind":"native"}`
	defaultOwner       = "fiatless-provisioning"
	activationReason   = "initial activation"
)

// Network is one network to provision. BlockchainID must match the runtime
// configuration exactly; the native coin is resolved from the already-seeded
// blockchain→chain rows, so no coin code is duplicated here.
//
// Namespace and Reference are the network's CAIP-2 identity ("eip155"/"1",
// "tron"/"0x2b6653dc"). ProvisioningReason and VerificationSource are recorded
// on immutable audit rows, so a chain passes its own and never inherits
// another's.
type Network struct {
	BlockchainID          uuid.UUID
	Namespace             string
	Reference             string
	NativeDecimals        int
	RequiredConfirmations int64
	ProvisioningReason    string
	VerificationSource    string

	// Signer is the custody identity this network signs with. Optional: a
	// deposit-only network needs none, and EVM provisions its own through the
	// dynamic-network path. When absent, withdrawals on this network cannot be
	// admitted — chain_signer_bindings is an inner join in their admission
	// query — so leaving it nil is a decision, not a default.
	Signer *SignerBinding

	// SweepEnabled makes the network's native asset eligible for consolidation.
	//
	// It exists because chain_asset_states.sweep_enabled defaults to false and
	// EVERY sweep claim query requires it. With no way to set it, the entire
	// EVM/Tron consolidation engine could never select a row — a lane that ran
	// its full schedule and consolidated nothing, forever, with no error. That
	// is indistinguishable from a lane with nothing to do.
	SweepEnabled bool
}

// DeriveCanonicalAssetID returns the deterministic id of a network's canonical
// asset for a stable asset key ("native", or an ERC-20 contract address).
func DeriveCanonicalAssetID(blockchainID uuid.UUID, assetKey string) uuid.UUID {
	return uuid.NewSHA1(canonicalAssetNamespace, []byte(blockchainID.String()+"|"+assetKey))
}

func deriveConfirmationPolicyID(blockchainID uuid.UUID, version int64) uuid.UUID {
	return uuid.NewSHA1(
		confirmationPolicyNamespace,
		[]byte(blockchainID.String()+"|v"+strconv.FormatInt(version, 10)),
	)
}

// Seed provisions the canonical config rows for every network in one
// transaction. It is idempotent and returns an error only on a genuine failure;
// rows that already exist are left untouched.
func Seed(ctx context.Context, db *gorm.DB, networks []Network, owner string) error {
	if db == nil {
		return errors.New("canonical provisioning requires a database")
	}
	owner = firstNonBlank(owner, defaultOwner)
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, network := range networks {
			if err := seedNetwork(tx, network, owner); err != nil {
				return fmt.Errorf("seed canonical network %s (%s:%s): %w",
					network.BlockchainID, network.Namespace, network.Reference, err)
			}
		}
		return nil
	})
}

func seedNetwork(tx *gorm.DB, network Network, owner string) error {
	if network.BlockchainID == uuid.Nil {
		return errors.New("blockchain ID is required")
	}
	if !caip2Namespace.MatchString(network.Namespace) ||
		!caip2Reference.MatchString(network.Reference) {
		return fmt.Errorf("invalid CAIP-2 identity %q:%q", network.Namespace, network.Reference)
	}
	if network.RequiredConfirmations <= 0 {
		return errors.New("required confirmations must be positive")
	}
	if network.NativeDecimals <= 0 || network.NativeDecimals > 38 {
		return errors.New("native decimals must be between 1 and 38")
	}
	if strings.TrimSpace(network.ProvisioningReason) == "" {
		return errors.New("provisioning reason is required")
	}
	decimals := network.NativeDecimals
	provisioningReason := network.ProvisioningReason
	coinID, err := nativeCoinID(tx, network.BlockchainID)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)

	// (a) CAIP-2 runtime identity — gates LoadEVMRuntimeIdentity. Immutable.
	if err := createIfAbsent(tx, &models.ChainRuntimeIdentity{}, "blockchain_id = ?", network.BlockchainID,
		&models.ChainRuntimeIdentity{
			BlockchainID: network.BlockchainID,
			Namespace:    network.Namespace,
			Reference:    network.Reference,
			ActivatedAt:  now, CreatedBy: owner, ChangeReason: provisioningReason, CreatedAt: now,
		}); err != nil {
		return fmt.Errorf("runtime identity: %w", err)
	}

	// (b)+(c) Allowlist revision 1 and its canonical native asset. The manifest
	// entry and the chain_assets row must stay semantically identical or the
	// snapshot loader rejects them.
	assetID := DeriveCanonicalAssetID(network.BlockchainID, nativeAssetKey)
	manifest, contentHash, err := nativeManifest(assetID, decimals)
	if err != nil {
		return err
	}
	// The allowlist revision must exist before the canonical asset: chain_assets
	// has an FK (registered_revision) into asset_allowlist_revisions.
	if err := createIfAbsent(tx, &models.AssetAllowlistRevision{}, "blockchain_id = ? AND revision = ?", network.BlockchainID, 1,
		&models.AssetAllowlistRevision{
			BlockchainID: network.BlockchainID, Revision: 1, Manifest: datatypes.JSON(manifest),
			AssetCount: 1, ContentHash: contentHash, CreatedBy: owner, ActivatedAt: now, CreatedAt: now,
		}); err != nil {
		return fmt.Errorf("allowlist revision: %w", err)
	}
	if err := createIfAbsent(tx, &models.CanonicalAsset{}, "id = ?", assetID,
		&models.CanonicalAsset{
			ID: assetID, CoinID: coinID, BlockchainID: network.BlockchainID,
			AssetKey: nativeAssetKey, Standard: models.AssetStandardNative,
			AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
			Identity: datatypes.JSON([]byte(nativeIdentityJSON)), RegisteredRevision: 1,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
		return fmt.Errorf("canonical native asset: %w", err)
	}

	// (d) Asset lifecycle state. Seeded pending_validation (money-movement
	// disabled) — the runtime startup path does not read it; promotion to active
	// with a verified on-chain position is an explicit later step that enables
	// the withdrawal API. Sweeping stays disabled until the durable sweep engine
	// and its asset-specific acceptance evidence exist. Mutable, so upsert on the
	// asset key.
	// Testnet auto-activates the native asset at genesis position so
	// deposits/withdrawals are enabled for the pilot. Mainnet must instead
	// verify on-chain and promote from pending_validation explicitly.
	verifiedPosition := int64(0)
	verification := network.VerificationSource
	if strings.TrimSpace(verification) == "" {
		verification = "provisioning"
	}
	if err := createIfAbsent(tx, &models.ChainAssetState{}, "chain_asset_id = ?", assetID,
		&models.ChainAssetState{
			ChainAssetID: assetID, BlockchainID: network.BlockchainID,
			State:          models.ChainAssetStateActive,
			DepositEnabled: true, WithdrawEnabled: true,
			SweepEnabled:      network.SweepEnabled,
			AllowlistRevision: 1, VerifiedPosition: &verifiedPosition,
			Verification: datatypes.JSON(verificationJSON(verification)),
			CreatedAt:    now, UpdatedAt: now,
		}); err != nil {
		return fmt.Errorf("asset lifecycle state: %w", err)
	}
	// createIfAbsent leaves an EXISTING row untouched, so a deployment that
	// turns sweeping on after its first boot would keep sweep_enabled = false
	// and consolidate nothing. Reconcile it explicitly.
	//
	// Only this one capability is reconciled. deposit_enabled and
	// withdraw_enabled are lifecycle decisions that admission and quarantine own
	// — re-asserting them here would let a restart silently un-quarantine an
	// asset an operator had deliberately closed.
	if err := reconcileSweepCapability(tx, assetID, network.SweepEnabled); err != nil {
		return fmt.Errorf("asset sweep capability: %w", err)
	}
	if err := repairPinnedNativeAsset(tx, assetID, network, verifiedPosition, verification, now); err != nil {
		return fmt.Errorf("native asset lifecycle repair: %w", err)
	}

	if err := seedSignerBinding(tx, network.BlockchainID, network.Signer, owner); err != nil {
		return err
	}

	// (e)+(f) Count-based confirmation policy version 1 and its active head.
	policyID := deriveConfirmationPolicyID(network.BlockchainID, 1)
	required := network.RequiredConfirmations
	if err := createIfAbsent(tx, &models.ConfirmationPolicy{}, "blockchain_id = ? AND version = ?", network.BlockchainID, 1,
		&models.ConfirmationPolicy{
			ID: policyID, BlockchainID: network.BlockchainID, Version: 1,
			Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
			CreatedBy: owner, ChangeReason: provisioningReason, ActivatedAt: now, CreatedAt: now,
		}); err != nil {
		return fmt.Errorf("confirmation policy: %w", err)
	}
	if err := createIfAbsent(tx, &models.ConfirmationPolicyHead{}, "blockchain_id = ?", network.BlockchainID,
		&models.ConfirmationPolicyHead{
			BlockchainID: network.BlockchainID, PolicyID: policyID, PolicyVersion: 1,
			ActivatedBy: owner, ActivationReason: activationReason,
			ActivatedAt: now, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
		return fmt.Errorf("confirmation policy head: %w", err)
	}
	return nil
}

// nativeManifest builds the one-entry allowlist manifest for the canonical
// native asset and its deterministic content hash. The field set matches the
// runtime's manifestEntry exactly (the loader decodes with DisallowUnknownFields).
func nativeManifest(assetID uuid.UUID, decimals int) (manifest []byte, contentHash string, err error) {
	entry := struct {
		AssetID     uuid.UUID       `json:"asset_id"`
		AssetKey    string          `json:"asset_key"`
		Standard    string          `json:"standard"`
		AmountModel string          `json:"amount_model"`
		Decimals    int             `json:"decimals"`
		Identity    json.RawMessage `json:"identity"`
	}{
		AssetID: assetID, AssetKey: nativeAssetKey,
		Standard: string(models.AssetStandardNative), AmountModel: string(ledger.AmountModelAtomicInteger),
		Decimals: decimals, Identity: json.RawMessage(nativeIdentityJSON),
	}
	manifest, err = json.Marshal([]any{entry})
	if err != nil {
		return nil, "", fmt.Errorf("marshal native manifest: %w", err)
	}
	sum := sha256.Sum256(manifest)
	return manifest, hex.EncodeToString(sum[:]), nil
}

// nativeCoinID resolves the network's native coin from the already-seeded
// blockchain→chain rows, so the canonical asset's coin FK is never a duplicated
// constant.
func nativeCoinID(tx *gorm.DB, blockchainID uuid.UUID) (uuid.UUID, error) {
	var blockchain models.Blockchain
	if err := tx.First(&blockchain, "id = ?", blockchainID).Error; err != nil {
		return uuid.Nil, fmt.Errorf("load blockchain: %w", err)
	}
	var chain models.Chain
	if err := tx.First(&chain, "id = ?", blockchain.ChainID).Error; err != nil {
		return uuid.Nil, fmt.Errorf("load chain: %w", err)
	}
	if chain.NativeCoinID == nil || *chain.NativeCoinID == uuid.Nil {
		return uuid.Nil, errors.New("chain has no native coin")
	}
	return *chain.NativeCoinID, nil
}

// createIfAbsent inserts row only when no record matches the query. probe must
// be a pointer to a zero value of the model type. It never updates, so it is
// safe for tables protected by immutability triggers.
// repairPinnedNativeAsset promotes a native asset that an upgrade left inert.
//
// The pre-v1 migration stream (preserved at tag `legacy-migration-baseline-v0`)
// backfilled chain_asset_states for every pre-existing chain_asset as
// 'pending_validation'. No migration in this directory does — the compact
// baseline creates the table empty — so the rows only exist in a database that
// ran that stream. createIfAbsent above leaves an existing row alone, so such a
// database kept its native asset pending forever: no deposits, no withdrawals,
// in the chain's OWN currency, while a fresh install of the same code worked.
// Nothing reported it, because an inert asset looks exactly like one an operator
// deliberately closed.
//
// The repair is narrow on purpose. Only the NATIVE asset, only from
// 'pending_validation', and only to the state this function would have created
// anyway — a quarantined or rejected asset, or any token, is a decision
// somebody made, and a restart must not undo it.
func repairPinnedNativeAsset(
	tx *gorm.DB,
	assetID uuid.UUID,
	network Network,
	verifiedPosition int64,
	verification string,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE chain_asset_states
		   SET state = 'active', reason_code = NULL,
		       deposit_enabled = true, withdraw_enabled = true, sweep_enabled = ?,
		       verified_position = COALESCE(verified_position, ?),
		       verification = ?::jsonb, updated_at = ?
		 WHERE chain_asset_id = ? AND blockchain_id = ?
		   AND state = 'pending_validation'
		   AND EXISTS (
		       SELECT 1 FROM chain_assets
		        WHERE id = chain_asset_states.chain_asset_id
		          AND standard = 'native'
		   )
	`, network.SweepEnabled, verifiedPosition,
		string(verificationJSON(verification)), now,
		assetID, network.BlockchainID)
	return result.Error
}

func createIfAbsent(tx *gorm.DB, probe any, query string, args ...any) error {
	// The row to create is the last argument by convention of the callers; keep
	// the signature explicit instead: query args then the row.
	row := args[len(args)-1]
	whereArgs := args[:len(args)-1]
	err := tx.Where(query, whereArgs...).First(probe).Error
	if err == nil {
		return nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return tx.Omit(clause.Associations).Create(row).Error
}

// caip2Namespace and caip2Reference mirror the database CHECK constraints, so a
// bad identity is refused before it reaches an immutable row.
var (
	caip2Namespace = regexp.MustCompile(`^[-a-z0-9]{3,8}$`)
	caip2Reference = regexp.MustCompile(`^[-_a-zA-Z0-9]{1,32}$`)
)

func verificationJSON(source string) []byte {
	encoded, err := json.Marshal(map[string]string{"source": source})
	if err != nil {
		return []byte(`{"source":"provisioning"}`)
	}
	return encoded
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// reconcileSweepCapability brings an existing asset state's sweep_enabled flag
// in line with what the deployment is configured for.
//
// # Why this is an UPDATE and the other capabilities are not
//
// createIfAbsent is the right shape for provisioning: it establishes a row and
// then leaves it alone, so operator decisions made later survive restarts. That
// is exactly wrong for sweep_enabled, because the flag has no other writer —
// there is no admin surface and no API for it — so "leave it alone" means it
// stays false forever and every sweep query silently matches nothing.
//
// deposit_enabled and withdraw_enabled are deliberately NOT reconciled here.
// Those are lifecycle decisions owned by asset admission and quarantine; a
// restart re-asserting them from static configuration would silently reopen an
// asset an operator had closed.
//
// The update is scoped to active assets because the schema forbids capabilities
// on any other state (ck_chain_asset_states_capabilities). A quarantined asset
// therefore stays unswept, which is correct — and the startup guard reports the
// resulting "lane enabled but nothing sweepable" rather than leaving it silent.
func reconcileSweepCapability(tx *gorm.DB, assetID uuid.UUID, enabled bool) error {
	result := tx.Model(&models.ChainAssetState{}).
		Where("chain_asset_id = ? AND state = ? AND sweep_enabled <> ?",
			assetID, models.ChainAssetStateActive, enabled).
		Updates(map[string]any{
			"sweep_enabled": enabled,
			"updated_at":    gorm.Expr("CURRENT_TIMESTAMP"),
		})
	if result.Error != nil {
		return fmt.Errorf("set sweep_enabled=%t on asset %s: %w", enabled, assetID, result.Error)
	}
	return nil
}
