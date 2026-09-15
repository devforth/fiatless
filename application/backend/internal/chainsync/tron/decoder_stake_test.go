package tron

import (
	"testing"

	"fiatless/internal/models"
)

// The native balance this ledger tracks is SPENDABLE TRX -- the number the node
// answers for GetAccount and the sweep's head-balance guard compares against.
// Tron's staking system moves spendable TRX without a TransferContract, so a
// ledger that only reads transfers drifts from the chain by exactly the staked
// amount. Measured on Nile before this existed: an address reported 163.000000
// TRX confirmed while the chain showed 0, and the whole difference was two
// FreezeBalanceV2Contract transactions of 159 + 4 TRX.

// TestDecodeFreezeDebitsTheStakerAsABalanceDelta pins the outbound half: a
// successful freeze is a balance delta on the owner, in the native asset, and
// it is a delta the balance view already sums (kind balance_delta), so no
// schema knows anything new.
func TestDecodeFreezeDebitsTheStakerAsABalanceDelta(t *testing.T) {
	decoder, nativeID, _ := testDecoder(t)
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(20), BlockHash: testTxHash(21), BlockNumber: 700,
		ContractType: ContractTypeFreezeBalanceV2, From: senderBase58,
		StakedSun: "159000000", FeeSun: "0", Succeeded: true,
	})
	if err != nil {
		t.Fatalf("decode freeze: %v", err)
	}
	// A freeze paid for with bandwidth costs nothing, so the stake is the ONLY
	// event: a fee of zero must not produce a zero-amount fee effect.
	if len(decoded.Events) != 1 {
		t.Fatalf("events = %d, want exactly the stake: %#v", len(decoded.Events), decoded.Events)
	}
	stake := decoded.Events[0]
	if stake.EventKind != EventKindNativeStake || stake.EventKey != "tron:"+normalizedTestTxHash(t, 20)+":stake" {
		t.Fatalf("stake event = %#v", stake)
	}
	if len(stake.Effects) != 1 {
		t.Fatalf("stake effects = %#v, want one debit on the owner", stake.Effects)
	}
	debit := stake.Effects[0]
	if debit.Kind != models.ChainEffectKindBalanceDelta || debit.ChainAssetID != nativeID {
		t.Fatalf("stake effect kind/asset = %s / %s", debit.Kind, debit.ChainAssetID)
	}
	if debit.Address != senderBase58 || debit.EffectKey != "staker:"+senderBase58 || debit.EffectIndex != 0 {
		t.Fatalf("stake effect identity = %#v", debit)
	}
	if debit.RawAmount != "-159000000" || debit.Amount.String() != "-159" {
		t.Fatalf("stake amounts = %s / %s, want -159000000 / -159", debit.RawAmount, debit.Amount.String())
	}
}

// TestDecodeReleaseCreditsTheStaker pins the inbound half: TRX the staking
// system hands back (an expired unfreeze withdrawn, a v1 unfreeze, a reward
// claim) is a positive delta on the owner.
func TestDecodeReleaseCreditsTheStaker(t *testing.T) {
	decoder, nativeID, _ := testDecoder(t)
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(22), BlockHash: testTxHash(23), BlockNumber: 701,
		ContractType: ContractTypeWithdrawExpireUnfreeze, From: senderBase58,
		ReleasedSun: "163000000", FeeSun: "0", Succeeded: true,
	})
	if err != nil {
		t.Fatalf("decode release: %v", err)
	}
	if len(decoded.Events) != 1 || decoded.Events[0].EventKind != EventKindNativeStake {
		t.Fatalf("events = %#v", decoded.Events)
	}
	credit := decoded.Events[0].Effects[0]
	if credit.Kind != models.ChainEffectKindBalanceDelta || credit.ChainAssetID != nativeID ||
		credit.Address != senderBase58 || credit.EffectKey != "staker:"+senderBase58 {
		t.Fatalf("release effect = %#v", credit)
	}
	if credit.RawAmount != "163000000" || credit.Amount.String() != "163" {
		t.Fatalf("release amounts = %s / %s", credit.RawAmount, credit.Amount.String())
	}
}

