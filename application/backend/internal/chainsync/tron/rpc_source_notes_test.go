package tron

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
)

// Every addInternalTx note in java-tron's Program.java (develop and master, read 2026-12-01), with the
// caller, receiver and value it writes; 0xcc is the contract running the opcode.
func TestSourceClassifiesEveryNoteJavaTronWrites(t *testing.T) {
	type row struct {
		note     string
		caller   byte
		to       byte // 0 for java-tron's empty receiver
		sun      int64
		moves    bool
		selfOnly bool
	}
	rows := []row{
		{note: "call", caller: 0xcc, to: 0x33, sun: 11, moves: true},
		{note: "create", caller: 0xcc, to: 0xcd, sun: 7, moves: true},
		{note: "suicide", caller: 0xcc, to: 0x44, sun: 6_500_000, moves: true},
		// The expired unfreezes suicide already added to its own leg's value.
		{note: "withdrawExpireUnfreezeWhileSuiciding", caller: 0xcc, to: 0x44, sun: 1_500_000},
		{note: "withdrawExpireUnfreeze", caller: 0xcc, to: 0xcc, sun: 2_000_000},
		{note: "withdrawExpireUnfreezeWhileUnfreezing", caller: 0xcc, to: 0xcc, sun: 11_985_624, selfOnly: true},
		{note: "cancelAllUnfreezeV2", caller: 0xcc, to: 0xcc, sun: 0},
		{note: "withdrawExpireUnfreezeWhileCanceling", caller: 0xcc, to: 0xcc, sun: 2_000_000, selfOnly: true},
		{note: "voteWitness", caller: 0xcc, to: 0, sun: 0},
		{note: "withdrawReward", caller: 0xcc, to: 0xcc, sun: 9},
	}
	for _, resource := range []string{"Bandwidth", "Energy", "TronPower", "UnknownType"} {
		rows = append(rows,
			row{note: "freezeFor" + resource, caller: 0xcc, to: 0x22, sun: 1_000_000},
			row{note: "unfreezeFor" + resource, caller: 0xcc, to: 0x22, sun: 1_000_000},
			row{note: "freezeBalanceV2For" + resource, caller: 0xcc, to: 0xcc, sun: 3_000_000},
			row{note: "unfreezeBalanceV2For" + resource, caller: 0xcc, to: 0xcc, sun: 4_000_000},
			row{note: "delegateResourceOf" + resource, caller: 0xcc, to: 0x22, sun: 1_000_000},
			row{note: "unDelegateResourceOf" + resource, caller: 0xcc, to: 0x22, sun: 1_000_000},
		)
	}
	for _, test := range rows {
		t.Run(test.note, func(t *testing.T) {
			moves, known := internalNoteMovesSpendableTRX(test.note)
			if test.selfOnly {
				if known || !selfStakingNotes[test.note] {
					t.Fatalf("%s: known=%v self=%v, want accepted only from an account to itself",
						test.note, known, selfStakingNotes[test.note])
				}
			} else if !known || moves != test.moves {
				t.Fatalf("%s: moves=%v known=%v, want moves=%v known", test.note, moves, known, test.moves)
			}
			leg := notedLeg(test.note, test.caller, test.to, trx(test.sun))
			if test.to == 0 {
				leg.TransferToAddress = nil
			}
			info := successInfo(0x80, 0)
			info.InternalTransactions = []*core.InternalTransaction{leg}
			got := soleObservation(t, contractCall(t, 0x80, 0x11, 0xcc, 0, true), info)
			want := 0
			if test.moves {
				want = 1
			}
			if len(got.InternalTransfers) != want {
				t.Fatalf("%s legs = %#v, want %d", test.note, got.InternalTransfers, want)
			}
			if want == 1 && (got.InternalTransfers[0].From != base58Of(t, test.caller) ||
				got.InternalTransfers[0].To != base58Of(t, test.to) ||
				got.InternalTransfers[0].ValueSun != big.NewInt(test.sun).String()) {
				t.Fatalf("%s leg = %#v", test.note, got.InternalTransfers[0])
			}
		})
	}
}

// A near miss of a listed note is a note this decoder has not read; it still refuses the block by name.
func TestSourceRefusesNotesThatOnlyResembleJavaTrons(t *testing.T) {
	for _, note := range []string{
		"freezeForGold", "freezeFor", "delegateResourceOfenergy", "Call", "suicide2",
		"withdrawExpireUnfreezeWhileSleeping", "unfreezeBalanceV2ForBandwidthAndEnergy",
	} {
		info := successInfo(0x81, 0)
		leg := notedLeg(note, 0xcc, 0xcc, trx(1))
		info.InternalTransactions = []*core.InternalTransaction{leg}
		rpc := &fakeTronRPC{
			blocks: map[int64]*api.BlockExtention{
				60: testBlock(60, 60, 59, contractCall(t, 0x81, 0x11, 0xcc, 0, true)),
			},
			infos: map[int64][]*core.TransactionInfo{60: {info}},
		}
		// A new note may name no receiver, as voteWitness does.
		for _, leg.TransferToAddress = range [][]byte{rawAddress(0xcc), nil} {
			_, err := newTestSource(t, rpc).Block(context.Background(), 60)
			if err == nil || !strings.Contains(err.Error(), "note \""+note+"\" this decoder cannot classify") {
				t.Fatalf("note %q to %x: error = %v, want a named refusal", note, leg.TransferToAddress, err)
			}
		}
	}
}

