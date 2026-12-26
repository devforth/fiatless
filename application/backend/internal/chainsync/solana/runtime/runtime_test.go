package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/solana/solanatest"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

type fakeRPC struct {
	slot    uint64
	genesis solanago.Hash
	refusal error // of the genesis read
	blocks  map[uint64]*solanarpc.GetBlockResult
}

func (f *fakeRPC) GetLatestBlockhash(
	ctx context.Context, _ solanarpc.CommitmentType,
) (*solanarpc.GetLatestBlockhashResult, error) {
	return solanatest.LatestBlockhash(ctx, f.slot, f.GetBlockWithOpts)
}

func (f *fakeRPC) GetGenesisHash(context.Context) (solanago.Hash, error) {
	return f.genesis, f.refusal
}

// Real published genesis hashes: the runtime verifies the node's genesis against the reference.
func clusterGenesis(t *testing.T, reference string) solanago.Hash {
	t.Helper()
	full, published := map[string]string{
		solanaruntime.MainnetReference: "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdpKuc147dw2N9d",
		solanaruntime.DevnetReference:  "EtWTRABZaYq6iMfeYKouRu166VU2xqa1wcaWoxPkrZBG",
	}[reference]
	if !published {
		t.Fatalf("no published genesis hash for Solana reference %q", reference)
	}
	hash, err := solanago.HashFromBase58(full)
	if err != nil {
		t.Fatalf("Solana genesis %q is not base58: %v", full, err)
	}
	if !strings.HasPrefix(hash.String(), reference) {
		t.Fatalf("Solana genesis %s does not begin with reference %s", hash, reference)
	}
	return hash
}

func (f *fakeRPC) GetBlocks(
	_ context.Context, start uint64, end *uint64, _ solanarpc.CommitmentType,
) (solanarpc.BlocksResult, error) {
	last := f.slot
	if end != nil {
		last = *end
	}
	slots := solanarpc.BlocksResult{}
	for slot := range f.blocks {
		if slot >= start && slot <= last {
			slots = append(slots, slot)
		}
	}
	slices.Sort(slots)
	return slots, nil
}

func (f *fakeRPC) RPCCallWithCallback(
	ctx context.Context, method string, params []any, callback func(*http.Request, *http.Response) error,
) error {
	return solanatest.Serve(ctx, method, params, callback, f.GetBlockWithOpts)
}

func (f *fakeRPC) GetBlockWithOpts(
	_ context.Context, slot uint64, _ *solanarpc.GetBlockOpts,
) (*solanarpc.GetBlockResult, error) {
	block, produced := f.blocks[slot]
	if !produced {
		return nil, solanarpc.ErrNotConfirmed
	}
	// The node names the nearest produced slot below as the parent.
	served := *block
	served.ParentSlot = 0
	for candidate := range f.blocks {
		if candidate < slot && candidate > served.ParentSlot {
			served.ParentSlot = candidate
		}
	}
	return &served, nil
}

func testHash(seed byte) solanago.Hash {
	var value solanago.Hash
	value[31] = seed
	return value
}

// parentSeed is the nearest non-skipped ancestor, as a node reports across a gap.
func slotBlock(seed, parentSeed byte, transactions ...solanarpc.TransactionWithMeta) *solanarpc.GetBlockResult {
	blockTime := solanago.UnixTimeSeconds(1_700_000_000)
	return &solanarpc.GetBlockResult{
		Blockhash:         testHash(seed),
		PreviousBlockhash: testHash(parentSeed),
		BlockTime:         &blockTime,
		Transactions:      transactions,
	}
}

func transfer(
	t *testing.T, signatureSeed byte, from, to solanago.PublicKey, lamports, fee uint64,
) solanarpc.TransactionWithMeta {
	t.Helper()
	transaction, err := solanago.NewTransaction(
		[]solanago.Instruction{system.NewTransferInstruction(lamports, from, to).Build()},
		testHash(0x01),
		solanago.TransactionPayer(from),
	)
	if err != nil {
		t.Fatalf("build Solana transfer: %v", err)
	}
	var signature solanago.Signature
	signature[0], signature[63] = signatureSeed, signatureSeed
	transaction.Signatures = []solanago.Signature{signature}

	const senderStart = 10_000_000_000
	return solanarpc.TransactionWithMeta{
		Transaction: nodeRendering(t, transaction),
		Meta: &solanarpc.TransactionMeta{
			Fee: fee,
			// Three accounts: payer, payee, system program.
			PreBalances:  []uint64{senderStart, 0, 1},
			PostBalances: []uint64{senderStart - lamports - fee, lamports, 1},
		},
	}
}

