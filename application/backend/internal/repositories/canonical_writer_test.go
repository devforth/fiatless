package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type canonicalWriterNetwork struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	blockID      uuid.UUID
	blockHash    string
	policyID     uuid.UUID
}

type canonicalWriterWallet struct {
	walletID uuid.UUID
	address  string
}

func newCanonicalWriterNetwork(t *testing.T, db *gorm.DB, prefix string) canonicalWriterNetwork {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	coinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: prefix + "-coin-" + uuid.NewString(), Name: prefix + " coin", Symbol: "CW", IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer coin: %v", err)
	}
	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: prefix + "-chain-" + uuid.NewString(), Name: prefix,
		Symbol: "CW", NativeCoinID: &coinID, IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer chain: %v", err)
	}
	blockchainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: prefix + " network", Symbol: "CW",
		Network: models.BlockchainNetwork("CANONICAL_" + strings.ToUpper(prefix)),
	}).Error; err != nil {
		t.Fatalf("seed canonical writer blockchain: %v", err)
	}
	assetID := uuid.New()
	manifest := datatypes.JSON([]byte(fmt.Sprintf(
		`[{"asset_id":"%s","asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}}]`,
		assetID,
	)))
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: 1, Manifest: manifest, AssetCount: 1,
		ContentHash: "sha256:" + uuid.NewString(), CreatedBy: "canonical-writer-test",
		ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer allowlist: %v", err)
	}
	decimals := 18
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: blockchainID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
		RegisteredRevision: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer asset: %v", err)
	}
	verified := int64(99)
	if err := db.Omit(clause.Associations).Create(&models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: blockchainID, State: models.ChainAssetStateActive,
		DepositEnabled: true, WithdrawEnabled: true, SweepEnabled: true,
		AllowlistRevision: 1, VerifiedPosition: &verified,
		Verification: datatypes.JSON([]byte(`{"test":true}`)), CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer asset state: %v", err)
	}
	policyID := uuid.New()
	required := int64(14)
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicy{
		ID: policyID, BlockchainID: blockchainID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "canonical-writer-test", ChangeReason: "fourteen confirmations",
		ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer policy: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicyHead{
		BlockchainID: blockchainID, PolicyID: policyID, PolicyVersion: 1,
		ActivatedBy: "canonical-writer-test", ActivationReason: "initial policy",
		ActivatedAt: now, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer policy head: %v", err)
	}
	blockID := uuid.New()
	blockHash := "0x" + strings.Repeat("ab", 32)
	parentHash := "0x" + strings.Repeat("cd", 32)
	if err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID: blockID, BlockchainID: blockchainID, Position: 100,
		BlockHash: &blockHash, ParentHash: &parentHash, BlockTime: &now,
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityProvisional,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer block: %v", err)
	}
	return canonicalWriterNetwork{
		db: db, blockchainID: blockchainID, assetID: assetID,
		blockID: blockID, blockHash: blockHash, policyID: policyID,
	}
}

func (network canonicalWriterNetwork) seedWallet(
	t *testing.T,
	address string,
	active bool,
) canonicalWriterWallet {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	// One custody root per network: a root per wallet would model a rotated seed, which the schema forbids.
	var root struct {
		MetaID uuid.UUID `gorm:"column:id"`
		Next   int       `gorm:"column:next_index"`
	}
	if err := network.db.Raw(`
		SELECT meta.id,
		       COALESCE((SELECT MAX(w."index") + 1 FROM wallets w WHERE w.meta_id = meta.id), 1)
		           AS next_index
		  FROM wallet_meta meta
		 WHERE meta.blockchain_id = ?
	`, network.blockchainID).Scan(&root).Error; err != nil {
		t.Fatalf("load custody root: %v", err)
	}
	if root.MetaID == uuid.Nil {
		root.MetaID, root.Next = uuid.New(), 1
		if err := network.db.Omit(clause.Associations).Create(&models.WalletMeta{
			ID: root.MetaID, MainWallet: address, BlockchainID: network.blockchainID,
		}).Error; err != nil {
			t.Fatalf("seed canonical writer wallet metadata: %v", err)
		}
	}
	walletID := uuid.New()
	if err := network.db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: root.MetaID, Index: uint32(root.Next),
		DerivationPath: fmt.Sprintf("m/44'/60'/0'/0/%d", root.Next),
		CreatedAt:      now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer wallet: %v", err)
	}
	if !active {
		return canonicalWriterWallet{walletID: walletID, address: address}
	}
	depositID := uuid.New()
	addressType := "evm_hex"
	if err := network.db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: depositID, BlockchainID: network.blockchainID,
		WalletID: &walletID, ExternalID: "canonical-writer-" + depositID.String(),
		RequestedAddressType: addressType, ActualAddressType: &addressType, Address: &address,
		Status: models.DepositWalletStatusActive, HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts: 10, RequestedBy: "canonical-writer-test", CompletedAt: &now,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed active canonical writer deposit wallet: %v", err)
	}
	if err := network.db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: depositID, BlockchainID: network.blockchainID,
		ChainAssetID: network.assetID, AllowlistRevision: 1, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer requested asset: %v", err)
	}
	return canonicalWriterWallet{walletID: walletID, address: address}
}

