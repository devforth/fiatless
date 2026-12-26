package repositories_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const externalBitcoinSignetP2WPKH = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"

// The count head provisioning writes before a network runs, without which listNetworks does not list it.
func seedCountHead(t *testing.T, db *gorm.DB, networkID uuid.UUID, required int64) {
	t.Helper()
	policyID := uuid.New()
	testutil.CreateConfirmationPolicy(t, db, policyID, networkID, 1, &required)
	now := time.Now().UTC()
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicyHead{
		BlockchainID: networkID, PolicyID: policyID, PolicyVersion: 1,
		CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create the confirmation head: %v", err)
	}
}

func debitOutboundAdjustment(
	t *testing.T,
	db *gorm.DB,
	account models.LedgerAccount,
	amount string,
) models.LedgerPosting {
	t.Helper()
	now := time.Now().UTC()
	exact := testutil.MustParseExactAmount(amount)
	auditID := testutil.CreateOutboundAudit(t, db, "outbound.balance.debit")
	posting := models.LedgerPosting{
		ID: uuid.New(), LedgerAccountID: account.ID,
		BlockchainID: account.BlockchainID,
		ChainAssetID: account.ChainAssetID,
		Direction:    models.LedgerPostingDirectionDebit,
		Amount:       exact,
		Role:         models.LedgerPostingRoleAdjustment,
		SourceType:   models.LedgerPostingSourceOperatorAdjustment,
		AuditEventID: &auditID, CreatedBy: "external-balance-test", EffectiveAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&posting).Error; err != nil {
		t.Fatalf("debit outbound account: %v", err)
	}
	return posting
}

func TestConcurrentCreatesOfOneCustomerIssueOneAddress(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", new(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, testutil.RuntimeRoleDB(t, db), fixture.NetworkID)
	params := repositories.CreateDepositWalletParams{
		NetworkID: fixture.NetworkID, ExternalID: "order-48291", RequestedBy: "bootstrap-key",
	}

	const callers = 12
	responses := make(chan repositories.StoredCommandResponse, callers)
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			response, err := store.CreateDepositWallet(context.Background(), params)
			responses <- response
			errs <- err
		})
	}
	wg.Wait()
	close(responses)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent wallet command: %v", err)
		}
	}

	var resourceID uuid.UUID
	fresh := 0
	for response := range responses {
		if response.StatusCode != map[bool]int{false: 201, true: 200}[response.Replayed] || response.Headers["Location"] == "" {
			t.Fatalf("wallet response = %#v", response)
		}
		if resourceID == uuid.Nil {
			resourceID = response.ResourceID
		} else if response.ResourceID != resourceID {
			t.Fatalf("one customer got wallets %s and %s", resourceID, response.ResourceID)
		}
		if !response.Replayed {
			fresh++
		}
		var body struct {
			Address string   `json:"address"`
			Assets  []string `json:"assets"`
		}
		if err := json.Unmarshal(response.Body, &body); err != nil {
			t.Fatalf("decode wallet response: %v", err)
		}
		if body.Address == "" || len(body.Assets) != 1 || body.Assets[0] == "" {
			t.Fatalf("wallet response body = %#v", body)
		}
	}
	if fresh != 1 {
		t.Fatalf("%d creates answered as the first, want 1", fresh)
	}

	for table, want := range map[string]int64{
		"deposit_wallets": 1,
		"outbox_events":   0,
		// The custody root and the one address it issued: replays reserve no index.
		"wallets": 1,
	} {
		var got int64
		if err := db.Table(table).Count(&got).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if got != want {
			t.Fatalf("%s rows = %d, want %d", table, got, want)
		}
	}

	wallet, err := store.GetDepositWallet(context.Background(), resourceID)
	if err != nil {
		t.Fatalf("get the created wallet: %v", err)
	}
	if wallet.Address == "" || len(wallet.Assets) != 1 {
		t.Fatalf("created wallet = %#v", wallet)
	}
	transactions, err := store.ListTransactions(
		context.Background(),
		repositories.TransactionListQuery{WalletID: &resourceID, Limit: 10},
	)
	if err != nil || len(transactions) != 0 {
		t.Fatalf("new wallet transaction page = %#v, %v", transactions, err)
	}
}

