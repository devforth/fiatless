package confirmationworker

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A family's network as provisioned, with its policy's count and the address forms its writer stores.
type detectedFamily struct {
	name, namespace, reference, stream, addressType string
	decimals                                        uint32
	required                                        int64
	// Stored as the deposit wallet holds it, written into effects as the decoder emits it.
	customer, emitted, outsider string
	mode                        canonical.AddressMode
}

func detectedFamilies(t *testing.T) []detectedFamily {
	t.Helper()
	evm := common.HexToAddress("0x" + strings.Repeat("a1", 20)).Hex()
	tron, _ := tronAddress(t, 0xa1)
	tronStranger, _ := tronAddress(t, 0x5e)
	return []detectedFamily{
		{name: "evm", namespace: "eip155", reference: "11155111", stream: chainevm.Stream, addressType: "evm_hex",
			decimals: 18, required: 12, customer: evm, emitted: strings.ToLower(evm),
			outsider: "0x" + strings.Repeat("5e", 20), mode: canonical.AddressCaseInsensitive},
		{name: "tron", namespace: "tron", reference: "0xcd8690dc", stream: chaintron.Stream,
			addressType: "tron_base58check", decimals: 6, required: 20, customer: tron, emitted: tron,
			outsider: tronStranger, mode: canonical.AddressExact},
		{name: "bitcoin", namespace: "bip122", reference: "00000008819873e925422c1ff0f99f7c", stream: chainbitcoin.Stream,
			addressType: "p2wpkh", decimals: 8, required: 6, customer: "tb1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0g",
			emitted: "tb1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0g", outsider: "mipcBbFg9gMiCh81Kj8tqqdgoZub1ZJRfn",
			mode: canonical.AddressExact},
		{name: "solana", namespace: "solana", reference: "EtWTRABZaYq6iMfeYKouRu166VU2xqa1", stream: chainsolana.Stream,
			addressType: "solana_base58", decimals: 9, required: 1, customer: solanaKeyOf(0xa1),
			emitted: solanaKeyOf(0xa1), outsider: solanaKeyOf(0x5e), mode: canonical.AddressExact},
		{name: "xrpl", namespace: "xrpl", reference: "1", stream: chainxrpl.Stream, addressType: "xrpl_classic",
			decimals: 6, required: 1, customer: "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			emitted: "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", outsider: "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe",
			mode: canonical.AddressExact},
	}
}

type detectedNetwork struct {
	detectedFamily
	db                   *gorm.DB
	blockchainID, native uuid.UUID
	deposit              uuid.UUID
	blocks               map[int64]uuid.UUID
}

