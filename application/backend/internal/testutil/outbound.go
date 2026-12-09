package testutil

import (
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type OutboundAssetFixture struct {
	BlockchainID  uuid.UUID
	NativeAssetID uuid.UUID
	TokenAssetID  uuid.UUID
}

func SeedOutboundAssetFixture(t *testing.T, db *gorm.DB) OutboundAssetFixture {
	t.Helper()
	return SeedOutboundAssetFixtureNamed(t, db, "evm-8453", "eip155")
}

// The network under any chain code, with a runtime identity in namespace unless it is empty.
func SeedOutboundAssetFixtureNamed(t *testing.T, db *gorm.DB, code, namespace string) OutboundAssetFixture {
	t.Helper()

	nativeCoinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: nativeCoinID, Code: "outbound-native-" + uuid.NewString(), Name: "Outbound ETH",
		Symbol: "OETH",
	}).Error; err != nil {
		t.Fatalf("seed outbound native coin: %v", err)
	}
	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: code, Name: "Outbound dynamic EVM", Symbol: "OETH",
		NativeCoinID: &nativeCoinID, IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed outbound EVM chain: %v", err)
	}
	blockchainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "Outbound EVM Test", Symbol: "OETH",
		Network: models.BlockchainNetwork("OUTBOUND_TEST"),
	}).Error; err != nil {
		t.Fatalf("seed outbound EVM network: %v", err)
	}
	if namespace != "" {
		SeedRuntimeIdentity(t, db, blockchainID, namespace, "8453")
	}
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID,
		Revision:     1,
		Manifest:     datatypes.JSON([]byte(`[]`)),
		ContentHash:  "sha256:outbound-" + blockchainID.String(),
		CreatedBy:    "outbound-safety-test",
		ActivatedAt:  time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("seed outbound allowlist: %v", err)
	}

	nativeDecimals := 18
	nativeAssetID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: nativeAssetID, CoinID: nativeCoinID, BlockchainID: blockchainID,
		AssetKey: "native", Standard: models.AssetStandardNative,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &nativeDecimals,
		Identity: datatypes.JSON([]byte(`{"kind":"native"}`)), RegisteredRevision: 1,
		State: models.ChainAssetStateActive, DepositEnabled: true, WithdrawEnabled: true,
		VerifiedPosition: new(int64(1)), Verification: datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("seed outbound native asset: %v", err)
	}

	tokenCoinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: tokenCoinID, Code: "outbound-token-" + uuid.NewString(), Name: "Outbound USD",
		Symbol: "OUSD",
	}).Error; err != nil {
		t.Fatalf("seed outbound token coin: %v", err)
	}
	tokenDecimals := 6
	tokenAssetID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: tokenAssetID, CoinID: tokenCoinID, BlockchainID: blockchainID,
		AssetKey:    "evm:erc20:0x1111111111111111111111111111111111111111",
		Standard:    models.AssetStandardEVMERC20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &tokenDecimals,
		Identity:           datatypes.JSON([]byte(`{"contract_address":"0x1111111111111111111111111111111111111111"}`)),
		RegisteredRevision: 1,
		State:              models.ChainAssetStateActive, DepositEnabled: true, WithdrawEnabled: true,
		VerifiedPosition: new(int64(1)), Verification: datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("seed outbound token asset: %v", err)
	}
	SeedHealthyOutboundCheckpoint(t, db, blockchainID)
	return OutboundAssetFixture{
		BlockchainID:  blockchainID,
		NativeAssetID: nativeAssetID,
		TokenAssetID:  tokenAssetID,
	}
}

// The network's runtime identity, which names its family; the database stamps it, as provisioning's write does.
func SeedRuntimeIdentity(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, namespace, reference string) {
	t.Helper()
	if err := db.Exec(`
		INSERT INTO chain_runtime_identities (
			blockchain_id, namespace, reference, activated_at, created_by, change_reason
		) VALUES (?, ?, ?, now(), 'repositories-test', 'test fixture')`,
		blockchainID, namespace, reference).Error; err != nil {
		t.Fatalf("seed the %s runtime identity: %v", namespace, err)
	}
}

func SeedHealthyOutboundCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	return SeedHealthyCheckpoint(t, db, blockchainID, "live:evm:canonical:v1")
}