// The node's json accounts rendering: the signatures and every key in balance order.
func nodeRendering(t *testing.T, transaction *solanago.Transaction) *solanarpc.DataBytesOrJSON {
	t.Helper()
	keys := make([]map[string]any, 0, len(transaction.Message.AccountKeys))
	for _, key := range transaction.Message.AccountKeys {
		keys = append(keys, map[string]any{"pubkey": key.String(), "source": "transaction"})
	}
	encoded, err := json.Marshal(map[string]any{"signatures": transaction.Signatures, "accountKeys": keys})
	if err != nil {
		t.Fatalf("render the Solana transaction: %v", err)
	}
	var raw solanarpc.DataBytesOrJSON
	if err := raw.UnmarshalJSON(encoded); err != nil {
		t.Fatalf("wrap the Solana transaction: %v", err)
	}
	return &raw
}

func signatureHash(seed byte) string {
	var signature solanago.Signature
	signature[0], signature[63] = seed, seed
	return signature.String()
}

// A network that already confirms at 1, so a test needs few blocks.
func seedNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	blockchainID := seedNewNetwork(t, db)
	testutil.SeedConfirmationPolicy(t, db, blockchainID, 1)
	return blockchainID
}

func seedNewNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	rows := []any{
		&models.Coin{
			ID: coinID, Code: "sol-" + coinID.String(),
			Name: "Solana", Symbol: "SOL",
		},
		&models.Chain{
			ID: chainID, Code: "solana-" + chainID.String(),
			Name: "Solana", Symbol: "SOL", NativeCoinID: &coinID, IsActive: true,
		},
		&models.Blockchain{
			ID: blockchainID, ChainID: chainID, Name: "Solana runtime test",
			Symbol: "SOL", Network: models.BlockchainNetwork(models.SolanaDevnet),
		},
	}
	for _, row := range rows {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed Solana network %T: %v", row, err)
		}
	}
	return blockchainID
}

func testConfig(owner string) solanaruntime.Config {
	return solanaruntime.Config{
		Owner: owner, MaxReorgDepth: 16,
	}
}

func tasksByName(t *testing.T, bundle *solanaruntime.Bundle, blockchainID uuid.UUID) map[string]func(context.Context) error {
	t.Helper()
	byName := map[string]func(context.Context) error{}
	for _, task := range bundle.Tasks() {
		byName[strings.SplitN(task.Name, "-"+blockchainID.String(), 2)[0]] = task.Do
	}
	return byName
}

