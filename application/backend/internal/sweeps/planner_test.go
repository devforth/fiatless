package sweeps

import (
	"context"
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

func atomicOf(t *testing.T, text string) *big.Int {
	t.Helper()
	value, ok := new(big.Int).SetString(text, 10)
	if !ok {
		t.Fatalf("%q is not an integer", text)
	}
	return value
}

func rowsFrom(rows []plannedRow, wallet uuid.UUID, kind string) []plannedRow {
	var found []plannedRow
	for _, row := range rows {
		if kind == "gas_top_up" && row.Kind == kind || row.Wallet != nil && *row.Wallet == wallet && row.Kind == kind {
			found = append(found, row)
		}
	}
	return found
}

// A sweep moves what the ledger confirmed less its own fee where the source pays it: amount + max fee is the balance.
func requireNativeSweep(t *testing.T, f *plannerFixture, rows []plannedRow, wallet uuid.UUID, address string,
	balance *big.Int, sourcePays bool) {
	t.Helper()
	sweeps := rowsFrom(rows, wallet, "sweep")
	if len(sweeps) != 1 {
		t.Fatalf("%s: %d native sweeps from %s, want 1: %+v", f.seed.name, len(sweeps), address, rows)
	}
	sweep := sweeps[0]
	moved := atomicOf(t, sweep.Atomic)
	if sweep.MaxFee == nil || sweep.Asset != f.native || *sweep.Source != address ||
		sweep.Destination != f.seed.treasury || sweep.After != nil || sweep.Status != "queued" || sweep.Attempts != 20 {
		t.Fatalf("%s: the native sweep is %+v", f.seed.name, sweep)
	}
	if sourcePays {
		moved.Add(moved, atomicOf(t, *sweep.MaxFee))
	}
	if moved.Cmp(balance) != 0 {
		t.Fatalf("%s: the sweep moves %s with fee %s, want %s in all", f.seed.name, sweep.Atomic, *sweep.MaxFee, balance)
	}
}

// Every family's rows from one pass: a native sweep, a token sweep behind the gas top-up it needs (EVM and Tron) or
// alone (Solana), and a below-policy verdict; the schema checks each row, and the runtime role writes them.
func TestAPassQueuesEachFamilysRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, seed := range []plannerSeed{evmPlannerSeed(), tronPlannerSeed(), solanaPlannerSeed(), xrplPlannerSeed()} {
		t.Run(seed.name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, seed)
			native, nativeAddress := f.wallet(t, f.native)
			dust, dustAddress := f.wallet(t, f.native)
			f.credit(t, native, f.native, "25")
			f.credit(t, dust, f.native, "0.000001")
			scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(seed.nativeDecimals)), nil)
			scale.Mul(scale, big.NewInt(25))
			var token uuid.UUID
			var tokenAddress string
			if f.token != uuid.Nil {
				// Created without a list: the planner reaches the token through the all-assets arm.
				token, tokenAddress = f.wallet(t)
				f.credit(t, token, f.token, "9")
			}
			var family Family
			sourcePays := true
			switch seed.name {
			case "ethereum":
				node := newPlannerEVMNode(seed.treasury)
				node.native[common.HexToAddress(nativeAddress)] = scale
				node.native[common.HexToAddress(dustAddress)] = units(1e12)
				node.tokens[common.HexToAddress(tokenAddress)] = units(9_000_000)
				family = f.evmFamily(node)
			case "tron":
				node := newPlannerTronNode()
				node.trx[nativeAddress], node.trx[dustAddress] = scale, units(1)
				node.tokens[tokenAddress] = units(9_000_000)
				family = f.tronFamily(node)
			case "solana":
				node := &plannerSolanaNode{fakeSolanaNode: fakeSolanaNode{reference: seed.reference},
					lamports: map[string]*big.Int{nativeAddress: scale, dustAddress: units(1_000)},
					tokens:   map[string]*big.Int{tokenAddress: units(9_000_000)}}
				family, sourcePays = f.solanaFamily(node), false
			case "xrpl":
				reserve := XRPLAccount{ReserveBaseDrops: 1_000_000, ReserveIncrementDrops: 200_000}
				source, small := reserve, reserve
				source.BalanceDrops, small.BalanceDrops = scale.Int64(), 1
				family = f.xrplFamily(&plannerXRPLNode{reference: seed.reference, accounts: map[string]XRPLAccount{
					nativeAddress: source, dustAddress: small, seed.treasury: {BalanceDrops: 50_000_000}}})
			}
			if err := f.planner(t, family).Tick(ctx); err != nil {
				t.Fatal(err)
			}
			rows := f.rows(t)
			balance := new(big.Int).Set(scale)
			if seed.name == "xrpl" {
				balance.Sub(balance, units(1_000_000))
			}
			requireNativeSweep(t, f, rows, native, nativeAddress, balance, sourcePays)
			if verdict := f.verdict(t, dust, f.native); verdict != string(VerdictBelowThreshold) {
				t.Fatalf("%s: the wallet at its minimum has the verdict %q, want below_threshold", seed.name, verdict)
			}
			if f.token == uuid.Nil {
				if len(rows) != 1 {
					t.Fatalf("%s: %d rows, want the native sweep alone: %+v", seed.name, len(rows), rows)
				}
				return
			}
			sweeps := rowsFrom(rows, token, "sweep")
			if len(sweeps) != 1 || sweeps[0].Asset != f.token || sweeps[0].Atomic != "9000000" ||
				*sweeps[0].Source != tokenAddress || sweeps[0].Destination != seed.treasury || sweeps[0].MaxFee == nil {
				t.Fatalf("%s: the token sweep is %+v", seed.name, sweeps)
			}
			topUps := rowsFrom(rows, uuid.Nil, "gas_top_up")
			if seed.name == "solana" {
				// The treasury pays the fee and any rent in the same transaction: no top-up (SOL-09).
				if len(topUps) != 0 || sweeps[0].After != nil {
					t.Fatalf("solana: a token sweep needs no top-up, yet %+v", rows)
				}
				return
			}
			// The source holds no native, so the top-up is exactly the token leg's fee ceiling.
			if len(topUps) != 1 || topUps[0].Asset != f.native || topUps[0].Destination != tokenAddress ||
				topUps[0].Source != nil || topUps[0].MaxFee != nil || topUps[0].Attempts != 10 ||
				sweeps[0].After == nil || *sweeps[0].After != topUps[0].ID || topUps[0].Atomic != *sweeps[0].MaxFee {
				t.Fatalf("%s: the token sweep's top-up is %+v for %+v", seed.name, topUps, sweeps[0])
			}
			testutil.CheckCustodyTotals(t, f.db)
		})
	}
}