// The stream's checkpoint as a successful scan leaves it, at the network's newest revision; Tron spells hashes bare.
func SeedHealthyCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, stream string) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	position, lag := int64(0), int64(0)
	hash := "0x" + strings.Repeat("1", 64)
	if stream == "live:tron:canonical:v1" {
		hash = strings.Repeat("1", 64)
	}
	var revision int64
	if err := db.Raw(`SELECT COALESCE(max(revision), 1) FROM asset_allowlist_revisions WHERE blockchain_id = ?`,
		blockchainID).Scan(&revision).Error; err != nil {
		t.Fatalf("read the network's revision: %v", err)
	}
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: blockchainID, Position: position,
		BlockHash: &hash, Status: models.ChainBlockStatusCanonical,
		Metadata:  datatypes.JSON([]byte(`{"checkpoint_fixture":true}`)),
		CreatedAt: now, UpdatedAt: now,
		ParentHash: new("fixture-parent"), BlockTime: new(time.Now().UTC()),
	}
	if err := db.Omit(clause.Associations).Create(&block).Error; err != nil {
		t.Fatalf("seed outbound checkpoint block: %v", err)
	}
	checkpoint := models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: blockchainID, Stream: stream,
		NextPosition: position + 1, LastBlockID: &block.ID, LastBlockHash: &hash,
		AllowlistRevision: revision, Version: 1,
		ObservedPosition: &position, ObservedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&checkpoint).Error; err != nil {
		t.Fatalf("seed outbound checkpoint: %v", err)
	}
	return checkpoint.ID
}

func CreateOutboundAccount(
	t *testing.T,
	db *gorm.DB,
	fixture OutboundAssetFixture,
	assetID uuid.UUID,
) models.LedgerAccount {
	t.Helper()
	account := models.LedgerAccount{
		ID:           uuid.New(),
		BlockchainID: fixture.BlockchainID, ChainAssetID: assetID,
		Status:   models.LedgerAccountStatusActive,
		Metadata: datatypes.JSON([]byte(`{"test":true}`)),
	}
	if err := db.Omit(clause.Associations).Create(&account).Error; err != nil {
		t.Fatalf("create ledger account: %v", err)
	}
	return account
}

func CreateOutboundAudit(t *testing.T, db *gorm.DB, action string) uuid.UUID {
	t.Helper()
	now := time.Now().UTC()
	audit := models.AuditEvent{
		ID:        uuid.New(),
		ActorType: models.AuditActorTypeAdminUser, ActorID: "operator@example.test",
		Action: action, TargetType: "ledger_account", TargetID: uuid.NewString(),
		Metadata: datatypes.JSON([]byte(`{"safe":true}`)), OccurredAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&audit).Error; err != nil {
		t.Fatalf("create outbound audit event: %v", err)
	}
	return audit.ID
}

func CreditOutboundAccount(
	t *testing.T,
	db *gorm.DB,
	account models.LedgerAccount,
	amount ledger.ExactAmount,
) models.LedgerPosting {
	t.Helper()
	now := time.Now().UTC()
	auditID := CreateOutboundAudit(t, db, "outbound.balance.adjustment")
	posting := models.LedgerPosting{
		ID: uuid.New(), LedgerAccountID: account.ID,
		BlockchainID: account.BlockchainID,
		ChainAssetID: account.ChainAssetID,
		Direction:    models.LedgerPostingDirectionCredit,
		Amount:       amount,
		Role:         models.LedgerPostingRoleAdjustment,
		SourceType:   models.LedgerPostingSourceOperatorAdjustment,
		AuditEventID: &auditID, CreatedBy: "operator@example.test", EffectiveAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&posting).Error; err != nil {
		t.Fatalf("credit outbound account: %v", err)
	}
	return posting
}

func CreateOutboundWithdrawal(
	t *testing.T,
	db *gorm.DB,
	fixture OutboundAssetFixture,
	assetID uuid.UUID,
	amount string,
) models.Withdrawal {
	t.Helper()
	now := time.Now().UTC()
	exact := MustParseExactAmount(amount)
	withdrawal := models.Withdrawal{
		ExternalID:   NewExternalID(),
		ID:           uuid.New(),
		BlockchainID: fixture.BlockchainID, ChainAssetID: assetID,
		Amount:             exact,
		DestinationType:    models.WithdrawalDestinationAddress,
		DestinationAddress: "0x52908400098527886e0f7030069857d2e4169ee7",
		FeePolicy:          models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusQueued,
		MaxAttempts: 10, NextAttemptAt: &now, RequestedBy: "outbound-safety-test",
	}
	if err := db.Omit(clause.Associations).Create(&withdrawal).Error; err != nil {
		t.Fatalf("create outbound withdrawal: %v", err)
	}
	return withdrawal
}

func ClaimOutboundWithdrawal(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, owner string) int64 {
	t.Helper()
	now := time.Now().UTC()
	result := db.Exec(`
		UPDATE withdrawals
		   SET status = 'signing',
		       attempt_count = attempt_count + 1,
		       next_attempt_at = NULL,
		       last_attempt_at = ?,
		       lease_owner = ?,
		       lease_acquired_at = ?,
		       lease_expires_at = ?,
		       lease_fencing_token = lease_fencing_token + 1,
		       updated_at = ?
		 WHERE id = ?
	`, now, owner, now, now.Add(5*time.Minute), now, withdrawalID)
	if result.Error != nil {
		t.Fatalf("claim outbound withdrawal: %v", result.Error)
	}
	if result.RowsAffected != 1 {
		t.Fatalf("claim outbound withdrawal affected %d rows", result.RowsAffected)
	}
	var lease OutboundWithdrawalLease
	if err := db.First(&lease, "id = ?", withdrawalID).Error; err != nil {
		t.Fatalf("reload outbound withdrawal lease: %v", err)
	}
	return lease.LeaseFencingToken
}