func seedDetectedNetwork(t *testing.T, family detectedFamily, required int64) *detectedNetwork {
	t.Helper()
	n := &detectedNetwork{detectedFamily: family, db: testutil.NewPostgresDB(t), blockchainID: uuid.New(),
		deposit: uuid.New(), blocks: map[int64]uuid.UUID{}}
	n.native = provisioning.DeriveCanonicalAssetID(n.blockchainID, "native")
	chainID, coinID, metaID, walletID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	code := family.name + "-" + n.blockchainID.String()[:8]
	mustExec(t, n.db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Coin', 'C')`,
		coinID, code)
	mustExec(t, n.db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Chain', 'C', ?, true)`, chainID, code, coinID)
	mustExec(t, n.db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Detected test', 'C', 'testnet')`, n.blockchainID, chainID)
	if err := provisioning.Seed(t.Context(), n.db, []provisioning.Network{{
		BlockchainID: n.blockchainID, Namespace: family.namespace, Reference: family.reference,
		NativeDecimals: int(family.decimals), RequiredConfirmations: required,
		ProvisioningReason: "detected test", VerificationSource: "test",
	}}, "detected-test"); err != nil {
		t.Fatalf("provision the %s network: %v", family.name, err)
	}
	testutil.SeedCustodyRoot(t, n.db, metaID, n.blockchainID, "treasury-"+code)
	mustExec(t, n.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 1, 'm/0/1', now(), now())`, walletID, family.customer, metaID)
	mustExec(t, n.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type, address, status, requested_by
		) VALUES (?, ?, ?, 'customer-42', ?, ?, 'active', 'detected-test')`,
		n.deposit, n.blockchainID, walletID, family.addressType, family.customer)
	takeDetections(t, n.db)
	return n
}

// An active endpoint that takes transaction.detected: without one the lane records none.
func takeDetections(t *testing.T, db *gorm.DB) {
	t.Helper()
	mustExec(t, db, `INSERT INTO webhook_endpoints (id, url) VALUES (gen_random_uuid(), ?)`,
		"https://merchant.example.com/"+uuid.NewString())
}

func (n *detectedNetwork) block(t *testing.T, position int64) (uuid.UUID, string) {
	t.Helper()
	hash := fmt.Sprintf("0x%064x", position+0xde7ec7ed)
	if id, ok := n.blocks[position]; ok {
		return id, hash
	}
	id := uuid.New()
	mustExec(t, n.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
		id, n.blockchainID, position, hash, fmt.Sprintf("0x%064x", position-1+0xde7ec7ed))
	n.blocks[position] = id
	return id, hash
}

// An outsider pays the customer 2.5 in a new block at position, written as the scanner writes it.
func (n *detectedNetwork) pay(t *testing.T, hash string, position int64) uuid.UUID {
	t.Helper()
	blockID, blockHash := n.block(t, position)
	atomic := new(big.Int).Mul(big.NewInt(25), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n.decimals)-1), nil))
	amount, err := ledger.ExactAmountFromAtomic(atomic, n.decimals)
	if err != nil {
		t.Fatal(err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	return writeAsScanner(t, n.db, n.blockchainID, canonical.Transaction{
		TxHash: hash, Block: canonical.BlockReference{ID: &blockID, Position: position, Hash: blockHash},
		Events: []canonical.Event{{
			EventKey: hash + ":0", TxID: hash, EventKind: "native_transfer",
			EventTime: &eventTime,
			Effects: []canonical.Effect{
				{EffectKey: "to:" + n.emitted, EffectIndex: 0, ChainAssetID: n.native, Address: n.emitted,
					Amount: amount, RawAmount: atomic.String(), Kind: models.ChainEffectKindBalanceDelta},
				{EffectKey: "from:" + n.outsider, EffectIndex: 1, ChainAssetID: n.native, Address: n.outsider,
					Amount: amount.Neg(), RawAmount: "-" + atomic.String(), Kind: models.ChainEffectKindBalanceDelta},
			},
		}},
	}, canonical.WithAddressMode(n.blockchainID, n.mode))
}

// Moves the checkpoint through position and drains the confirmation lane, as its runs would.
func (n *detectedNetwork) check(t *testing.T, through int64) {
	t.Helper()
	blockID, blockHash := n.block(t, through)
	testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		mustExec(t, runtime, `
			INSERT INTO chain_sync_checkpoints (
				id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision,
				version, observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at,
				scanner_stale, scanner_lag
			) VALUES (?, ?, ?, ?, ?, ?, 1, 1, ?, ?, now(), now(), false, 0)
			ON CONFLICT (blockchain_id, stream) DO UPDATE
			   SET next_position = EXCLUDED.next_position, last_block_id = EXCLUDED.last_block_id,
			       last_block_hash = EXCLUDED.last_block_hash, observed_position = EXCLUDED.observed_position,
			       observed_hash = EXCLUDED.observed_hash, node_heads_observed_at = now(),
			       version = chain_sync_checkpoints.version + 1`,
			uuid.New(), n.blockchainID, n.stream, through+1, blockID, blockHash, through, blockHash)
		processor, err := NewProcessor(runtime, "detected-test")
		if err != nil {
			t.Fatal(err)
		}
		for run := 0; ; run++ {
			err := processor.ProcessNext(t.Context(), n.blockchainID, n.stream)
			if errors.Is(err, ErrNoTransaction) {
				return
			}
			if err != nil || run > 20 {
				t.Fatalf("confirmation run %d: %v", run, err)
			}
		}
	})
}

type detectedPayload struct {
	Status        string            `json:"status"`
	Generation    int64             `json:"generation"`
	Inclusion     string            `json:"block_hash"`
	Credits       []namedCredit     `json:"credits"`
	Confirmations map[string]*int64 `json:"confirmations"`
}