func TestExternalAPILedgerBalancesUseTheExactLedgerAndOnlyActiveHolds(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	store := repositoriestest.NewExternalStore(t, db, fixture.BlockchainID)
	testutil.SeedDepositWallet(t, db, fixture.BlockchainID, "balance")

	tokenAccount := testutil.CreateOutboundAccount(t, db, fixture, fixture.TokenAssetID)
	testutil.CreditOutboundAccount(t, db, tokenAccount, testutil.MustParseExactAmount("100.123456"))
	debitOutboundAdjustment(t, db, tokenAccount, "10")

	const activeOwner = "external-balance-active"
	activeWithdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "25.123456")
	activeFence := testutil.ClaimOutboundWithdrawal(t, db, activeWithdrawal.ID, activeOwner)
	active := testutil.NewOutboundReservation(
		tokenAccount, activeWithdrawal, models.WithdrawalReservationPurposePrincipal,
		"25.123456", activeFence, activeOwner,
	)
	if err := db.Omit(clause.Associations).Create(&active).Error; err != nil {
		t.Fatalf("create active balance hold: %v", err)
	}

	const releasedOwner = "external-balance-released"
	releasedWithdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "5")
	releasedFence := testutil.ClaimOutboundWithdrawal(t, db, releasedWithdrawal.ID, releasedOwner)
	released := testutil.NewOutboundReservation(
		tokenAccount, releasedWithdrawal, models.WithdrawalReservationPurposePrincipal,
		"5", releasedFence, releasedOwner,
	)
	if err := db.Omit(clause.Associations).Create(&released).Error; err != nil {
		t.Fatalf("create balance hold to release: %v", err)
	}
	releasedAt := time.Now().UTC()
	if err := db.Model(&testutil.WithdrawalReservation{}).Where("id = ?", released.ID).Updates(map[string]any{
		"status":              models.WithdrawalReservationStatusReleased,
		"release_reason_code": "request_cancelled",
		"released_by":         releasedOwner,
		"terminal_at":         releasedAt,
		"updated_at":          releasedAt,
	}).Error; err != nil {
		t.Fatalf("release balance hold: %v", err)
	}

	testutil.SeedChargedPrincipal(t, db, testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "4").ID)

	records, err := store.GetLedgerBalances(
		context.Background(), fixture.BlockchainID,
	)
	if err != nil {
		t.Fatalf("read exact ledger balances: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("balance rows = %#v, want requested native zero plus token", records)
	}
	if records[0].ChainAssetID.String() > records[1].ChainAssetID.String() {
		t.Fatalf("balance rows are not ordered by asset UUID: %#v", records)
	}
	byAsset := make(map[uuid.UUID]repositories.ExternalLedgerBalanceRecord, len(records))
	for _, record := range records {
		if record.NetworkID != fixture.BlockchainID {
			t.Fatalf("balance network = %s, want %s", record.NetworkID, fixture.BlockchainID)
		}
		byAsset[record.ChainAssetID] = record
	}
	native := byAsset[fixture.NativeAssetID]
	if native.Confirmed.String() != "0" || native.Held.String() != "0" || native.Available.String() != "0" {
		t.Fatalf("requested zero native balance = %#v", native)
	}
	token := byAsset[fixture.TokenAssetID]
	if token.Confirmed.String() != "86.123456" || token.Held.String() != "25.123456" ||
		token.Available.String() != "61" {
		t.Fatalf("token confirmed/held/available = %s/%s/%s, want 86.123456/25.123456/61",
			token.Confirmed.String(), token.Held.String(), token.Available.String())
	}

	otherNetwork := testutil.SeedExternalAssetFixture(t, db, "bitcoin", new(8), ledger.AmountModelAtomicInteger)
	emptyRecords, err := store.GetLedgerBalances(
		context.Background(), otherNetwork.NetworkID,
	)
	if err != nil || len(emptyRecords) != 0 {
		t.Fatalf("unused network balances = %#v, err=%v", emptyRecords, err)
	}

	if _, err := store.GetLedgerBalances(
		context.Background(), uuid.New(),
	); !errors.Is(err, repositories.ErrExternalAPIInvalid) {
		t.Fatalf("unknown network balance error = %v", err)
	}
}

