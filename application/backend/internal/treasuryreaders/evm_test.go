package treasuryreaders

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Answers only at its canonical block, as requireCanonical makes a real node do.
type evmNode struct {
	canonical common.Hash
	native    *big.Int
	tokens    map[common.Address]*big.Int
	tokenErr  error
	holders   []common.Address
}

var errNotCanonical = errors.New("block is not canonical")

func (n *evmNode) BalanceAtCanonicalHash(_ context.Context, account common.Address, block common.Hash) (*big.Int, error) {
	n.holders = append(n.holders, account)
	if block != n.canonical {
		return nil, errNotCanonical
	}
	return n.native, nil
}

func (n *evmNode) ERC20BalanceAtCanonicalHash(
	_ context.Context, account, contract common.Address, block common.Hash,
) (*big.Int, error) {
	n.holders = append(n.holders, account)
	if block != n.canonical {
		return nil, errNotCanonical
	}
	if n.tokenErr != nil {
		return nil, n.tokenErr
	}
	balance, ok := n.tokens[contract]
	if !ok {
		return nil, errors.New("no such contract")
	}
	return balance, nil
}

func wei(value string) *big.Int {
	amount, ok := new(big.Int).SetString(value, 10)
	if !ok {
		panic(value)
	}
	return amount
}

func position(value int64) *int64 { return &value }

func (f *fixture) evmNodeAt(position int64) *evmNode {
	return &evmNode{
		canonical: common.HexToHash(f.family.hash(position)),
		native:    wei("1500000000000000000"),
		tokens:    map[common.Address]*big.Int{common.HexToAddress(f.family.token): wei("12345678")},
	}
}

func (f *fixture) readEVM(t *testing.T, node *evmNode) error {
	t.Helper()
	return asRuntime(t, f.db, func(runtime *gorm.DB) error {
		return EVM(runtime, f.networkID, node).Do(context.Background())
	})
}

func TestEVMReadsAtTheScannersNewestFinalizedBlock(t *testing.T) {
	f := seedNetwork(t, evmFamily)
	f.scanThrough(t, 100, position(90))
	// A block the scanner saw at 90 and then dropped: only the canonical one is read at.
	f.block(t, 90, "0x"+common.Bytes2Hex(make([]byte, 31))+"99", "orphaned")
	node := f.evmNodeAt(90)
	if err := f.readEVM(t, node); err != nil {
		t.Fatalf("read the EVM treasury: %v", err)
	}
	f.requireCustody(t, f.native, 90, f.family.hash(90), "1.5")
	f.requireCustody(t, f.token, 90, f.family.hash(90), "12.345678")
	for _, holder := range node.holders {
		if holder != common.HexToAddress(evmFamily.treasury) {
			t.Fatalf("the node was asked about %s, want the treasury %s", holder.Hex(), evmFamily.treasury)
		}
	}
	if len(node.holders) != 2 {
		t.Fatalf("the node was asked %d times, want once per asset", len(node.holders))
	}
}

// The scanner behind the node's finality: its own newest block is the finalized one it holds.
func TestEVMReadsAtTheScannerWhenFinalityIsAheadOfIt(t *testing.T) {
	f := seedNetwork(t, evmFamily)
	f.scanThrough(t, 80, position(90))
	if err := f.readEVM(t, f.evmNodeAt(80)); err != nil {
		t.Fatalf("read the EVM treasury: %v", err)
	}
	f.requireCustody(t, f.native, 80, f.family.hash(80), "1.5")
}

func TestEVMReadsNothingWithoutAFinalizedBlock(t *testing.T) {
	f := seedNetwork(t, evmFamily)
	f.scanThrough(t, 100, nil)
	node := f.evmNodeAt(100)
	if err := f.readEVM(t, node); !errors.Is(err, ErrNothingFinalized) {
		t.Fatalf("read without a finalized block = %v, want %v", err, ErrNothingFinalized)
	}
	if len(node.holders) != 0 {
		t.Fatal("the node was read with no finalized block to read at")
	}
	f.requireNoCustody(t, f.native)
}

// Only assets an operator enabled are read, and a token the reader cannot name is left alone.
func TestEVMReadsOnlyActiveTokensItCanName(t *testing.T) {
	f := seedNetwork(t, evmFamily)
	f.scanThrough(t, 100, position(90))
	pendingContract := "0x94a9D9AC8a22534E3FaCa9F4e7F2E2cf85d5E4C8"
	pending := f.addToken(t, `{"contract_address":"`+pendingContract+`"}`, "pending_validation")
	nameless := f.addToken(t, `{}`, "active")
	node := f.evmNodeAt(90)
	node.tokens[common.HexToAddress(pendingContract)] = wei("5")
	if err := f.readEVM(t, node); err != nil {
		t.Fatalf("read the EVM treasury: %v", err)
	}
	f.requireCustody(t, f.token, 90, f.family.hash(90), "12.345678")
	f.requireNoCustody(t, pending)
	f.requireNoCustody(t, nameless)
	if len(node.holders) != 2 {
		t.Fatalf("the node was asked %d times, want once for native and once for the active token",
			len(node.holders))
	}
}