// java-tron names both ends of every leg that moves TRX: without one it is the node's answer, never a person's to skip.
func TestSourceRefusesAMovingLegWithoutAnEnd(t *testing.T) {
	for end, spoil := range map[string]func(*core.InternalTransaction){
		"caller":    func(leg *core.InternalTransaction) { leg.CallerAddress = nil },
		"recipient": func(leg *core.InternalTransaction) { leg.TransferToAddress = nil },
	} {
		info := successInfo(0x81, 0)
		leg := notedLeg("call", 0xcc, 0x33, trx(1))
		spoil(leg)
		info.InternalTransactions = []*core.InternalTransaction{leg}
		_, err := newTestSource(t, &fakeTronRPC{
			blocks: map[int64]*api.BlockExtention{60: testBlock(60, 60, 59, contractCall(t, 0x81, 0x11, 0xcc, 0, true))},
			infos:  map[int64][]*core.TransactionInfo{60: {info}},
		}).Block(context.Background(), 60)
		if _, named := errors.AsType[*scan.ReadFailure](err); err == nil || named ||
			!strings.Contains(err.Error(), "internal transaction 0 "+end) {
			t.Errorf("a leg without its %s: %v, want it refused and not named for a skip", end, err)
		}
	}
}

// An unclassified note waits under the unreadable reason, and a skip leaves out that transaction alone.
func TestAnUnclassifiedNoteIsSkippedOnlyInItsBlock(t *testing.T) {
	info := successInfo(0x83, 0)
	info.InternalTransactions = []*core.InternalTransaction{
		notedLeg("withdrawExpireUnfreezeWhileSleeping", 0xcc, 0x44, trx(1))}
	rpc := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{61: testBlock(61, 61, 60,
			contractCall(t, 0x83, 0x11, 0xcc, 0, true), transferTransaction(t, 0x84, 0x11, 0x22, 5))},
		infos: map[int64][]*core.TransactionInfo{61: {info, successInfo(0x84, 0)}},
	}
	read := func(skips *skipped) (scan.BlockEnvelope[Observation], error) {
		source, err := NewRPCSource(rpc, RPCSourceConfig{Skipped: skips.by})
		if err != nil {
			t.Fatal(err)
		}
		return source.Block(context.Background(), 61)
	}
	header, err := newTestSource(t, rpc).Header(context.Background(), 61)
	if err != nil {
		t.Fatal(err)
	}
	txID := hex.EncodeToString(rawHash(0x83))

	_, err = read(&skipped{})
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != ContractUnreadable ||
		!strings.Contains(err.Error(), txID) || !strings.Contains(err.Error(), header.Hash) {
		t.Fatalf("error = %v, want a %s read failure naming the transaction and block", err, ContractUnreadable)
	}
	if _, err := read(&skipped{transaction: txID, block: strings.Repeat("ab", 32)}); !errors.As(err, &named) {
		t.Fatalf("a skip in another block let this one through: %v", err)
	}
	envelope, err := read(&skipped{transaction: txID, block: header.Hash})
	if err != nil || len(envelope.Observations) != 1 || envelope.Observations[0].TxHash == txID {
		t.Fatalf("skipped block: %#v, %v; want the other transaction alone", envelope.Observations, err)
	}
}

// A contract cancels its unfreezes, pays out, and self-destructs to 0x44: the ledger moves every leg java-tron
// wrote. The suicide leg carries balance and expired unfreezes; WhileSuiciding repeats the latter. A legacy V1
// stake reaches 0x44 with no leg, so only a balance reconciliation sees it.
func TestDecodeMovingNotesPostWhatTheNodeMoved(t *testing.T) {
	const balance, expired, cancelled = 5_000_000, 1_500_000, 2_000_000
	info := successInfo(0x82, 0)
	info.ContractAddress = rawAddress(0xcc)
	info.InternalTransactions = []*core.InternalTransaction{
		notedLeg("call", 0xcc, 0x33, trx(11)),
		notedLeg("create", 0xcc, 0xcd, trx(7)),
		notedLeg("cancelAllUnfreezeV2", 0xcc, 0xcc, trx(0)),
		notedLeg("withdrawExpireUnfreezeWhileCanceling", 0xcc, 0xcc, trx(cancelled)),
		notedLeg("suicide", 0xcc, 0x44, trx(balance+expired)),
		notedLeg("withdrawExpireUnfreezeWhileSuiciding", 0xcc, 0x44, trx(expired)),
	}
	observation := soleObservation(t, contractCall(t, 0x82, 0x11, 0xcc, 0, true), info)
	decoder, nativeID, _ := testDecoder(t)
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	deltas := map[string]*big.Int{}
	total := new(big.Int)
	for _, event := range decoded.Events {
		if event.EventKind != EventKindNativeTransfer {
			t.Fatalf("event %#v, want only native transfers", event)
		}
		for _, effect := range event.Effects {
			amount, ok := new(big.Int).SetString(effect.RawAmount, 10)
			if !ok || effect.ChainAssetID != nativeID {
				t.Fatalf("effect %#v", effect)
			}
			if deltas[effect.Address] == nil {
				deltas[effect.Address] = new(big.Int)
			}
			deltas[effect.Address].Add(deltas[effect.Address], amount)
			total.Add(total, amount)
		}
	}
	want := map[string]int64{
		base58Of(t, 0x33): 11,
		base58Of(t, 0xcd): 7,
		base58Of(t, 0x44): balance + expired,
		base58Of(t, 0xcc): -(11 + 7 + balance + expired),
	}
	if total.Sign() != 0 || len(deltas) != len(want) {
		t.Fatalf("deltas = %v (sum %s), want %v", deltas, total, want)
	}
	for address, sun := range want {
		if deltas[address] == nil || deltas[address].Int64() != sun {
			t.Fatalf("%s moved %v, want %d (all deltas %v)", address, deltas[address], sun, deltas)
		}
	}
}