func TestExternalAPIWithdrawalDerivesNetworkAndPreservesExactAmount(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", new(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	amount := testutil.MustParseExactAmount("1.23000000")

	response, err := store.CreateQueuedWithdrawal(context.Background(), repositories.CreateWithdrawalParams{
		ExternalID: testutil.NewExternalID(),
		AssetID:    fixture.AssetID, Amount: amount,
		DestinationAddress: strings.ToUpper(externalBitcoinSignetP2WPKH),
		FeePolicy:          "normal", RequestedBy: "bootstrap-key",
	})
	if err != nil {
		t.Fatalf("create queued withdrawal: %v", err)
	}
	if response.StatusCode != 202 || response.Headers["Location"] != "/api/v1/payouts/"+response.ResourceID.String() {
		t.Fatalf("withdrawal response = %#v", response)
	}
	var body struct {
		NetworkID uuid.UUID `json:"network_id"`
		Amount    string    `json:"amount"`
	}
	if err := json.Unmarshal(response.Body, &body); err != nil {
		t.Fatalf("decode withdrawal response: %v", err)
	}
	if body.NetworkID != fixture.NetworkID || body.Amount != "1.23" {
		t.Fatalf("withdrawal body = %#v", body)
	}

	withdrawal, err := store.GetWithdrawal(context.Background(), response.ResourceID)
	if err != nil {
		t.Fatalf("get withdrawal: %v", err)
	}
	if withdrawal.NetworkID != fixture.NetworkID || withdrawal.Amount.String() != "1.23" ||
		withdrawal.DestinationAddress != externalBitcoinSignetP2WPKH || withdrawal.Transaction != nil {
		t.Fatalf("stored withdrawal = %#v", withdrawal)
	}
	if _, err := store.CreateQueuedWithdrawal(context.Background(), repositories.CreateWithdrawalParams{
		ExternalID: testutil.NewExternalID(),
		AssetID:    fixture.AssetID, Amount: testutil.MustParseExactAmount("0.000000001"),
		DestinationAddress: externalBitcoinSignetP2WPKH,
		FeePolicy:          "normal", RequestedBy: "bootstrap-key",
	}); !errors.Is(err, repositories.ErrAmountPrecision) {
		t.Fatalf("excess precision error = %v", err)
	}
}

func TestExternalAPIInvalidDestinationCreatesNoDurableCommandArtifacts(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", new(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)

	tables := []string{"withdrawals", "outbox_events"}
	before := make(map[string]int64, len(tables))
	for _, table := range tables {
		var count int64
		if err := db.Table(table).Count(&count).Error; err != nil {
			t.Fatalf("count %s before invalid withdrawal: %v", table, err)
		}
		before[table] = count
	}

	_, err := store.CreateQueuedWithdrawal(
		context.Background(),
		repositories.CreateWithdrawalParams{
			ExternalID: testutil.NewExternalID(),
			AssetID:    fixture.AssetID, Amount: testutil.MustParseExactAmount("1"),
			DestinationAddress: "bc1p-not-a-valid-address",
			FeePolicy:          "normal", RequestedBy: "bootstrap-key",
		},
	)
	if !errors.Is(err, repositories.ErrExternalAPIInvalid) {
		t.Fatalf("invalid destination error = %v", err)
	}
	for _, table := range tables {
		var after int64
		if err := db.Table(table).Count(&after).Error; err != nil {
			t.Fatalf("count %s after invalid withdrawal: %v", table, err)
		}
		if after != before[table] {
			t.Fatalf("%s rows changed from %d to %d", table, before[table], after)
		}
	}
}