func (network canonicalWriterNetwork) transferBatch(
	t *testing.T,
	txSuffix string,
	transactionIndex int64,
	from, to string,
	atomic string,
) canonical.Batch {
	t.Helper()
	units, ok := new(big.Int).SetString(atomic, 10)
	if !ok || units.Sign() <= 0 {
		t.Fatalf("invalid canonical writer test atomic amount %q", atomic)
	}
	amount, err := ledger.ExactAmountFromAtomic(units, 18)
	if err != nil {
		t.Fatal(err)
	}
	txHash := "0x" + strings.Repeat(txSuffix, 64/len(txSuffix))
	if len(txHash) > 66 {
		txHash = txHash[:66]
	}
	eventKey := "evm:" + txHash + ":native:root"
	succeeded := true
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	return canonical.Batch{
		BlockchainID: network.blockchainID, AllowlistRevision: 1,
		Source: models.ChainEventSourceNode, Provider: "geth:test",
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityProvisional,
		ObservedAt:      time.Now().UTC().Truncate(time.Microsecond),
		ObservationMeta: []byte(`{"rpc":"eth_getBlockByNumber","attempt":1}`),
		Transactions: []canonical.Transaction{{
			TxHash:           txHash,
			Block:            canonical.BlockReference{ID: &network.blockID, Position: 100, Hash: network.blockHash},
			TransactionIndex: transactionIndex, SenderAddress: &from, RecipientAddress: &to,
			Succeeded: &succeeded, Metadata: []byte(`{"type":"legacy","nonce":7}`),
			Events: []canonical.Event{{
				EventKey: eventKey, TxID: txHash, EventKind: "evm_native_transfer",
				ObservationKey: network.blockHash + ":" + eventKey,
				EventTime:      &eventTime, Metadata: []byte(`{"path":"root"}`),
				Effects: []canonical.Effect{
					{
						EffectKey: "from:" + strings.ToLower(from), EffectIndex: 0,
						ChainAssetID: network.assetID, Address: from, Amount: amount.Neg(),
						RawAmount: "-" + units.String(), Kind: models.ChainEffectKindBalanceDelta,
						Metadata: []byte(`{"side":"debit"}`),
					},
					{
						EffectKey: "to:" + strings.ToLower(to), EffectIndex: 1,
						ChainAssetID: network.assetID, Address: to, Amount: amount,
						RawAmount: units.String(), Kind: models.ChainEffectKindBalanceDelta,
						Metadata: []byte(`{"side":"credit"}`),
					},
				},
			}},
		}},
	}
}