func NewOutboundReservation(
	account models.LedgerAccount,
	withdrawal models.Withdrawal,
	purpose models.WithdrawalReservationPurpose,
	amount string,
	fence int64,
	owner string,
) WithdrawalReservation {
	exact := MustParseExactAmount(amount)
	return WithdrawalReservation{
		ID: uuid.New(), WithdrawalID: withdrawal.ID,
		LedgerAccountID: account.ID,
		BlockchainID:    account.BlockchainID, ChainAssetID: account.ChainAssetID,
		Purpose: purpose, Generation: 1, Amount: exact,
		Status:                 models.WithdrawalReservationStatusActive,
		WithdrawalFencingToken: fence, ReservationToken: uuid.New(), ReservedBy: owner,
	}
}

func (fixture OutboundAssetFixture) Credit(t *testing.T, db *gorm.DB, assetID uuid.UUID, amount string) {
	t.Helper()
	CreditOutboundAccount(t, db, CreateOutboundAccount(t, db, fixture, assetID),
		MustParseExactAmount(amount))
}

type WithdrawalReservation struct {
	ID                     uuid.UUID `gorm:"type:uuid;primaryKey"`
	WithdrawalID           uuid.UUID `gorm:"type:uuid"`
	LedgerAccountID        uuid.UUID `gorm:"type:uuid"`
	BlockchainID           uuid.UUID `gorm:"type:uuid"`
	ChainAssetID           uuid.UUID `gorm:"type:uuid"`
	Purpose                models.WithdrawalReservationPurpose
	Generation             int64
	Amount                 ledger.ExactAmount `gorm:"type:numeric;not null"`
	Status                 models.WithdrawalReservationStatus
	WithdrawalFencingToken int64
	ReservationToken       uuid.UUID `gorm:"type:uuid"`
	ReservedBy             string
	SettlementPostingID    *uuid.UUID
	ReleaseReasonCode      *string
	ReleasedBy             *string
	TerminalAt             *time.Time
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

func (WithdrawalReservation) TableName() string { return "withdrawal_reservations" }

type OutboundWithdrawalLease struct {
	ID                uuid.UUID `gorm:"type:uuid;primaryKey"`
	Status            models.WithdrawalStatus
	LeaseOwner        *string
	LeaseAcquiredAt   *time.Time
	LeaseExpiresAt    *time.Time
	LeaseFencingToken int64
	UpdatedAt         time.Time
}

func (OutboundWithdrawalLease) TableName() string { return "withdrawals" }

const OutboundSettlementSigner = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func SeedExhaustibleWithdrawal(
	t *testing.T, db *gorm.DB, fixture OutboundAssetFixture, attempts, maxAttempts int,
) uuid.UUID {
	t.Helper()
	withdrawalID := uuid.New()
	if err := db.Exec(`
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id,
			amount, destination_type, destination_address,
			fee_policy, status, attempt_count, max_attempts, next_attempt_at,
			requested_by, created_at, updated_at, external_id
		) VALUES (
			?, ?, ?, 1, 'address', 'destination-address',
			'normal', 'queued', ?, ?, clock_timestamp() - interval '1 minute',
			'reaper-test', now(), now(), gen_random_uuid()::text
		)
	`, withdrawalID, fixture.BlockchainID,
		fixture.NativeAssetID, attempts, maxAttempts).Error; err != nil {
		t.Fatalf("seed withdrawal: %v", err)
	}
	return withdrawalID
}

func WithdrawalStatus(t *testing.T, db *gorm.DB, id uuid.UUID) string {
	t.Helper()
	var status string
	if err := db.Raw(`SELECT status FROM withdrawals WHERE id = ?`, id).
		Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	return status
}

// BSC testnet's count policy on the re-acceptance stack.
const DrainRequired = 12

func SeedDrainPolicy(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	required := int64(DrainRequired)
	policy := models.ConfirmationPolicy{
		ID: uuid.New(), BlockchainID: blockchainID, Version: 1,
		RequiredConfirmationCount: &required,
		CreatedBy:                 "drain-test", ChangeReason: "BSC count policy", ActivatedAt: now, CreatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&policy).Error; err != nil {
		t.Fatalf("create the drain policy: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicyHead{
		BlockchainID: blockchainID, PolicyID: policy.ID, PolicyVersion: 1,
		CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create the drain policy head: %v", err)
	}
	return policy.ID
}