func TestExternalAPIFailureProjectionUsesOnlySafeStructuredFields(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", new(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	now := time.Now().UTC().Truncate(time.Microsecond)
	rawError := "rpc response contained secret provider credentials"
	withdrawalCode := "withdrawal_signing_failed"
	withdrawalMessage := "withdrawal could not be signed"

	failedWithdrawal := models.Withdrawal{
		ExternalID: testutil.NewExternalID(),
		ID:         uuid.New(), BlockchainID: fixture.NetworkID,
		ChainAssetID:    fixture.AssetID,
		Amount:          testutil.MustParseExactAmount("1"),
		DestinationType: models.WithdrawalDestinationAddress, DestinationAddress: "bc1psafefailure",
		FeePolicy: models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusFailed,
		MaxAttempts: 10, LastError: &rawError, LastErrorAt: &now,
		FailureCode: &withdrawalCode, FailureMessage: &withdrawalMessage,
		RequestedBy: "safe-failure-test", CompletedAt: &now, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&failedWithdrawal).Error; err != nil {
		t.Fatalf("create failed withdrawal: %v", err)
	}
	withdrawal, err := store.GetWithdrawal(context.Background(), failedWithdrawal.ID)
	if err != nil {
		t.Fatalf("get failed withdrawal: %v", err)
	}
	if withdrawal.Failure == nil || withdrawal.Failure.Code != withdrawalCode ||
		withdrawal.Failure.Message != withdrawalMessage {
		t.Fatalf("safe withdrawal failure projection = %#v", withdrawal)
	}
}

func TestExternalAPIStablePaginationAndLedgerTransactionReads(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", new(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)

	policyID := uuid.New()
	required := int64(19)
	testutil.CreateConfirmationPolicy(t, db, policyID, fixture.NetworkID, 1, &required)
	createdAt := time.Now().UTC().Truncate(time.Microsecond)
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	for i, id := range ids {
		transaction := testutil.NewDetectedCountTransaction(fixture.NetworkID, policyID, 1, required, fmt.Sprintf("page-hash-%d", i))
		transaction.ID = id
		transaction.CreatedAt = createdAt
		transaction.UpdatedAt = createdAt
		transaction.ConfirmationCalculatedAt = createdAt
		if err := db.Omit(clause.Associations).Create(&transaction).Error; err != nil {
			t.Fatalf("create paged transaction: %v", err)
		}
		if err := db.Omit(clause.Associations).Create(&models.LedgerChainTransactionRole{
			ChainTransactionID: id,
			BlockchainID:       fixture.NetworkID, Role: models.LedgerTransactionSourceDeposit,
			CreatedAt: createdAt,
		}).Error; err != nil {
			t.Fatalf("create paged visibility: %v", err)
		}
	}

	first, err := store.ListTransactions(context.Background(), repositories.TransactionListQuery{Limit: 2})
	if err != nil {
		t.Fatalf("list first transaction page: %v", err)
	}
	if len(first) != 2 || first[0].ID.String() < first[1].ID.String() {
		t.Fatalf("first transaction page order = %#v", first)
	}
	second, err := store.ListTransactions(context.Background(), repositories.TransactionListQuery{
		Cursor: &repositories.PageCursor{CreatedAt: first[1].CreatedAt, ID: first[1].ID}, Limit: 2,
	})
	if err != nil {
		t.Fatalf("list second transaction page: %v", err)
	}
	if len(second) != 1 || second[0].ID == first[0].ID || second[0].ID == first[1].ID {
		t.Fatalf("second transaction page = %#v", second)
	}
	transaction, err := store.GetTransaction(context.Background(), first[0].ID)
	if err != nil || transaction.RequiredConfirmationCount == nil || *transaction.RequiredConfirmationCount != 19 {
		t.Fatalf("get persisted confirmation snapshot = %#v, %v", transaction, err)
	}
}

