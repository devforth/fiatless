package treasurycustody

import (
	"math/big"
	"testing"

	"github.com/shopspring/decimal"
)

func amount(value string) decimal.Decimal { return decimal.RequireFromString(value) }

func pointer(value string) *decimal.Decimal {
	parsed := amount(value)
	return &parsed
}

// Each family's payable is the smaller of the ledger's and the gate's headroom, net of its fee and floor.
func TestPayableIsWhatTheGatesAdmit(t *testing.T) {
	xrpl := &PayoutCeiling{Fee: big.NewInt(20), TokenFee: big.NewInt(20), LedgerFee: big.NewInt(20)}
	solana := &PayoutCeiling{
		Fee: big.NewInt(5_000), TokenFee: big.NewInt(5_000 + 2_039_280), LedgerFee: big.NewInt(5_000),
		Floor: big.NewInt(890_880),
	}
	tron := &PayoutCeiling{
		Fee: big.NewInt(10_000_000), TokenFee: big.NewInt(25_000_000), LedgerFee: big.NewInt(10_000_000),
	}
	evm := &PayoutCeiling{Fee: big.NewInt(1_000_000_000_000_000), TokenFee: big.NewInt(1_000_000_000_000_000),
		LedgerFee: big.NewInt(1_000_000_000_000_000)}
	// A P2WPKH treasury: its change output, and the dust below which change goes to the miner.
	bitcoin := &PayoutCeiling{
		SatPerVByte: 10, FixedVBytes: 53, InputVBytes: 68, MaxInputs: 2, ChangeVBytes: 31, ChangeDust: 294,
	}

	for _, test := range []struct {
		name string
		in   PayableInputs
		want string
	}{
		{"XRP: the ledger is the smaller, less the fee it holds", PayableInputs{
			Namespace: "xrpl", Payable: true, Native: true, NativeDecimals: 6, Ceiling: xrpl,
			Ledger: amount("100"), NativeTreasury: pointer("310.99989"),
		}, "99.99998"},
		{"XRP: the reserve-net reading less other payouts' holds and the fee", PayableInputs{
			Namespace: "xrpl", Payable: true, Native: true, NativeDecimals: 6, Ceiling: xrpl,
			Ledger: amount("500"), NativeTreasury: pointer("310.99989"), NativeHeld: amount("10"),
		}, "300.99987"},
		{"an XRPL issued currency waits on the XRP fee", PayableInputs{
			Namespace: "xrpl", Payable: true, NativeDecimals: 6, Ceiling: xrpl,
			Ledger: amount("50"), NativeLedger: amount("1"), Treasury: pointer("80"),
			NativeTreasury: pointer("0.000019"),
		}, "0"},
		{"an issuer's own currency has no line", PayableInputs{
			Namespace: "xrpl", Payable: true, NativeDecimals: 6, Ceiling: xrpl, Unlimited: true,
			Ledger: amount("50"), NativeLedger: amount("1"), NativeTreasury: pointer("1"),
		}, "50"},
		{"SOL keeps its rent-exempt minimum", PayableInputs{
			Namespace: "solana", Payable: true, Native: true, NativeDecimals: 9, Ceiling: solana,
			Ledger: amount("100"), NativeTreasury: pointer("1"),
		}, "0.99910412"},
		{"an SPL payout may pay the destination's token account", PayableInputs{
			Namespace: "solana", Payable: true, NativeDecimals: 9, Ceiling: solana,
			Ledger: amount("100"), NativeLedger: amount("1"), Treasury: pointer("40"), Held: amount("15"),
			NativeTreasury: pointer("0.002935159"),
		}, "0"},
		{"an SPL payout with the rent covered", PayableInputs{
			Namespace: "solana", Payable: true, NativeDecimals: 9, Ceiling: solana,
			Ledger: amount("100"), NativeLedger: amount("1"), Treasury: pointer("40"), Held: amount("15"),
			NativeTreasury: pointer("0.00293516"),
		}, "25"},
		{"TRX less the fee ceiling and the consolidation fee holds", PayableInputs{
			Namespace: "tron", Payable: true, Native: true, NativeDecimals: 6, Ceiling: tron,
			Ledger: amount("2061.889039"), NativeTreasury: pointer("2061.889039"), NativeHeld: amount("1"),
		}, "2050.889039"},
		{"a TRC-20 payout needs the fee limit on top", PayableInputs{
			Namespace: "tron", Payable: true, NativeDecimals: 6, Ceiling: tron,
			Ledger: amount("7"), NativeLedger: amount("30"), Treasury: pointer("9"),
			NativeTreasury: pointer("24.999999"),
		}, "0"},
		{"a TRC-20 payout waits until the TRX ledger covers its fee", PayableInputs{
			Namespace: "tron", Payable: true, NativeDecimals: 6, Ceiling: tron,
			Ledger: amount("7"), NativeLedger: amount("9.999999"), Treasury: pointer("9"),
			NativeTreasury: pointer("100"),
		}, "0"},
		{"a ledger short of the fee pays nothing", PayableInputs{
			Namespace: "xrpl", Payable: true, Native: true, NativeDecimals: 6, Ceiling: xrpl,
			Ledger: amount("0.000019"), NativeTreasury: pointer("310"),
		}, "0"},
		{"ETH on an unread treasury pays nothing", PayableInputs{
			Namespace: "eip155", Payable: true, Native: true, NativeDecimals: 18, Ceiling: evm,
			Ledger: amount("1"),
		}, "0"},
		{"ETH: the ledger holds the fee ceiling", PayableInputs{
			Namespace: "eip155", Payable: true, Native: true, NativeDecimals: 18, Ceiling: evm,
			Ledger: amount("0.3"), NativeTreasury: pointer("5"),
		}, "0.299"},
		{"an ERC-20 payout waits until the ETH ledger covers the fee ceiling", PayableInputs{
			Namespace: "eip155", Payable: true, NativeDecimals: 18, Ceiling: evm,
			Ledger: amount("100"), NativeLedger: amount("0.000999999999999999"), Treasury: pointer("100"),
			NativeTreasury: pointer("5"),
		}, "0"},
		{"an ERC-20 payout with the ETH ledger at the fee ceiling", PayableInputs{
			Namespace: "eip155", Payable: true, NativeDecimals: 18, Ceiling: evm,
			Ledger: amount("100"), NativeLedger: amount("0.001"), Treasury: pointer("100"),
			NativeTreasury: pointer("5"),
		}, "100"},
		{"Bitcoin: the best prefix of coins net of its fee at the ceiling rate", PayableInputs{
			Namespace: "bip122", Payable: true, Native: true, NativeDecimals: 8, Ceiling: bitcoin,
			Ledger: amount("1"), Coins: []int64{100_000, 50_000, 40_000},
		}, "0.0014811"},
		// One coin: 100_000 sat less 10 * (53 + 68 + 31) and the 294 of dust.
		{"Bitcoin: a ledger below the coins holds the fee with change", PayableInputs{
			Namespace: "bip122", Payable: true, Native: true, NativeDecimals: 8, Ceiling: bitcoin,
			Ledger: amount("0.001"), Coins: []int64{100_000, 50_000, 40_000},
		}, "0.00098186"},
		{"Bitcoin: a ledger short of every fee pays nothing", PayableInputs{
			Namespace: "bip122", Payable: true, Native: true, NativeDecimals: 8, Ceiling: bitcoin,
			Ledger: amount("0.00001814"), Coins: []int64{100_000, 50_000, 40_000},
		}, "0"},
		{"no payout lane", PayableInputs{
			Namespace: "tron", Payable: true, Native: true, NativeDecimals: 6,
			Ledger: amount("5"), NativeTreasury: pointer("5"),
		}, "0"},
		{"a standard no lane sends", PayableInputs{
			Namespace: "solana", NativeDecimals: 9, Ceiling: solana,
			Ledger: amount("5"), NativeLedger: amount("1"), Treasury: pointer("5"), NativeTreasury: pointer("1"),
		}, "0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := Payable(test.in); !got.Equal(amount(test.want)) {
				t.Fatalf("payable = %s, want %s", got, test.want)
			}
		})
	}
}