// TestDecodeFailedFreezeChargesOnlyFee: the contract still names the amount
// the owner ASKED to freeze, but nothing moved, so only the fee posts.
func TestDecodeFailedFreezeChargesOnlyFee(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(24), BlockHash: testTxHash(25), BlockNumber: 702,
		ContractType: ContractTypeFreezeBalanceV2, From: senderBase58,
		StakedSun: "4000000", FeeSun: "280000", Succeeded: false,
	})
	if err != nil {
		t.Fatalf("decode failed freeze: %v", err)
	}
	if len(decoded.Events) != 1 || decoded.Events[0].EventKind != EventKindTransactionFee {
		t.Fatalf("failed freeze events = %#v, want only the fee", decoded.Events)
	}
}

// TestDecodeUnfreezeV2MovesNothingSpendable pins Stake 2.0's shape: an unfreeze
// moves TRX from staked to UNLOCKING, which is still not spendable, so it is
// deliberately not a delta. The spendable credit comes later, from the
// WithdrawExpireUnfreeze that the owner sends after the lock period.
func TestDecodeUnfreezeV2MovesNothingSpendable(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(26), BlockHash: testTxHash(27), BlockNumber: 703,
		ContractType: ContractTypeUnfreezeBalanceV2, From: senderBase58,
		FeeSun: "0", Succeeded: true,
	})
	if err != nil {
		t.Fatalf("decode unfreeze v2: %v", err)
	}
	if len(decoded.Events) != 0 {
		t.Fatalf("unfreeze v2 produced events %#v; unlocking TRX is not spendable", decoded.Events)
	}
}

// TestDecodeStakeMovementsRefuseTheWrongShape: a stake amount is only
// meaningful on a staking contract, and a transaction moves spendable TRX in
// one direction, so both set at once is a source bug, not a transaction.
func TestDecodeStakeMovementsRefuseTheWrongShape(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	recipient := payeeBase58
	for _, test := range []struct {
		name        string
		observation Observation
	}{
		{"stake on a plain transfer", Observation{
			TxHash: testTxHash(30), BlockHash: testTxHash(31), BlockNumber: 704,
			ContractType: ContractTypeTransfer, From: senderBase58, To: &recipient,
			ValueSun: "1000", StakedSun: "5", FeeSun: "0", Succeeded: true,
		}},
		{"release on a contract call", Observation{
			TxHash: testTxHash(32), BlockHash: testTxHash(33), BlockNumber: 705,
			ContractType: ContractTypeTriggerSmart, From: senderBase58, To: &recipient,
			ReleasedSun: "5", FeeSun: "0", Succeeded: true,
		}},
		{"staked and released in one transaction", Observation{
			TxHash: testTxHash(34), BlockHash: testTxHash(35), BlockNumber: 706,
			ContractType: ContractTypeFreezeBalanceV2, From: senderBase58,
			StakedSun: "5", ReleasedSun: "5", FeeSun: "0", Succeeded: true,
		}},
		{"signed staked amount", Observation{
			TxHash: testTxHash(36), BlockHash: testTxHash(37), BlockNumber: 707,
			ContractType: ContractTypeFreezeBalanceV2, From: senderBase58,
			StakedSun: "-5", FeeSun: "0", Succeeded: true,
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := decoder.Decode(test.observation); err == nil {
				t.Fatal("decoder accepted a malformed stake movement")
			}
		})
	}
}

// normalizedTestTxHash is the bare-hex spelling the decoder stores for Tron
// (migration 18), derived from the same seed testTxHash uses.
func normalizedTestTxHash(t *testing.T, seed byte) string {
	t.Helper()
	normalized, err := normalizeTransactionHash("transaction hash", testTxHash(seed))
	if err != nil {
		t.Fatal(err)
	}
	return normalized
}