func TestExternalAPITransactionRolesAreAdditiveAndDuplicateFree(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "evm-roles", new(18), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)

	policyID := uuid.New()
	required := int64(12)
	testutil.CreateConfirmationPolicy(t, db, policyID, fixture.NetworkID, 1, &required)
	transaction := testutil.NewDetectedCountTransaction(fixture.NetworkID, policyID, 1, required, "multi-role-hash")
	if err := db.Omit(clause.Associations).Create(&transaction).Error; err != nil {
		t.Fatalf("create multi-role transaction: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.LedgerChainTransactionRole{
		ChainTransactionID: transaction.ID,
		BlockchainID:       fixture.NetworkID, Role: models.LedgerTransactionSourceDeposit,
		CreatedAt: transaction.CreatedAt,
	}).Error; err != nil {
		t.Fatalf("create deposit visibility: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.LedgerChainTransactionRole{
		ChainTransactionID: transaction.ID,
		BlockchainID:       fixture.NetworkID, Role: models.LedgerTransactionSourceWithdrawal,
		CreatedAt: transaction.CreatedAt,
	}).Error; err != nil {
		t.Fatalf("add withdrawal role: %v", err)
	}
	records, err := store.ListTransactions(context.Background(), repositories.TransactionListQuery{Limit: 10})
	if err != nil {
		t.Fatalf("list multi-role transaction: %v", err)
	}
	if len(records) != 1 || records[0].ID != transaction.ID {
		t.Fatalf("duplicate or missing transaction records = %#v", records)
	}
	// A deposit role alone is no type: only a transaction that pays a customer is a payment, and this one credits none.
	wantTypes := []string{"payout"}
	if !reflect.DeepEqual(records[0].Types, wantTypes) {
		t.Fatalf("transaction types = %#v, want %#v", records[0].Types, wantTypes)
	}
	loaded, err := store.GetTransaction(context.Background(), transaction.ID)
	if err != nil {
		t.Fatalf("get multi-role transaction: %v", err)
	}
	if !reflect.DeepEqual(loaded.Types, wantTypes) {
		t.Fatalf("get transaction types = %#v, want %#v", loaded.Types, wantTypes)
	}

	for kind, want := range map[string]int{"payout": 1, "payment": 0, "sweep": 0} {
		filtered, filterErr := store.ListTransactions(context.Background(), repositories.TransactionListQuery{
			Type: kind, Limit: 10,
		})
		if filterErr != nil || len(filtered) != want {
			t.Fatalf("filter %q = %#v, %v; want %d rows", kind, filtered, filterErr, want)
		}
	}
	// No writer ever wrote the role manual: no type names it, and the schema refuses it.
	if _, err := store.ListTransactions(context.Background(), repositories.TransactionListQuery{
		Type: "manual", Limit: 10,
	}); !errors.Is(err, repositories.ErrExternalAPIInvalid) {
		t.Fatalf("filter manual = %v, want it refused as invalid", err)
	}
	err = db.Omit(clause.Associations).Create(&models.LedgerChainTransactionRole{
		ChainTransactionID: transaction.ID, BlockchainID: fixture.NetworkID, Role: "manual", CreatedAt: transaction.CreatedAt,
	}).Error
	testutil.RequireRefusal(t, err, "23514", "ck_ledger_chain_transaction_roles_role", "add the role manual")

	// Only an event that named a credit makes it a payment: an earlier release announced payouts too, naming none.
	for _, step := range []struct {
		credits string
		want    []string
	}{
		{`[]`, []string{"payout"}},
		{`[{"wallet_id": "a customer address", "amount": "1"}]`, []string{"payment", "payout"}},
	} {
		testutil.MustExec(t, db, `
			INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id,
			    payload, occurred_at, created_at)
			VALUES (gen_random_uuid(), 'test:' || gen_random_uuid(), 'transaction.confirmed', 'chain_transaction', ?,
			        jsonb_build_object('fixture', true, 'credits', ?::jsonb), now(), now())`,
			transaction.ID.String(), step.credits)
		loaded, err := store.GetTransaction(context.Background(), transaction.ID)
		payments, listErr := store.ListTransactions(context.Background(), repositories.TransactionListQuery{
			Type: "payment", Limit: 10,
		})
		if err != nil || listErr != nil || !reflect.DeepEqual(loaded.Types, step.want) ||
			len(payments) != map[bool]int{false: 0, true: 1}[slices.Contains(step.want, "payment")] {
			t.Fatalf("after an event naming %s: types %v and %d payments listed (err %v, %v), want %v",
				step.credits, loaded.Types, len(payments), err, listErr, step.want)
		}
	}
}