func TestCanonicalWriterExactReplayPolicyAndNetworkOwnershipIsolation(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	primary := newCanonicalWriterNetwork(t, db, "writer-primary")
	secondary := newCanonicalWriterNetwork(t, db, "writer-secondary")
	from := "0x" + strings.Repeat("Bb", 20)
	to := "0x" + strings.Repeat("Aa", 20)
	fromWallet := primary.seedWallet(t, from, true)
	toWallet := primary.seedWallet(t, to, true)
	secondary.seedWallet(t, strings.ToUpper(to), true)
	inactive := primary.seedWallet(t, "0x"+strings.Repeat("cc", 20), false)

	writer, err := canonical.NewWriter(db, canonical.WithAddressMode(primary.blockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	batch := primary.transferBatch(t, "12", 7, from, to, "123456789012345678901234567890123456789")
	result, err := writer.Write(context.Background(), batch)
	if err != nil {
		t.Fatalf("write canonical batch: %v", err)
	}
	if result.TransactionsCreated != 1 || result.EventsCreated != 1 || result.EffectsCreated != 2 ||
		result.ObservationsCreated != 1 || result.WalletEffects != 2 || result.ProjectLinksCreated != 1 {
		t.Fatalf("first canonical write result = %#v", result)
	}

	replay := primary.transferBatch(t, "12", 7, from, to, "123456789012345678901234567890123456789")
	// Key order and observation meta are provenance, not content: the replay must converge.
	replay.Transactions[0].Metadata = []byte(`{"nonce":7,"type":"legacy"}`)
	replay.ObservationMeta = []byte(`{"attempt":2,"rpc":"eth_getBlockByNumber"}`)
	replayResult, err := writer.Write(context.Background(), replay)
	if err != nil {
		t.Fatalf("replay canonical batch: %v", err)
	}
	if replayResult.TransactionsCreated != 0 || replayResult.EventsCreated != 0 ||
		replayResult.EffectsCreated != 0 || replayResult.ObservationsCreated != 0 ||
		replayResult.ProjectLinksCreated != 0 {
		t.Fatalf("replay created canonical rows: %#v", replayResult)
	}
	revisionTwoTime := time.Now().UTC().Truncate(time.Microsecond)
	revisionTwoManifest := datatypes.JSON([]byte(fmt.Sprintf(
		`[{"asset_id":"%s","asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}}]`,
		primary.assetID,
	)))
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: primary.blockchainID, Revision: 2, Manifest: revisionTwoManifest, AssetCount: 1,
		ContentHash: "sha256:" + uuid.NewString(), CreatedBy: "canonical-writer-test",
		ActivatedAt: revisionTwoTime, CreatedAt: revisionTwoTime,
	}).Error; err != nil {
		t.Fatalf("seed later allowlist revision: %v", err)
	}
	laterRevisionReplay := primary.transferBatch(t, "12", 3, from, to, "123456789012345678901234567890123456789")
	laterRevisionReplay.AllowlistRevision = 2
	laterRevisionReplay.Transactions[0].Events[0].EventTime = nil
	if _, err := writer.Write(context.Background(), laterRevisionReplay); err != nil {
		t.Fatalf("replay canonical event under later allowlist revision: %v", err)
	}
	var persistedEvent models.ChainEvent
	if err := db.First(&persistedEvent, "blockchain_id = ? AND event_key = ?",
		primary.blockchainID, batch.Transactions[0].Events[0].EventKey).Error; err != nil {
		t.Fatal(err)
	}
	if persistedEvent.AllowlistRevision != 1 {
		t.Fatalf("canonical event revision mutated to %d, want original 1", persistedEvent.AllowlistRevision)
	}

	var transaction models.ChainTransaction
	if err := db.First(&transaction, "blockchain_id = ? AND tx_hash = ?", primary.blockchainID, batch.Transactions[0].TxHash).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.EffectivePolicyID != primary.policyID || transaction.EffectivePolicyVersion != 1 ||
		transaction.RequiredConfirmationCount == nil || *transaction.RequiredConfirmationCount != 14 ||
		transaction.RequiredPosition == nil || *transaction.RequiredPosition != 113 {
		t.Fatalf("confirmation snapshot = %#v", transaction)
	}

	var effects []models.ChainEffect
	if err := db.Where("blockchain_id = ?", primary.blockchainID).Order("effect_index").Find(&effects).Error; err != nil {
		t.Fatal(err)
	}
	if len(effects) != 2 || effects[0].WalletID == nil || *effects[0].WalletID != fromWallet.walletID ||
		effects[1].WalletID == nil || *effects[1].WalletID != toWallet.walletID {
		t.Fatalf("network-scoped effects = %#v", effects)
	}
	if effects[0].Amount.String() != "-123456789012345678901.234567890123456789" ||
		effects[1].Amount.String() != "123456789012345678901.234567890123456789" {
		t.Fatalf("exact canonical amounts = %s, %s", effects[0].Amount.String(), effects[1].Amount.String())
	}
	var visibility []models.ProjectChainTransactionRole
	if err := db.Where("chain_transaction_id = ?", transaction.ID).Find(&visibility).Error; err != nil {
		t.Fatal(err)
	}
	if len(visibility) != 1 || visibility[0].Role != models.ProjectTransactionSourceDeposit {
		t.Fatalf("transaction visibility = %#v", visibility)
	}

	inactiveBatch := primary.transferBatch(t, "34", 8, "0x"+strings.Repeat("dd", 20), inactive.address, "1000000000000000000")
	if _, err := writer.Write(context.Background(), inactiveBatch); err != nil {
		t.Fatalf("write inactive-address batch: %v", err)
	}
	var inactiveEffect models.ChainEffect
	if err := db.Where("blockchain_id = ? AND address = ? AND amount > 0", primary.blockchainID, strings.ToLower(inactive.address)).
		First(&inactiveEffect).Error; err != nil {
		t.Fatal(err)
	}
	if inactiveEffect.WalletID != nil {
		t.Fatalf("inactive wallet was attributed: %s", *inactiveEffect.WalletID)
	}
}

