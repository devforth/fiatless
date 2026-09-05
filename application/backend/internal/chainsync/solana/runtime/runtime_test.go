package runtime_test

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	chainsolana "fiatless/internal/chainsync/solana"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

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

// fakeRPC serves a small synthetic Solana cluster. Only slots present in blocks
// are listed by getBlocks, which is exactly how a node distinguishes a produced
// block from a slot whose leader missed its turn — and it is what makes the
// skipped slots in these tests indistinguishable from real ones.
type fakeRPC struct {
	slot    uint64
	genesis solanago.Hash
	blocks  map[uint64]*solanarpc.GetBlockResult
}

func (f *fakeRPC) GetSlot(context.Context, solanarpc.CommitmentType) (uint64, error) {
	return f.slot, nil
}

func (f *fakeRPC) GetGenesisHash(context.Context) (solanago.Hash, error) {
	return f.genesis, nil
}

// clusterGenesis is the REAL published genesis hash of the cluster a reference
// names.
//
// Provision verifies the node's genesis before it writes anything durable, and
// the CAIP-2 reference IS the first 32 base58 characters of that hash. So a
// synthetic value here would not be a harmless fixture shortcut — it would
// describe a node on no cluster at all, which the runtime is right to refuse.
// The prefix assertion below is the same comparison production makes, so a
// mistyped hash fails here instead of quietly making these tests pass for the
// wrong reason.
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
	sort.Slice(slots, func(i, j int) bool { return slots[i] < slots[j] })
	return slots, nil
}

func (f *fakeRPC) GetBlockWithOpts(
	_ context.Context, slot uint64, _ *solanarpc.GetBlockOpts,
) (*solanarpc.GetBlockResult, error) {
	block, produced := f.blocks[slot]
	if !produced {
		return nil, solanarpc.ErrNotConfirmed
	}
	return block, nil
}

func testHash(seed byte) solanago.Hash {
	var value solanago.Hash
	value[31] = seed
	return value
}

// slotBlock builds one produced slot. parentSeed names the nearest NON-skipped
// ancestor, which is what a Solana node reports across a gap.
func slotBlock(seed, parentSeed byte, transactions ...solanarpc.TransactionWithMeta) *solanarpc.GetBlockResult {
	blockTime := solanago.UnixTimeSeconds(1_700_000_000)
	return &solanarpc.GetBlockResult{
		Blockhash:         testHash(seed),
		PreviousBlockhash: testHash(parentSeed),
		BlockTime:         &blockTime,
		Transactions:      transactions,
	}
}

// transfer builds a real binary-encoded system transfer with the balance
// metadata a node reports for it. The fee is already inside account 0's delta,
// exactly as the runtime records it.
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
	raw, err := transaction.MarshalBinary()
	if err != nil {
		t.Fatalf("encode Solana transfer: %v", err)
	}

	const senderStart = 10_000_000_000
	return solanarpc.TransactionWithMeta{
		Transaction: solanarpc.DataBytesOrJSONFromBytes(raw),
		Meta: &solanarpc.TransactionMeta{
			Fee: fee,
			// Three accounts: payer, payee, system program.
			PreBalances:  []uint64{senderStart, 0, 1},
			PostBalances: []uint64{senderStart - lamports - fee, lamports, 1},
		},
	}
}

func signatureHash(seed byte) string {
	var signature solanago.Signature
	signature[0], signature[63] = seed, seed
	return "0x" + hex.EncodeToString(signature[:])
}

func seedNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	rows := []any{
		&models.Coin{
			ID: coinID, Code: "sol-" + coinID.String(),
			Name: "Solana", Symbol: "SOL", IsActive: true,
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
		Enabled: true, Owner: owner,
		RequiredConfirmations: 1, MaxReorgDepth: 16,
		ScannerPollInterval: time.Second, ScannerDrainTimeout: 10 * time.Second,
		ScannerLeaseDuration: time.Minute, ScannerStaleAfter: 5 * time.Minute,
		LiveDrainMaxSteps:        25,
		ConfirmationPollInterval: time.Second, ConfirmationTimeout: 10 * time.Second,
		ConfirmationDrainMaxTransactions: 50,
		WatchdogPollInterval:             30 * time.Second, WatchdogTimeout: 30 * time.Second,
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

// TestRuntimeProvisionsAndIngestsAcrossASkippedSlot is the whole Solana deposit
// path, and it deliberately puts an EMPTY SLOT between the anchor and the
// deposit.
//
// That gap is the point. Solana allocates a slot every ~400ms whether or not its
// leader produces, so an empty position is ordinary and permanent, and a lane
// that cannot walk past one stops within minutes of starting. The gap is
// invisible to the fixture in every other respect: slot 102's parent hash names
// slot 100, which is what a real node reports across a skip.
func TestRuntimeProvisionsAndIngestsAcrossASkippedSlot(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	payer, payee := solanago.NewWallet().PublicKey(), solanago.NewWallet().PublicKey()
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
	if !bundle.Ready() || len(bundle.Tasks()) != 3 {
		t.Fatalf("provisioned Solana runtime tasks = %d, want live, confirmation and watchdog",
			len(bundle.Tasks()))
	}

	// The seeder must have written the canonical configuration this runtime reads.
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

	// Slot 101 is never given a block: its leader produced nothing. Slot 102
	// carries the deposit and names slot 100 as its parent.
	node.blocks[102] = slotBlock(0x12, 0x10, transfer(t, 0x77, payer, payee, 2_000_000_000, 5_000))
	node.blocks[103] = slotBlock(0x13, 0x12)
	node.slot = 103

	tasks := tasksByName(t, bundle, blockchainID)
	if err := tasks["canonical-solana-live"](context.Background()); err != nil {
		t.Fatalf("run Solana live task across a skipped slot: %v", err)
	}

	// The cursor is past the deposit, so the empty slot was consumed rather than
	// retried forever.
	var checkpoint models.ChainSyncCheckpoint
	if err := db.First(&checkpoint,
		"blockchain_id = ? AND stream = ?", blockchainID, chainsolana.Stream).Error; err != nil {
		t.Fatalf("load Solana checkpoint: %v", err)
	}
	if checkpoint.NextPosition != 104 {
		t.Fatalf("checkpoint next position = %d, want 104", checkpoint.NextPosition)
	}

	// A skipped slot must leave NO block row. Synthesising one would put an
	// on-chain identity that does not exist into chain_blocks, and the ancestry
	// walk would then compare against a hash no node can confirm.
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
	// Solana names no recipient: a transaction touches a set of accounts. A
	// guessed one here would be read as authoritative downstream.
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
	// The fee is subtracted out of the payer's lamport delta and re-emitted as
	// its own effect, so the two must not double count: the payer's principal
	// debit is exactly the transferred amount.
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

	// Provisioning is idempotent: a restart must not attempt to rewrite an
	// immutable identity or allowlist revision.
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("re-provision Solana runtime: %v", err)
	}
}

// TestRuntimeIsDisabledByDefault proves a deployment that has not opted in
// composes nothing at all, so an unconfigured Solana cannot start scanning.
func TestRuntimeIsDisabledByDefault(t *testing.T) {
	bundle, err := solanaruntime.New(nil, nil, solanaruntime.Network{}, solanaruntime.Config{})
	if err != nil || bundle != nil {
		t.Fatalf("disabled Solana runtime = %v, %v", bundle, err)
	}
	if bundle.Ready() || len(bundle.Tasks()) != 0 {
		t.Fatal("a nil Solana bundle reported readiness or tasks")
	}
	if err := bundle.Provision(context.Background()); !errors.Is(err, solanaruntime.ErrDisabled) {
		t.Fatalf("provisioning a disabled runtime = %v", err)
	}
}

// TestProvisionRefusesANodeOnAnotherNetwork closes a fail-open that nothing else
// on the path catches.
//
// A mainnet-configured deployment pointed at devnet — a copy-pasted
// SOLANA_RPC_URL, or a provider endpoint that changed — would provision a
// mainnet CAIP-2 identity, ingest devnet slots into it, and credit worthless SOL
// as real deposits. There is no error anywhere in that sequence, and the identity
// row is immutable once written, so the check has to run BEFORE anything durable
// exists.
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

	// Nothing durable may survive the refusal. The CAIP-2 identity in particular
	// is immutable, so writing it before the check would be unrecoverable.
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

// TestRuntimeRefusesUnsafeConfiguration proves the relationships that can lose
// money or stall the cursor are enforced at startup, not discovered mid-slot.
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
		{"drain outlives its lease", func(c *solanaruntime.Config) {
			c.ScannerDrainTimeout = c.ScannerLeaseDuration
		}, "shorter than"},
		{"stale threshold below poll", func(c *solanaruntime.Config) {
			c.ScannerStaleAfter = c.ScannerPollInterval
		}, "must exceed"},
		{"unbounded live drain", func(c *solanaruntime.Config) { c.LiveDrainMaxSteps = 0 }, "DRAIN_MAX_STEPS"},
		{"no confirmations", func(c *solanaruntime.Config) { c.RequiredConfirmations = 0 }, "confirmations"},
		{"no reorg bound", func(c *solanaruntime.Config) { c.MaxReorgDepth = 0 }, "reorg depth"},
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

	// An unrecognised cluster is refused too: a wrong CAIP-2 identity would be
	// written to an immutable row. Mainnet's genesis prefix with one character
	// changed is the realistic version of this mistake.
	_, err := solanaruntime.New(db, node, solanaruntime.Network{
		BlockchainID: blockchainID, Reference: "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdq",
	}, testConfig("solana-runtime-test"))
	if err == nil || !strings.Contains(err.Error(), "does not recognise network reference") {
		t.Fatalf("unknown cluster error = %v", err)
	}
}

// TestStreamIsTheGatedCanonicalIdentity pins the one string in this package that
// cannot change. Migration 31's withdrawal spend gate keys on this exact shape,
// so a stream outside it silently un-gates every Solana withdrawal — no error,
// no alarm, just an unfenced spend.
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