func TestRuntimeProvisionsAndIngestsAcrossASkippedSlot(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	payer, payee := solanago.NewWallet().PublicKey(), solanago.NewWallet().PublicKey()
	// The scanner stores only tracked-address transactions.
	testutil.SeedCustodyRoot(t, db, uuid.New(), blockchainID, payee.String())
	node := &fakeRPC{
		slot:    100,
		genesis: clusterGenesis(t, solanaruntime.DevnetReference),
		blocks: map[uint64]*solanarpc.GetBlockResult{
			100: slotBlock(0x10, 0x0f),
		},
	}
	bundle, err := solanaruntime.New(db, node, solanaruntime.Network{
		BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference,
	}, testConfig("solana-runtime-test"))
	if err != nil {
		t.Fatalf("compose Solana runtime: %v", err)
	}
	if bundle == nil {
		t.Fatal("enabled Solana runtime composed nothing")
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("unprovisioned Solana runtime contributed tasks")
	}

	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision Solana runtime: %v", err)
	}
	if !bundle.Ready() || len(bundle.Tasks()) != 5 {
		t.Fatalf("provisioned Solana runtime tasks = %d, want live, confirmation, watchdog, custody evaluation and retention",
			len(bundle.Tasks()))
	}

	var identity models.ChainRuntimeIdentity
	if err := db.First(&identity, "blockchain_id = ?", blockchainID).Error; err != nil {
		t.Fatalf("load Solana runtime identity: %v", err)
	}
	if identity.Namespace != solanaruntime.Namespace ||
		identity.Reference != solanaruntime.DevnetReference {
		t.Fatalf("Solana CAIP-2 identity = %s:%s", identity.Namespace, identity.Reference)
	}
	assetID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	var asset models.CanonicalAsset
	if err := db.First(&asset, "id = ?", assetID).Error; err != nil {
		t.Fatalf("load Solana canonical asset: %v", err)
	}
	if asset.Decimals == nil || *asset.Decimals != solanaruntime.NativeDecimals {
		t.Fatalf("Solana native decimals = %v, want 9 (lamports)", asset.Decimals)
	}

	// Slot 101 stays empty; slot 102 names slot 100 as its parent.
	node.blocks[102] = slotBlock(0x12, 0x10, transfer(t, 0x77, payer, payee, 2_000_000_000, 5_000))
	node.blocks[103] = slotBlock(0x13, 0x12)
	node.slot = 103

	tasks := tasksByName(t, bundle, blockchainID)
	if err := tasks["canonical-solana-live"](context.Background()); err != nil {
		t.Fatalf("run Solana live task across a skipped slot: %v", err)
	}

	var checkpoint models.ChainSyncCheckpoint
	if err := db.First(&checkpoint,
		"blockchain_id = ? AND stream = ?", blockchainID, chainsolana.Stream).Error; err != nil {
		t.Fatalf("load Solana checkpoint: %v", err)
	}
	if checkpoint.NextPosition != 104 {
		t.Fatalf("checkpoint next position = %d, want 104", checkpoint.NextPosition)
	}

	var skippedBlocks int64
	if err := db.Model(&models.ChainBlock{}).
		Where("blockchain_id = ? AND position = 101", blockchainID).
		Count(&skippedBlocks).Error; err != nil {
		t.Fatal(err)
	}
	if skippedBlocks != 0 {
		t.Fatalf("skipped slot 101 produced %d canonical block rows", skippedBlocks)
	}

	txHash := signatureHash(0x77)
	var transaction models.ChainTransaction
	if err := db.First(&transaction,
		"blockchain_id = ? AND tx_hash = ?", blockchainID, txHash).Error; err != nil {
		t.Fatalf("load ingested Solana transaction: %v", err)
	}
	if transaction.SenderAddress == nil || *transaction.SenderAddress != payer.String() {
		t.Fatalf("canonical sender = %v, want the fee payer %s",
			transaction.SenderAddress, payer.String())
	}
	if transaction.RecipientAddress != nil {
		t.Fatalf("canonical recipient = %v, want none", transaction.RecipientAddress)
	}
	if transaction.RawFee == nil || *transaction.RawFee != "5000" {
		t.Fatalf("canonical raw fee = %v", transaction.RawFee)
	}

	type effectRow struct {
		Address   string `gorm:"column:address"`
		RawAmount string `gorm:"column:raw_amount"`
		Kind      string `gorm:"column:kind"`
	}
	var effects []effectRow
	if err := db.Raw(`
		SELECT effect.address, effect.raw_amount, effect.kind
		  FROM chain_effects effect
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ?
	`, transaction.ID).Scan(&effects).Error; err != nil {
		t.Fatal(err)
	}
	var payerDebit, payeeCredit, feeDebit int
	for _, effect := range effects {
		switch {
		case effect.Kind == string(models.ChainEffectKindFee):
			if effect.Address != payer.String() || effect.RawAmount != "-5000" {
				t.Fatalf("fee effect = %#v", effect)
			}
			feeDebit++
		case effect.Address == payer.String() && effect.RawAmount == "-2000000000":
			payerDebit++
		case effect.Address == payee.String() && effect.RawAmount == "2000000000":
			payeeCredit++
		default:
			t.Fatalf("unexpected canonical effect %#v", effect)
		}
	}
	if payerDebit != 1 || payeeCredit != 1 || feeDebit != 1 {
		t.Fatalf("effect shape = %d/%d/%d, want one debit, one credit and one fee",
			payerDebit, payeeCredit, feeDebit)
	}

	if err := tasks["canonical-solana-confirmation"](context.Background()); err != nil {
		t.Fatalf("run Solana confirmation task: %v", err)
	}
	if err := db.First(&transaction, "id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirmed {
		t.Fatalf("Solana transaction state = %s, want confirmed", transaction.State)
	}

	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("re-provision Solana runtime: %v", err)
	}
}