func TestCanonicalWriterPreservesWithdrawalRoleWhenOwnershipAddsDepositRole(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := newCanonicalWriterNetwork(t, db, "writer-multi-role")
	to := "0x" + strings.Repeat("a7", 20)
	wallet := network.seedWallet(t, to, false)

	writer, err := canonical.NewWriter(db, canonical.WithAddressMode(network.blockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	batch := network.transferBatch(t, "46", 3, "0x"+strings.Repeat("b8", 20), to, "1000000000000000000")
	first, err := writer.Write(context.Background(), batch)
	if err != nil {
		t.Fatalf("write before wallet activation: %v", err)
	}
	if first.ProjectLinksCreated != 0 || first.WalletEffects != 0 {
		t.Fatalf("inactive wallet unexpectedly visible: %#v", first)
	}

	var transaction models.ChainTransaction
	if err := db.First(&transaction, "blockchain_id = ? AND tx_hash = ?", network.blockchainID, batch.Transactions[0].TxHash).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := db.Omit(clause.Associations).Create(&models.ProjectChainTransactionRole{
		ChainTransactionID: transaction.ID,
		BlockchainID:       network.blockchainID, Role: models.ProjectTransactionSourceWithdrawal,
		CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create pre-existing withdrawal role: %v", err)
	}

	addressType := "evm_hex"
	depositID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: depositID, BlockchainID: network.blockchainID,
		WalletID: &wallet.walletID, ExternalID: "writer-multi-role-" + depositID.String(),
		RequestedAddressType: addressType, ActualAddressType: &addressType, Address: &to,
		Status: models.DepositWalletStatusActive, HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts: 10, RequestedBy: "canonical-writer-test", CompletedAt: &now,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("activate deposit wallet: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: depositID, BlockchainID: network.blockchainID,
		ChainAssetID: network.assetID, AllowlistRevision: 1, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("attach requested asset: %v", err)
	}

	replay, err := writer.Write(context.Background(), batch)
	if err != nil {
		t.Fatalf("reconcile ownership after wallet activation: %v", err)
	}
	if replay.ProjectLinksCreated != 1 || replay.WalletEffects != 1 {
		t.Fatalf("ownership replay result = %#v", replay)
	}

	var roles []models.ProjectChainTransactionRole
	if err := db.Where("chain_transaction_id = ?", transaction.ID).
		Order("role").Find(&roles).Error; err != nil {
		t.Fatal(err)
	}
	if len(roles) != 2 || roles[0].Role != models.ProjectTransactionSourceDeposit ||
		roles[1].Role != models.ProjectTransactionSourceWithdrawal {
		t.Fatalf("transaction roles = %#v", roles)
	}
}

func TestCanonicalWriterReinclusionChangesOnlyProvenance(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := newCanonicalWriterNetwork(t, db, "writer-reinclusion")
	to := "0x" + strings.Repeat("aa", 20)
	network.seedWallet(t, to, true)
	writer, err := canonical.NewWriter(db, canonical.WithAddressMode(network.blockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	from := "0x" + strings.Repeat("bb", 20)
	first := network.transferBatch(t, "90", 9, from, to, "4000000000000000000")
	if _, err := writer.Write(context.Background(), first); err != nil {
		t.Fatalf("write first inclusion: %v", err)
	}
	var transaction models.ChainTransaction
	if err := db.First(&transaction, "blockchain_id = ? AND tx_hash = ?", network.blockchainID, first.Transactions[0].TxHash).Error; err != nil {
		t.Fatal(err)
	}
	var event models.ChainEvent
	if err := db.First(&event, "blockchain_id = ? AND event_key = ?", network.blockchainID, first.Transactions[0].Events[0].EventKey).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.ChainEvent{}).Where("id = ?", event.ID).
			Updates(map[string]any{"status": models.ChainEventStatusOrphaned, "updated_at": now}).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.ChainTransaction{}).Where("id = ?", transaction.ID).
			Updates(map[string]any{
				"state":              models.ChainTransactionStateReverted,
				"inclusion_block_id": nil, "inclusion_position": nil, "inclusion_block_hash": nil,
				"current_confirmation_count": int64(0), "remaining_confirmation_count": int64(14),
				"progress_percent": int16(0), "required_position": nil, "processed_position": nil,
				"confirmed_at": nil, "reverted_at": now, "updated_at": now,
			}).Error; err != nil {
			return err
		}
		return tx.Model(&models.ChainBlock{}).Where("id = ?", network.blockID).
			Updates(map[string]any{"status": models.ChainBlockStatusOrphaned, "updated_at": now}).Error
	}); err != nil {
		t.Fatalf("mark first inclusion orphaned: %v", err)
	}

	newBlockID := uuid.New()
	newBlockHash := "0x" + strings.Repeat("ef", 32)
	parentHash := "0x" + strings.Repeat("01", 32)
	if err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID: newBlockID, BlockchainID: network.blockchainID, Position: 101,
		BlockHash: &newBlockHash, ParentHash: &parentHash, BlockTime: &now,
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityProvisional,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	reincluded := network.transferBatch(t, "90", 1, from, to, "4000000000000000000")
	reincluded.Transactions[0].Block = canonical.BlockReference{ID: &newBlockID, Position: 101, Hash: newBlockHash}
	reincluded.Transactions[0].Events[0].ObservationKey = newBlockHash + ":" + reincluded.Transactions[0].Events[0].EventKey
	reincluded.Transactions[0].Events[0].EventTime = &now
	result, err := writer.Write(context.Background(), reincluded)
	if err != nil {
		t.Fatalf("write re-inclusion: %v", err)
	}
	if result.TransactionsCreated != 0 || result.EventsCreated != 0 || result.EffectsCreated != 0 || result.ObservationsCreated != 1 {
		t.Fatalf("re-inclusion result = %#v", result)
	}
	if err := db.First(&transaction, "id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateDetected || transaction.InclusionBlockID == nil ||
		*transaction.InclusionBlockID != newBlockID || transaction.InclusionPosition == nil || *transaction.InclusionPosition != 101 ||
		transaction.InclusionBlockHash == nil || *transaction.InclusionBlockHash != newBlockHash || transaction.RevertedAt != nil {
		t.Fatalf("resurrected transaction = %#v", transaction)
	}
	if err := db.First(&event, "id = ?", event.ID).Error; err != nil {
		t.Fatal(err)
	}
	if event.Status != models.ChainEventStatusCanonical || event.BlockID == nil || *event.BlockID != newBlockID ||
		event.BlockPosition == nil || *event.BlockPosition != 101 || event.BlockHash == nil || *event.BlockHash != newBlockHash {
		t.Fatalf("re-anchored event = %#v", event)
	}
	var observations []models.ChainEventObservation
	if err := db.Where("chain_event_id = ?", event.ID).Order("block_position").Find(&observations).Error; err != nil {
		t.Fatal(err)
	}
	if len(observations) != 2 || observations[0].BlockPosition != 100 || observations[1].BlockPosition != 101 ||
		string(observations[0].ContentHash) != string(observations[1].ContentHash) {
		t.Fatalf("re-inclusion observations = %#v", observations)
	}
	var conflictCount int64
	if err := db.Model(&models.ChainIngestConflict{}).Where("blockchain_id = ?", network.blockchainID).Count(&conflictCount).Error; err != nil {
		t.Fatal(err)
	}
	if conflictCount != 0 {
		t.Fatalf("provenance-only re-inclusion created %d conflicts", conflictCount)
	}
}

func TestCanonicalWriterAllowsZeroEffectEventsAndEmptyBatches(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := newCanonicalWriterNetwork(t, db, "writer-zero")
	writer, err := canonical.NewWriter(db)
	if err != nil {
		t.Fatal(err)
	}
	zeroEvent := network.transferBatch(t, "98", 2, "0x"+strings.Repeat("55", 20), "0x"+strings.Repeat("66", 20), "1")
	zeroEvent.Transactions[0].Events[0].EventKind = "evm_erc20_transfer"
	zeroEvent.Transactions[0].Events[0].Effects = nil
	result, err := writer.Write(context.Background(), zeroEvent)
	if err != nil {
		t.Fatalf("write zero-effect event: %v", err)
	}
	if result.TransactionsCreated != 1 || result.EventsCreated != 1 || result.EffectsCreated != 0 || result.ObservationsCreated != 1 {
		t.Fatalf("zero-effect result = %#v", result)
	}
	empty := canonical.Batch{
		BlockchainID: network.blockchainID, AllowlistRevision: 1,
		Source: models.ChainEventSourceIndexer, Provider: "etherscan_v2",
		Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
		ObservationMeta: []byte(`{"page":99}`), Transactions: []canonical.Transaction{},
	}
	emptyResult, err := writer.Write(context.Background(), empty)
	if err != nil {
		t.Fatalf("write empty history page: %v", err)
	}
	if emptyResult != (canonical.Result{}) {
		t.Fatalf("empty page result = %#v", emptyResult)
	}
}

// Count is the only mode: under a tag head the schema still admits, neither a payment nor an empty page is written.
func TestCanonicalWriterRefusesATagPolicyHead(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	network := newCanonicalWriterNetwork(t, db, "writer-tag")
	tagID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO confirmation_policies (id, blockchain_id, version, mode, target_phase,
		                                   created_by, change_reason, activated_at, created_at)
		VALUES (?, ?, 2, 'finalized_tag', 'finalized', 'canonical-writer-test', 'a tag head', now(), now())`,
		tagID, network.blockchainID)
	testutil.MustExec(t, db, `
		UPDATE confirmation_policy_heads SET policy_id = ?, policy_version = 2, updated_at = now()
		 WHERE blockchain_id = ?`, tagID, network.blockchainID)
	writer, err := canonical.NewWriter(db)
	if err != nil {
		t.Fatal(err)
	}
	empty := canonical.Batch{
		BlockchainID: network.blockchainID, AllowlistRevision: 1,
		Source: models.ChainEventSourceNode, Provider: "geth:test",
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityProvisional,
		ObservationMeta: []byte(`{}`), Transactions: []canonical.Transaction{},
	}
	for name, batch := range map[string]canonical.Batch{
		"a payment":     network.transferBatch(t, "97", 1, "0x"+strings.Repeat("55", 20), "0x"+strings.Repeat("66", 20), "1"),
		"an empty page": empty,
	} {
		if _, err := writer.Write(context.Background(), batch); !errors.Is(err, canonical.ErrInvalidBatch) ||
			!strings.Contains(err.Error(), "count is the only mode") {
			t.Fatalf("%s under a finalized_tag head: %v, want refused as not a count", name, err)
		}
	}
	var written int64
	if err := db.Raw(`SELECT count(*) FROM chain_transactions WHERE blockchain_id = ?`, network.blockchainID).
		Scan(&written).Error; err != nil || written != 0 {
		t.Fatalf("%d transactions written under a tag head (%v), want none", written, err)
	}
}

func TestCanonicalWriterConflictPersistsAfterMonetaryRollback(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := newCanonicalWriterNetwork(t, db, "writer-conflict")
	writer, err := canonical.NewWriter(db, canonical.WithAddressMode(network.blockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	from := "0x" + strings.Repeat("11", 20)
	to := "0x" + strings.Repeat("22", 20)
	incumbent := network.transferBatch(t, "56", 5, from, to, "2000000000000000000")
	if _, err := writer.Write(context.Background(), incumbent); err != nil {
		t.Fatalf("write incumbent: %v", err)
	}

	newBeforeConflict := network.transferBatch(t, "10", 1, from, to, "3000000000000000000")
	conflicting := network.transferBatch(t, "56", 5, from, to, "9000000000000000000")
	conflictBatch := conflicting
	conflictBatch.Transactions = append(newBeforeConflict.Transactions, conflicting.Transactions...)
	_, err = writer.Write(context.Background(), conflictBatch)
	var conflict *canonical.ContentConflictError
	if !errors.As(err, &conflict) || !errors.Is(err, canonical.ErrContentConflict) || !conflict.Persisted {
		t.Fatalf("content conflict error = %#v, %v", conflict, err)
	}

	var rolledBackTransactions int64
	if err := db.Model(&models.ChainTransaction{}).
		Where("blockchain_id = ? AND tx_hash = ?", network.blockchainID, newBeforeConflict.Transactions[0].TxHash).
		Count(&rolledBackTransactions).Error; err != nil {
		t.Fatal(err)
	}
	if rolledBackTransactions != 0 {
		t.Fatalf("pre-conflict transaction survived rollback: %d", rolledBackTransactions)
	}
	var rolledBackEvents int64
	if err := db.Model(&models.ChainEvent{}).
		Where("blockchain_id = ? AND event_key = ?", network.blockchainID, newBeforeConflict.Transactions[0].Events[0].EventKey).
		Count(&rolledBackEvents).Error; err != nil {
		t.Fatal(err)
	}
	if rolledBackEvents != 0 {
		t.Fatalf("pre-conflict event survived rollback: %d", rolledBackEvents)
	}

	var storedCredit models.ChainEffect
	if err := db.Where("blockchain_id = ? AND event_id IN (?) AND amount > 0", network.blockchainID,
		db.Model(&models.ChainEvent{}).Select("id").Where("event_key = ?", incumbent.Transactions[0].Events[0].EventKey)).
		First(&storedCredit).Error; err != nil {
		t.Fatal(err)
	}
	if storedCredit.RawAmount != "2000000000000000000" || storedCredit.Amount.String() != "2" {
		t.Fatalf("incumbent monetary effect changed: %#v", storedCredit)
	}
	var conflicts []models.ChainIngestConflict
	if err := db.Where("blockchain_id = ? AND event_key = ?", network.blockchainID, incumbent.Transactions[0].Events[0].EventKey).
		Find(&conflicts).Error; err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 1 || conflicts[0].Status != models.ChainIngestConflictStatusOpen ||
		string(conflicts[0].IncumbentContentHash) == string(conflicts[0].ObservedContentHash) {
		t.Fatalf("durable conflict evidence = %#v", conflicts)
	}
}

func TestCanonicalWriterWriteTxParticipatesInOuterRollback(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := newCanonicalWriterNetwork(t, db, "writer-outer-rollback")
	writer, err := canonical.NewWriter(db)
	if err != nil {
		t.Fatal(err)
	}
	batch := network.transferBatch(t, "78", 1, "0x"+strings.Repeat("33", 20), "0x"+strings.Repeat("44", 20), "1")
	wantRollback := errors.New("rollback scanner checkpoint")
	err = db.Transaction(func(tx *gorm.DB) error {
		result, writeErr := writer.WriteTx(context.Background(), tx, batch)
		if writeErr != nil {
			return writeErr
		}
		if result.EventsCreated != 1 || result.EffectsCreated != 2 {
			t.Fatalf("transaction-bound result = %#v", result)
		}
		return wantRollback
	})
	if !errors.Is(err, wantRollback) {
		t.Fatalf("outer rollback error = %v", err)
	}
	var count int64
	if err := db.Model(&models.ChainEvent{}).Where("blockchain_id = ?", network.blockchainID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("WriteTx committed independently: %d events", count)
	}
}