func TestExternalAPIEnabledNetworkBoundaryFailsClosed(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	enabled := testutil.SeedExternalAssetFixture(t, db, "bitcoin", new(8), ledger.AmountModelAtomicInteger)
	disabled := testutil.SeedExternalAssetFixture(t, db, "tron", new(6), ledger.AmountModelAtomicInteger)
	seedCountHead(t, db, enabled.NetworkID, 6)
	seedCountHead(t, db, disabled.NetworkID, 19)
	allEnabledStore := repositoriestest.NewExternalStore(t, db, enabled.NetworkID, disabled.NetworkID)
	existingDisabled, err := allEnabledStore.CreateDepositWallet(
		context.Background(),
		repositories.CreateDepositWalletParams{
			NetworkID: disabled.NetworkID, ExternalID: "existing-disabled-wallet",
			RequestedBy: "boundary-test",
		},
	)
	if err != nil {
		t.Fatalf("create resource before runtime disable: %v", err)
	}
	store := repositoriestest.NewExternalStore(t, db, enabled.NetworkID)

	emptyStore, err := repositories.NewExternalAPIStore(repositories.NewSQLBlockchainRepository(db), nil, nil, nil)
	if err != nil {
		t.Fatalf("construct empty fail-closed external API store: %v", err)
	}
	emptyNetworks, err := emptyStore.ListNetworks(context.Background(), repositories.NetworkListQuery{Limit: 10})
	if err != nil || len(emptyNetworks) != 0 {
		t.Fatalf("empty runtime network catalog = %#v, %v", emptyNetworks, err)
	}
	if _, err := emptyStore.CreateDepositWallet(
		context.Background(),
		repositories.CreateDepositWalletParams{
			NetworkID: enabled.NetworkID, ExternalID: "empty-runtime-wallet",
			RequestedBy: "boundary-test",
		},
	); !errors.Is(err, repositories.ErrServiceUnavailable) {
		t.Fatalf("empty runtime wallet command error = %v, want 503's ErrServiceUnavailable", err)
	}
	networks, err := store.ListNetworks(context.Background(), repositories.NetworkListQuery{Limit: 10})
	if err != nil {
		t.Fatalf("list enabled networks: %v", err)
	}
	if len(networks) != 1 || networks[0].ID != enabled.NetworkID {
		t.Fatalf("enabled network catalog = %#v", networks)
	}
	assets, err := store.ListAssets(context.Background(), repositories.AssetListQuery{Limit: 10})
	if err != nil {
		t.Fatalf("list enabled assets: %v", err)
	}
	if len(assets) != 1 || assets[0].ID != enabled.AssetID {
		t.Fatalf("enabled asset catalog = %#v", assets)
	}

	if _, err := store.CreateDepositWallet(
		context.Background(),
		repositories.CreateDepositWalletParams{
			NetworkID: disabled.NetworkID, ExternalID: "disabled-network-wallet",
			RequestedBy: "boundary-test",
		},
	); !errors.Is(err, repositories.ErrServiceUnavailable) {
		t.Fatalf("disabled wallet command error = %v, want 503's ErrServiceUnavailable", err)
	}
	if _, err := store.CreateQueuedWithdrawal(
		context.Background(),
		repositories.CreateWithdrawalParams{
			ExternalID: testutil.NewExternalID(),
			AssetID:    disabled.AssetID, Amount: testutil.MustParseExactAmount("1"),
			DestinationAddress: "TDisabledRuntimeAddress",
			FeePolicy:          "normal", RequestedBy: "boundary-test",
		},
	); !errors.Is(err, repositories.ErrAssetUnavailable) {
		t.Fatalf("disabled withdrawal command error = %v", err)
	}

	if _, err := store.GetDepositWallet(context.Background(), existingDisabled.ResourceID); err != nil {
		t.Fatalf("read existing wallet after runtime disable: %v", err)
	}

	if err := db.Exec(`
		UPDATE chains
		SET is_active = false
		WHERE id = (SELECT chain_id FROM blockchains WHERE id = ?)
	`, enabled.NetworkID).Error; err != nil {
		t.Fatalf("deactivate enabled chain: %v", err)
	}
	assets, err = store.ListAssets(context.Background(), repositories.AssetListQuery{Limit: 10})
	if err != nil || len(assets) != 0 {
		t.Fatalf("inactive-chain asset catalog = %#v, %v", assets, err)
	}
	if _, err := store.CreateDepositWallet(
		context.Background(),
		repositories.CreateDepositWalletParams{
			NetworkID: enabled.NetworkID, ExternalID: "inactive-chain-wallet",
			RequestedBy: "boundary-test",
		},
	); !errors.Is(err, repositories.ErrServiceUnavailable) {
		t.Fatalf("inactive chain wallet command error = %v, want 503's ErrServiceUnavailable", err)
	}
	if _, err := store.CreateDepositWallet(
		context.Background(),
		repositories.CreateDepositWalletParams{
			NetworkID: uuid.New(), ExternalID: "unknown-network-wallet",
			RequestedBy: "boundary-test",
		},
	); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("unknown network wallet command error = %v, want 404's ErrExternalAPINotFound", err)
	}
}