// Every transaction.detected of the transaction, oldest first.
func detectedEvents(t *testing.T, db *gorm.DB, transactionID uuid.UUID) []detectedPayload {
	t.Helper()
	var payloads []string
	if err := db.Raw(`SELECT payload::text FROM outbox_events
		 WHERE aggregate_id = ? AND event_type = 'transaction.detected' ORDER BY occurred_at, id`,
		transactionID.String()).Scan(&payloads).Error; err != nil {
		t.Fatal(err)
	}
	events := make([]detectedPayload, len(payloads))
	for index, payload := range payloads {
		if err := json.Unmarshal([]byte(payload), &events[index]); err != nil {
			t.Fatal(err)
		}
	}
	return events
}

// "type:generation" for each of the transaction's events, oldest first.
func eventSequence(t *testing.T, db *gorm.DB, transactionID uuid.UUID) []string {
	t.Helper()
	var sequence []string
	for _, event := range transactionEvents(t, lateLinkFixture{db: db, transactionID: transactionID}, "") {
		sequence = append(sequence, fmt.Sprintf("%s:%d", event.Type, event.Generation))
	}
	return sequence
}

// Each family announces a payment once, at its first check, unless that check already meets the policy: Solana and
// XRPL, at one confirmation, go straight to transaction.confirmed.
func TestADetectedPaymentIsAnnouncedOnceBeforeItConfirms(t *testing.T) {
	t.Parallel()
	for _, family := range detectedFamilies(t) {
		t.Run(family.name, func(t *testing.T) {
			n := seedDetectedNetwork(t, family, family.required)
			transactionID := n.pay(t, "0x"+strings.Repeat("d1", 32), 100)
			n.check(t, 100)
			detected := detectedEvents(t, n.db, transactionID)
			if family.required == 1 {
				if len(detected) != 0 {
					t.Fatalf("a payment its first check confirmed announced %+v", detected)
				}
				if got := eventSequence(t, n.db, transactionID); !reflect.DeepEqual(got, []string{"transaction.confirmed:1"}) {
					t.Fatalf("events = %v, want only transaction.confirmed at generation 1", got)
				}
				return
			}
			_, blockHash := n.block(t, 100)
			customer := []namedCredit{{WalletID: n.deposit.String(), ExternalID: "customer-42",
				AssetID: n.native.String(), Amount: "2.5"}}
			// Confirming shows as pending, as detected does.
			want := detectedPayload{Status: "pending", Generation: 1, Inclusion: blockHash, Credits: customer,
				Confirmations: map[string]*int64{"current": new(int64(1)), "required": new(family.required)}}
			if len(detected) != 1 || !reflect.DeepEqual(detected[0], want) {
				t.Fatalf("transaction.detected = %+v, want one %+v", detected, want)
			}
			record, err := repositoriesStore(t, n.db).GetTransaction(t.Context(), transactionID)
			if err != nil || record.State != models.ChainTransactionStateConfirming || !reflect.DeepEqual(restWallets(record), customer) {
				t.Fatalf("getTransaction = %+v (err %v), want confirming with the event's customers", record, err)
			}

			n.check(t, 101)
			if got := len(detectedEvents(t, n.db, transactionID)); got != 1 {
				t.Fatalf("a later check announced it again: %d transaction.detected", got)
			}
			n.check(t, 100+family.required-1)
			confirmed := transactionEvents(t, lateLinkFixture{db: n.db, transactionID: transactionID},
				"transaction.confirmed")
			if got := eventSequence(t, n.db, transactionID); !reflect.DeepEqual(got,
				[]string{"transaction.detected:1", "transaction.confirmed:1"}) ||
				!reflect.DeepEqual(confirmed[0].Credits, customer) {
				t.Fatalf("events = %v with confirmed customers %+v, want detected then confirmed at generation 1",
					got, confirmed[0].Credits)
			}
		})
	}
}

// With no endpoint that takes transaction.detected, the first check records none; one whose events leave it out counts
// as none, and so does a disabled one that took every type.
func TestNoDetectionIsRecordedWhenNoEndpointTakesIt(t *testing.T) {
	t.Parallel()
	n := seedDetectedNetwork(t, detectedFamilies(t)[0], 12)
	mustExec(t, n.db, `UPDATE webhook_endpoints SET events = '{transaction.confirmed,transaction.reverted}'`)
	mustExec(t, n.db, `INSERT INTO webhook_endpoints (id, url, status)
		VALUES (gen_random_uuid(), 'https://merchant.example.com/off', 'disabled')`)
	transactionID := n.pay(t, "0x"+strings.Repeat("d3", 32), 100)
	n.check(t, 100)
	var state string
	if err := n.db.Raw(`SELECT state FROM chain_transactions WHERE id = ?`, transactionID).Row().Scan(&state); err != nil {
		t.Fatal(err)
	}
	if got := len(detectedEvents(t, n.db, transactionID)); got != 0 || state != "confirming" {
		t.Fatalf("%d transaction.detected recorded for a %s payment no endpoint takes it for, want none", got, state)
	}
}