// One token the node cannot read records nothing for it and keeps nothing else from being read.
func TestEVMRecordsNothingANodeFailedToRead(t *testing.T) {
	f := seedNetwork(t, evmFamily)
	f.scanThrough(t, 100, position(90))
	node := f.evmNodeAt(90)
	node.tokenErr = errors.New("execution reverted")
	err := f.readEVM(t, node)
	if err == nil || !errors.Is(err, node.tokenErr) {
		t.Fatalf("read with a failing token = %v, want its error", err)
	}
	f.requireCustody(t, f.native, 90, f.family.hash(90), "1.5")
	f.requireNoCustody(t, f.token)

	// A block the node says left its chain is not read at all.
	f.scanThrough(t, 110, position(100))
	node = f.evmNodeAt(90)
	if err := f.readEVM(t, node); !errors.Is(err, errNotCanonical) {
		t.Fatalf("read at a block off the node's chain = %v, want %v", err, errNotCanonical)
	}
	f.requireCustody(t, f.native, 90, f.family.hash(90), "1.5")
	f.requireNoCustody(t, f.token)
}

// A reading moves only with its balance or a movement the ledger saw at our addresses, so custody reads the same
// at the held position and a Count prepared against it stays valid.
func TestAHeldBalanceKeepsItsReadingsPosition(t *testing.T) {
	f := seedNetwork(t, evmFamily)
	treasury, deposit := strings.ToLower(evmFamily.treasury), strings.ToLower(evmFamily.ours)
	f.scanThrough(t, 100, position(90))
	f.movement(t, 90, f.native, treasury, "1")
	if err := f.readEVM(t, f.evmNodeAt(90)); err != nil {
		t.Fatal(err)
	}
	readAt := func() time.Time {
		var at time.Time
		if err := f.db.Raw(`SELECT read_at FROM treasury_custody WHERE chain_asset_id = ?`, f.native).
			Row().Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	first := readAt()

	// The movement at the held block is in the held reading, the one past the new block is in neither, and a
	// stranger's is not ours.
	f.scanThrough(t, 110, position(100))
	f.movement(t, 101, f.native, treasury, "1")
	f.movement(t, 95, f.native, "0x3333333333333333333333333333333333333333", "1")
	if err := f.readEVM(t, f.evmNodeAt(100)); err != nil {
		t.Fatal(err)
	}
	f.requireCustody(t, f.native, 90, f.family.hash(90), "1.5")
	f.requireCustody(t, f.token, 90, f.family.hash(90), "12.345678")
	if !readAt().After(first) {
		t.Fatal("a reading that held its position did not say it was read again")
	}

	moved := f.evmNodeAt(100)
	moved.native = wei("1400000000000000000")
	if err := f.readEVM(t, moved); err != nil {
		t.Fatal(err)
	}
	f.requireCustody(t, f.native, 100, f.family.hash(100), "1.4")

	// A deposit moves the reading though the treasury's balance held: custody counts our deposit addresses too.
	f.movement(t, 100, f.token, deposit, "1")
	if err := f.readEVM(t, moved); err != nil {
		t.Fatal(err)
	}
	f.requireCustody(t, f.token, 100, f.family.hash(100), "12.345678")

	// So does a movement at the treasury: the one at 101 now lies after the held reading.
	f.scanThrough(t, 120, position(110))
	later := f.evmNodeAt(110)
	later.native = moved.native
	if err := f.readEVM(t, later); err != nil {
		t.Fatal(err)
	}
	f.requireCustody(t, f.native, 110, f.family.hash(110), "1.4")
	f.requireCustody(t, f.token, 100, f.family.hash(100), "12.345678")
}

// A reading a Count pinned waits for a new one, as the overview's awaiting_new_reading expects.
func TestAPinnedReadingIsNotHeld(t *testing.T) {
	f := seedNetwork(t, evmFamily)
	f.scanThrough(t, 100, position(90))
	if err := f.readEVM(t, f.evmNodeAt(90)); err != nil {
		t.Fatal(err)
	}
	audit := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
		VALUES (?, 'admin_user', 'owner@example.test', 'admin_console.treasury.count', 'chain_asset', ?,
		        jsonb_build_object('network_id', ?::text, 'position', 90, 'expected_gap', '1.5', 'reason', 'opening balance'),
		        clock_timestamp())`,
		audit, f.native.String(), f.networkID.String())
	if _, err := ops.CountTreasury(context.Background(), f.db, ops.CountRequest{
		ChainAssetID: f.native, Position: 90, ExpectedGap: "1.5",
		Reason: "opening balance", ConsoleAuditEventID: audit, Operator: "reader-test",
	}, confirmationworker.PostingPaths()); err != nil {
		t.Fatalf("count the treasury at 90: %v", err)
	}

	f.scanThrough(t, 110, position(100))
	if err := f.readEVM(t, f.evmNodeAt(100)); err != nil {
		t.Fatal(err)
	}
	f.requireCustody(t, f.native, 100, f.family.hash(100), "1.5")
	f.requireCustody(t, f.token, 90, f.family.hash(90), "12.345678")
}

// An orphaned reading's block is gone: the same balance moves it to one that is not.
func TestAnOrphanedReadingMovesOn(t *testing.T) {
	f := seedNetwork(t, evmFamily)
	f.scanThrough(t, 100, position(90))
	if err := f.readEVM(t, f.evmNodeAt(90)); err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, f.db, `
		UPDATE treasury_custody SET evaluated_at = clock_timestamp(), unsettled_reason = 'reading_orphaned'
		 WHERE chain_asset_id = ?`, f.token)
	f.scanThrough(t, 110, position(100))
	if err := f.readEVM(t, f.evmNodeAt(100)); err != nil {
		t.Fatal(err)
	}
	f.requireCustody(t, f.token, 100, f.family.hash(100), "12.345678")
	f.requireCustody(t, f.native, 90, f.family.hash(90), "1.5")
}