// The network's one address type is the runtime's: every address it issues has it, and the network lists it.
func TestExternalAPIDepositWalletUsesOnlyRuntimeAddressCapability(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", new(8), ledger.AmountModelAtomicInteger)
	seedCountHead(t, db, fixture.NetworkID, 6)
	for _, configured := range []string{"bech32", "p2tr"} {
		t.Run(configured, func(t *testing.T) {
			store := repositoriestest.NewExternalStoreWithCapabilities(
				t, db, map[uuid.UUID]string{fixture.NetworkID: configured}, fixture.NetworkID,
			)
			label := configured + "-" + uuid.NewString()
			created, err := store.CreateDepositWallet(
				context.Background(),
				repositories.CreateDepositWalletParams{
					NetworkID: fixture.NetworkID, ExternalID: "runtime-address-" + label,
					RequestedBy: "capability-test",
				},
			)
			if err != nil {
				t.Fatalf("create a wallet: %v", err)
			}
			var stored string
			if err := db.Raw(`SELECT actual_address_type FROM deposit_wallets WHERE id = ?`, created.ResourceID).
				Scan(&stored).Error; err != nil || stored != configured {
				t.Fatalf("the wallet's address type = %q (%v), want the runtime's %q", stored, err, configured)
			}
			networks, err := store.ListNetworks(context.Background(), repositories.NetworkListQuery{Limit: 10})
			if err != nil || len(networks) != 1 || networks[0].AddressType != configured {
				t.Fatalf("listed networks = %+v (%v), want the network with address type %q", networks, err, configured)
			}
		})
	}

	noCapability := repositoriestest.NewExternalStoreWithCapabilities(t, db, nil, fixture.NetworkID)
	_, err := noCapability.CreateDepositWallet(
		context.Background(),
		repositories.CreateDepositWalletParams{
			NetworkID: fixture.NetworkID, ExternalID: "runtime-address-unavailable",
			RequestedBy: "capability-test",
		},
	)
	if !errors.Is(err, repositories.ErrServiceUnavailable) {
		t.Fatalf("a network that issues no address here = %v, want ErrServiceUnavailable", err)
	}

}