// A payment the chain loses before it confirms is reverted at its detection's generation and names no credit; seen
// again, it is detected at the next generation and confirms there.
func TestAPaymentThatLeavesTheChainBeforeItConfirmsIsRevertedAtItsDetectionsGeneration(t *testing.T) {
	t.Parallel()
	for _, family := range detectedFamilies(t) {
		t.Run(family.name, func(t *testing.T) {
			// Solana and XRPL only detect under a policy an operator raised above one.
			n := seedDetectedNetwork(t, family, 3)
			hash := "0x" + strings.Repeat("d2", 32)
			transactionID := n.pay(t, hash, 100)
			n.check(t, 100)
			n.pay(t, "0x"+strings.Repeat("d3", 32), 101)
			unseen := lateLinkFixture{db: n.db, transactionID: n.pay(t, "0x"+strings.Repeat("d4", 32), 101)}
			revertThroughTheScanner(t, unseen)
			if told := transactionEvents(t, unseen, ""); len(told) != 0 {
				t.Fatalf("a payment the merchant never heard of reverts with %+v, want no event", told)
			}
			revertThroughTheScanner(t, lateLinkFixture{db: n.db, transactionID: transactionID})
			mustExec(t, n.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE id = ?`, n.blocks[100])

			reverted := transactionEvents(t, lateLinkFixture{db: n.db, transactionID: transactionID},
				"transaction.reverted")
			_, firstHash := n.block(t, 100)
			if len(reverted) != 1 || reverted[0].Generation != 1 || reverted[0].Credits != nil ||
				reverted[0].Inclusion != firstHash {
				t.Fatalf("transaction.reverted = %+v, want one at generation 1 naming nothing but its block %s", reverted,
					firstHash)
			}

			// The new block's event takes the key of the orphan, which stays.
			mustExec(t, n.db, `UPDATE chain_events SET event_key = event_key || '#superseded:' || id WHERE chain_transaction_id = ?`,
				transactionID)
			// In a lower block than the orphan's: the revert names the one it left, not the highest.
			if again := n.pay(t, hash, 99); again != transactionID {
				t.Fatalf("the re-inclusion wrote transaction %s, want %s", again, transactionID)
			}
			n.check(t, 99)
			n.check(t, 101)
			_, blockHash := n.block(t, 99)
			detected := detectedEvents(t, n.db, transactionID)
			if len(detected) != 2 || detected[1].Generation != 2 || detected[1].Inclusion != blockHash {
				t.Fatalf("transaction.detected = %+v, want a second at generation 2 in block %s", detected, blockHash)
			}
			if got, want := eventSequence(t, n.db, transactionID), []string{"transaction.detected:1",
				"transaction.reverted:1", "transaction.detected:2", "transaction.confirmed:2"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("events = %v, want %v", got, want)
			}
			revertThroughTheScanner(t, lateLinkFixture{db: n.db, transactionID: transactionID})
			if reverted := transactionEvents(t, lateLinkFixture{db: n.db, transactionID: transactionID},
				"transaction.reverted"); len(reverted) != 2 || reverted[1].Inclusion != blockHash {
				t.Fatalf("transaction.reverted = %+v, want a second that names the block it left, %s", reverted, blockHash)
			}
		})
	}
}

func repositoriesStore(t *testing.T, db *gorm.DB) *repositories.SQLExternalAPIStore {
	t.Helper()
	store, err := repositories.NewSQLExternalAPIStore(db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// An outsider's multi-send paying 3,000 customers is announced, every customer named, by the first check's write inside
// the EVM runs, with the customers seeded after statistics were taken or with none taken.
func TestADetectionOfAPaymentToThousandsOfCustomersIsWrittenInsideTheEVMRuns(t *testing.T) {
	testutil.Budget(t)
	for _, statistics := range []string{"absent", "stale"} {
		t.Run(statistics, func(t *testing.T) {
			f := seedEVMCustomersOn(t, "97")
			raisePolicy(t, f.db, f.blockchainID, 12)
			takeDetections(t, f.db)
			if statistics == "stale" {
				mustExec(t, f.db, `ANALYZE`)
			}
			n := dustCount(3000)
			dust := dustTo(f, seedCustomers(t, f, "c8", n))
			node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12},
				payload: []chainevm.Observation{dust}, stamp: stampEVM, prefix: "0x",
				started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
			_, run := bscScanner(t, f, node)
			node.move("a", 12)
			runPast(t, f.db, f.blockchainID, chainevm.Stream, 12, 6, run, bscLeaseWait)
			processor, err := NewProcessor(runtimeConnection(t, f.db), "detected-dust")
			if err != nil {
				t.Fatal(err)
			}
			var transactionID uuid.UUID
			if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
				f.blockchainID, dust.TxHash).Row().Scan(&transactionID); err != nil {
				t.Fatal(err)
			}
			confirmWithin(t, evmConfirmation(processor, f.blockchainID), 2, func() bool {
				return len(detectedEvents(t, f.db, transactionID)) == 1
			})
			if detected := detectedEvents(t, f.db, transactionID)[0]; len(detected.Credits) != n ||
				detected.Status != "pending" {
				t.Fatalf("transaction.detected is %s naming %d customers, want pending with all %d", detected.Status,
					len(detected.Credits), n)
			}
		})
	}
}

// A policy version above the provisioned one, as the console door activates it.
func raisePolicy(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, required int64) {
	t.Helper()
	policyID := provisioning.ConfirmationPolicyID(blockchainID, 2)
	mustExec(t, db, `
		INSERT INTO confirmation_policies (id, blockchain_id, version, required_confirmation_count,
		                                   created_by, change_reason, activated_at, created_at)
		VALUES (?, ?, 2, ?, 'detected-test', 'detected test', now(), now())`,
		policyID, blockchainID, required)
	mustExec(t, db, `
		UPDATE confirmation_policy_heads
		   SET policy_id = ?, policy_version = 2
		 WHERE blockchain_id = ?`, policyID, blockchainID)
}

// Through the live scanner: its rewind reverts the payment at the detection's generation, and the fork that carries it
// again detects it at the next.
func TestTheLiveScannersReorgEndsADetectionAndTheNextForkDetectsItAgain(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomersOn(t, "97")
	raisePolicy(t, f.db, f.blockchainID, 12)
	takeDetections(t, f.db)
	deposit := chainevm.Observation{From: f.stranger, To: new(f.contract), ValueAtomic: "0",
		Logs:   []chainevm.LogObservation{erc20TransferLog(0, f.contract, f.stranger, f.customerB, 5_000_000)},
		TxHash: fmt.Sprintf("0x%064x", 0xde7), FeeAtomic: "21000000000000", Input: "0x", Succeeded: true}
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12, "b": 13},
		payload: []chainevm.Observation{deposit}, stamp: stampEVM, prefix: "0x",
		started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	_, run := bscScanner(t, f, node)
	processor, err := NewProcessor(runtimeConnection(t, f.db), "detected-live")
	if err != nil {
		t.Fatal(err)
	}
	confirm := evmConfirmation(processor, f.blockchainID)
	drain := func() {
		t.Helper()
		if _, err := confirm(); err != nil {
			t.Fatalf("a confirmation run: %v", err)
		}
	}
	node.move("a", 12)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 12, 6, run, bscLeaseWait)
	drain()
	var transactionID uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		f.blockchainID, deposit.TxHash).Row().Scan(&transactionID); err != nil {
		t.Fatal(err)
	}
	forkA := node.hash(12)
	node.move("b", 14)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 13, 6, run, bscLeaseWait)
	drain()

	if got, want := eventSequence(t, f.db, transactionID), []string{"transaction.detected:1",
		"transaction.reverted:1", "transaction.detected:2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	detected := detectedEvents(t, f.db, transactionID)
	if detected[0].Inclusion != forkA || detected[1].Inclusion != node.hash(13) ||
		*detected[1].Confirmations["current"] != 2 || detected[1].Status != "pending" {
		t.Fatalf("transaction.detected = %+v at %d confirmations, want fork a's block 12, then fork b's 13 at two of 12",
			detected, *detected[1].Confirmations["current"])
	}
}
