package canonicaltest

import (
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Network struct {
	DB           *gorm.DB
	BlockchainID uuid.UUID
	AssetID      uuid.UUID
	BlockID      uuid.UUID
	BlockHash    string
	PolicyID     uuid.UUID
}

type Wallet struct {
	WalletID uuid.UUID
	Address  string
}

func NewNetwork(t *testing.T, db *gorm.DB, prefix string) Network {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	coinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: prefix + "-coin-" + uuid.NewString(), Name: prefix + " coin", Symbol: "CW",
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
		BlockchainID: blockchainID, Revision: 1, Manifest: manifest,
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
		RegisteredRevision: 1, CreatedAt: now,
		State: models.ChainAssetStateActive, DepositEnabled: true, WithdrawEnabled: true,
		VerifiedPosition: new(int64(1)), Verification: datatypes.JSON([]byte(`{"test":true}`)), UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer asset: %v", err)
	}
	policyID := uuid.New()
	required := int64(14)
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicy{
		ID: policyID, BlockchainID: blockchainID, Version: 1,
		RequiredConfirmationCount: &required,
		CreatedBy:                 "canonical-writer-test", ChangeReason: "fourteen confirmations",
		ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer policy: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicyHead{
		BlockchainID: blockchainID, PolicyID: policyID, PolicyVersion: 1,
		CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer policy head: %v", err)
	}
	blockID := uuid.New()
	blockHash := "0x" + strings.Repeat("ab", 32)
	parentHash := "0x" + strings.Repeat("cd", 32)
	if err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID: blockID, BlockchainID: blockchainID, Position: 100,
		BlockHash: &blockHash, ParentHash: &parentHash, BlockTime: &now,
		Status:   models.ChainBlockStatusCanonical,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer block: %v", err)
	}
	return Network{
		DB: db, BlockchainID: blockchainID, AssetID: assetID,
		BlockID: blockID, BlockHash: blockHash, PolicyID: policyID,
	}
}

func (network Network) SeedWallet(
	t *testing.T,
	address string,
	active bool,
) Wallet {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	// One custody root per network: a root per wallet would model a rotated seed, which the schema forbids.
	var root struct {
		MetaID uuid.UUID `gorm:"column:id"`
		Next   int       `gorm:"column:next_index"`
	}
	if err := network.DB.Raw(`
		SELECT meta.id,
		       COALESCE((SELECT MAX(w.derivation_index) + 1 FROM wallets w WHERE w.meta_id = meta.id), 1)
		           AS next_index
		  FROM wallet_meta meta
		 WHERE meta.blockchain_id = ?
	`, network.BlockchainID).Scan(&root).Error; err != nil {
		t.Fatalf("load custody root: %v", err)
	}
	if root.MetaID == uuid.Nil {
		root.MetaID, root.Next = uuid.New(), 1
		testutil.SeedCustodyRoot(t, network.DB, root.MetaID, network.BlockchainID, address)
	}
	walletID := uuid.New()
	if err := network.DB.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: root.MetaID, DerivationIndex: uint32(root.Next),
		DerivationPath: fmt.Sprintf("m/44'/60'/0'/0/%d", root.Next),
		CreatedAt:      now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer wallet: %v", err)
	}
	if !active {
		return Wallet{WalletID: walletID, Address: address}
	}
	depositID := uuid.New()
	addressType := "evm_hex"
	if err := network.DB.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: depositID, BlockchainID: network.BlockchainID,
		WalletID: &walletID, ExternalID: "canonical-writer-" + depositID.String(),
		ActualAddressType: &addressType, Address: &address,
		Status: models.DepositWalletStatusActive, HistorySyncStatus: models.DepositHistorySyncStatusPending,
		RequestedBy: "canonical-writer-test",
		CreatedAt:   now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed active canonical writer deposit wallet: %v", err)
	}
	if err := network.DB.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: depositID, BlockchainID: network.BlockchainID,
		ChainAssetID: network.AssetID, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed canonical writer requested asset: %v", err)
	}
	return Wallet{WalletID: walletID, Address: address}
}

func (network Network) TransferBatch(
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
		BlockchainID: network.BlockchainID, AllowlistRevision: 1,
		Source: models.ChainEventSourceNode, Provider: "geth:test",
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityProvisional,
		ObservedAt:      time.Now().UTC().Truncate(time.Microsecond),
		ObservationMeta: []byte(`{"rpc":"eth_getBlockByNumber","attempt":1}`),
		Transactions: []canonical.Transaction{{
			TxHash:           txHash,
			Block:            canonical.BlockReference{ID: &network.BlockID, Position: 100, Hash: network.BlockHash},
			TransactionIndex: transactionIndex, SenderAddress: &from, RecipientAddress: &to,
			Succeeded: &succeeded, Metadata: []byte(`{"type":"legacy","nonce":7}`),
			Events: []canonical.Event{{
				EventKey: eventKey, TxID: txHash, EventKind: "evm_native_transfer",
				ObservationKey: network.BlockHash + ":" + eventKey,
				EventTime:      &eventTime, Metadata: []byte(`{"path":"root"}`),
				Effects: []canonical.Effect{
					{
						EffectKey: "from:" + strings.ToLower(from), EffectIndex: 0,
						ChainAssetID: network.AssetID, Address: from, Amount: amount.Neg(),
						RawAmount: "-" + units.String(), Kind: models.ChainEffectKindBalanceDelta,
						Metadata: []byte(`{"side":"debit"}`),
					},
					{
						EffectKey: "to:" + strings.ToLower(to), EffectIndex: 1,
						ChainAssetID: network.AssetID, Address: to, Amount: amount,
						RawAmount: units.String(), Kind: models.ChainEffectKindBalanceDelta,
						Metadata: []byte(`{"side":"credit"}`),
					},
				},
			}},
		}},
	}
}
