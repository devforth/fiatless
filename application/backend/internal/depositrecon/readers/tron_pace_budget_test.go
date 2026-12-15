package readers

import (
	"context"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/client/credits"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A clock scale times real: the pacer's day passes in minutes while the runs keep their own real deadlines.
type scaledClock struct {
	start, base time.Time
	scale       float64
}

func (c *scaledClock) now() time.Time {
	return c.base.Add(time.Duration(float64(time.Since(c.start)) * c.scale))
}

func (c *scaledClock) real(d time.Duration) time.Duration { return time.Duration(float64(d) / c.scale) }

func (c *scaledClock) sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(c.real(d))
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A free plan's node: each call waits on the account's pacer, as the gRPC interceptor makes it, then a 150 ms round trip.
type freePlanTron struct {
	clock *scaledClock
	pacer *credits.Pacer
}

func (n *freePlanTron) call(ctx context.Context, method string) error {
	if err := n.pacer.Wait(ctx, method); err != nil {
		return err
	}
	return n.clock.sleep(ctx, 150*time.Millisecond)
}

func (n *freePlanTron) SolidifiedHead(ctx context.Context) (scan.Head, error) {
	return scan.Head{Position: 10}, n.call(ctx, credits.SolidifiedHeadMethod)
}

func (n *freePlanTron) SolidifiedBalance(ctx context.Context, _ string) (*big.Int, error) {
	return new(big.Int), n.call(ctx, "/protocol.WalletSolidity/GetAccount")
}

func (n *freePlanTron) TRC20Balance(ctx context.Context, _, _ string) (*big.Int, error) {
	return new(big.Int), n.call(ctx, "/protocol.WalletSolidity/TriggerConstantContract")
}

// count wallets holding a native asset and a requested token, never read, history walked, and a scanner through 10.
func seedDueWallets(t *testing.T, count int) (*gorm.DB, uuid.UUID) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	network, coinID, tokenCoinID, chainID, metaID, token := uuid.New(), uuid.New(), uuid.New(), uuid.New(),
		uuid.New(), uuid.New()
	suffix := network.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Coin', 'CN'), (?, ?, 'Tok', 'TK')`,
		coinID, "cn-"+suffix, tokenCoinID, "tk-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, 'Chain', 'CN', ?, true)`,
		chainID, "eip155-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Pace test', 'CN', 'testnet')`,
		network, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: network, Namespace: "eip155", Reference: "11155111", NativeDecimals: 18,
		RequiredConfirmations: 1, ProvisioningReason: "pace test", VerificationSource: "test",
	}}, "pace-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	contract := "0xaa8e23fb1079ea71e0a56f48a2aa51851d8433d0"
	testutil.MustExec(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, asset_key, standard, amount_model, decimals, identity, registered_revision, coin_id,
			state, deposit_enabled, verified_position
		) VALUES (?, ?, ?, 'evm_erc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1, ?,
		          'active', true, 0)`, token, network, "evm_erc20:"+contract, contract, tokenCoinID)
	testutil.SeedCustodyRoot(t, db, metaID, network, "0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA")
	testutil.MustExec(t, db, `
		WITH made AS (
		    INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		    SELECT gen_random_uuid(), '0x' || lpad(to_hex(n), 40, '0'), ?, n, 'm/44h/60h/0h/0/' || n, now(), now()
		      FROM generate_series(1, ?) AS n
		    RETURNING id, address)
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type, address, status, requested_by,
			history_sync_status, history_sync_completed_at
		) SELECT id, ?, id, 'due-' || address, 'default', address, 'active', 'pace test', 'completed', now() FROM made`,
		metaID, count, network)
	testutil.MustExec(t, db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id)
		SELECT id, blockchain_id, ? FROM deposit_wallets WHERE blockchain_id = ?`, token, network)
	for position := int64(1); position <= 10; position++ {
		testutil.MustExec(t, db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
			VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
			uuid.New(), network, position, blockHash(position), blockHash(position-1))
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision, version,
			observed_position, observed_hash, finalized_position, finalized_hash, node_heads_observed_at,
			last_successful_scan_at, scanner_stale, scanner_lag
		) SELECT ?, ?, 'live:eip155:canonical:v1', 11, id, block_hash, 1, 1, 10, block_hash, 10, block_hash,
		         now(), now(), false, 0
		    FROM chain_blocks WHERE blockchain_id = ? AND position = 10`, uuid.New(), network, network)
	return db, network
}

// The Tron reconciliation on a free plan, as its task runs it: a run every two minutes under a 60 s timeout, on the
// balance checks' share of the account's pacer, beside a scanner paying cheap mode's idle spend (a 495-credit range
// every 30 s) on the same pacer, at 15 times real. Many wallets due at once, as a bulk creation or dust to each leaves
// them: every run keeps what it read and is clean, and the scanner keeps its pace.
func TestTronBalanceChecksAdvanceEveryRunBesideTheScannerOnAFreePlan(t *testing.T) {
	testutil.Budget(t)
	const runs, scale = 10, 15
	for _, shape := range []struct {
		name    string
		wallets int
		fresh   bool
	}{
		{"1,000 wallets due, both shares spent", 1000, false},
		{"1,000 wallets due, a fresh start", 1000, true},
		{"150 wallets due, both shares spent", 150, false},
		{"100 wallets due, a fresh start", 100, true},
	} {
		t.Run(shape.name, func(t *testing.T) {
			db, network := seedDueWallets(t, shape.wallets)
			clock := &scaledClock{start: time.Now(), base: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC), scale: scale}
			dayTokens := 0.0
			if shape.fresh {
				dayTokens = 100_000
			}
			pacer := credits.NewPacerOn(clock.now, clock.sleep, dayTokens)
			pacer.SetPlan(true, credits.DefaultPerSecond)
			check := credits.BalanceCheck(context.Background())
			// Balance reads spend the checks' share, until one waits for it.
			for waited := time.Duration(0); !shape.fresh && waited < 5*time.Second; {
				before := clock.now()
				if err := pacer.Wait(check, "/protocol.WalletSolidity/GetAccount"); err != nil {
					t.Fatal(err)
				}
				waited = clock.now().Sub(before)
			}
			node := &freePlanTron{clock: clock, pacer: pacer}

			stop := make(chan struct{})
			var scanner sync.WaitGroup
			var mu sync.Mutex
			began, ranges := clock.now(), 0
			scanner.Go(func() {
				methods := []string{credits.BlockRangeMethod, credits.LogsMethod, credits.BlockNumberMethod,
					credits.HeadMethod}
				for next := clock.now(); ; next = next.Add(30 * time.Second) {
					select {
					case <-stop:
						return
					default:
					}
					if wait := next.Sub(clock.now()); wait > 0 {
						_ = clock.sleep(context.Background(), wait)
					}
					for _, method := range methods {
						if err := pacer.Wait(context.Background(), method); err != nil {
							t.Errorf("the scanner's %s: %v", method, err)
							return
						}
					}
					mu.Lock()
					ranges++
					mu.Unlock()
				}
			})
			defer func() { close(stop); scanner.Wait() }()

			read := Tron(node)
			for run := 1; run <= runs; run++ {
				asked := 0
				var started time.Time
				if err := db.Raw(`SELECT clock_timestamp()`).Row().Scan(&started); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(check, clock.real(time.Minute))
				err := depositrecon.Run(ctx, db, network, func(ctx context.Context, wallets []depositrecon.Wallet) (
					[]depositrecon.Reading, error) {
					asked = len(wallets)
					return read(ctx, wallets)
				})
				cancel()
				var recorded int64
				if err := db.Raw(`SELECT count(*) FROM deposit_balance_readings WHERE blockchain_id = ? AND read_at >= ?`,
					network, started).Row().Scan(&recorded); err != nil {
					t.Fatal(err)
				}
				t.Logf("run %d: %d wallets due to it, %d readings recorded, err %v", run, asked, recorded, err)
				if err != nil || asked > 0 && recorded == 0 {
					t.Errorf("run %d of %d due wallets recorded %d readings and returned %v; want each run clean and "+
						"keeping what it read", run, asked, recorded, err)
				}
				_ = clock.sleep(context.Background(), time.Minute)
			}
			mu.Lock()
			behind := int(clock.now().Sub(began)/(30*time.Second)) + 1 - ranges
			mu.Unlock()
			t.Logf("the scanner read %d ranges in %s, %d behind its schedule", ranges, clock.now().Sub(began).Round(time.Second),
				behind)
			if behind > 2 {
				t.Fatalf("the scanner fell %d ranges behind beside the balance checks: they took its share", behind)
			}
		})
	}
}