// No switch: the runtime composes whenever it has a database and a node.
func TestRuntimeRefusesToComposeWithoutItsDatabase(t *testing.T) {
	bundle, err := solanaruntime.New(nil, nil, solanaruntime.Network{}, solanaruntime.Config{})
	if err == nil || !strings.Contains(err.Error(), "requires a database") || bundle != nil {
		t.Fatalf("Solana runtime without a database = %v, %v", bundle, err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a nil Solana bundle reported readiness or tasks")
	}
}

// The reason a left-out chain is reported with is what tells an operator to top up the plan.
func TestARefusedGenesisReadNamesWhatTheProviderSaid(t *testing.T) {
	refusal := errors.New("429: Monthly capacity limit exceeded")
	err := solanaruntime.VerifyGenesis(t.Context(), &fakeRPC{refusal: refusal}, solanaruntime.MainnetReference)
	if !errors.Is(err, refusal) || !strings.Contains(err.Error(), refusal.Error()) {
		t.Fatalf("a refused genesis read = %v, want the provider's own words in it", err)
	}
}

func TestProvisionRefusesANodeOnAnotherNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	// A node serving devnet, configured as if it were mainnet.
	node := &fakeRPC{
		slot:    100,
		genesis: clusterGenesis(t, solanaruntime.DevnetReference),
		blocks:  map[uint64]*solanarpc.GetBlockResult{100: slotBlock(0x10, 0x0f)},
	}
	bundle, err := solanaruntime.New(db, node, solanaruntime.Network{
		BlockchainID: blockchainID, Reference: solanaruntime.MainnetReference,
	}, testConfig("solana-wrong-cluster"))
	if err != nil {
		t.Fatalf("compose Solana runtime: %v", err)
	}

	err = bundle.Provision(context.Background())
	if !errors.Is(err, solanaruntime.ErrNetworkMismatch) {
		t.Fatalf("provision returned %v, want ErrNetworkMismatch", err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a runtime that refused its node still contributed tasks")
	}

	for table, query := range map[string]string{
		"runtime identity": `SELECT count(*) FROM chain_runtime_identities WHERE blockchain_id = ?`,
		"checkpoint":       `SELECT count(*) FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
	} {
		var count int64
		if err := db.Raw(query, blockchainID).Row().Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("%s rows = %d after a refused node, want 0", table, count)
		}
	}
}

func TestRuntimeRefusesUnsafeConfiguration(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := &fakeRPC{
		slot:    100,
		genesis: clusterGenesis(t, solanaruntime.DevnetReference),
		blocks:  map[uint64]*solanarpc.GetBlockResult{100: slotBlock(0x10, 0x0f)},
	}
	network := solanaruntime.Network{
		BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference,
	}

	for _, test := range []struct {
		name   string
		mutate func(*solanaruntime.Config)
		want   string
	}{
		{"no lease owner", func(c *solanaruntime.Config) { c.Owner = "" }, "lease owner"},
		{"no reorg bound", func(c *solanaruntime.Config) { c.MaxReorgDepth = 0 }, "reorg depth"},
		// The absence proof waits out 32 blocks past the expiry; a deeper rewind could undo a failure.
		{"a rewind deeper than the absence proof waits out", func(c *solanaruntime.Config) {
			c.MaxReorgDepth = solanaruntime.MaxReorgDepthCeiling + 1
		}, "SOLANA_CANONICAL_MAX_REORG_DEPTH is above 32"},
		{"a pass that names no block", func(c *solanaruntime.Config) {
			c.PassUnreadable = signatureHash(0x31)
		}, "SOLANA_CANONICAL_PASS_UNREADABLE"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := testConfig("solana-runtime-test")
			test.mutate(&config)
			_, err := solanaruntime.New(db, node, network, config)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want one mentioning %q", err, test.want)
			}
		})
	}

	deepest := testConfig("solana-runtime-test")
	deepest.MaxReorgDepth = solanaruntime.MaxReorgDepthCeiling
	if _, err := solanaruntime.New(db, node, network, deepest); err != nil {
		t.Fatalf("the default depth, the ceiling itself: %v", err)
	}

	_, err := solanaruntime.New(db, node, solanaruntime.Network{
		BlockchainID: blockchainID, Reference: "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdq",
	}, testConfig("solana-runtime-test"))
	if err == nil || !strings.Contains(err.Error(), "does not recognise network reference") {
		t.Fatalf("unknown cluster error = %v", err)
	}
}

func TestStreamIsTheGatedCanonicalIdentity(t *testing.T) {
	gated := regexp.MustCompile(`^live:[a-z0-9-]+:canonical:v1$`)
	if !gated.MatchString(chainsolana.Stream) {
		t.Fatalf("Solana stream %q is outside the gated canonical pattern", chainsolana.Stream)
	}
	if chainsolana.Stream != "live:solana:canonical:v1" {
		t.Fatalf("Solana stream = %q; it is persisted checkpoint identity", chainsolana.Stream)
	}
	for _, other := range []string{"live:evm:canonical:v1", "live:tron:canonical:v1"} {
		if chainsolana.Stream == other {
			t.Fatalf("Solana shares the %s cursor", other)
		}
	}
}
