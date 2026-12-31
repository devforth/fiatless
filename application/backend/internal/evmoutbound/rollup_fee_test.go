package evmoutbound

import (
	"bytes"
	"context"
	"errors"
	"math"
	"math/big"
	"strings"
	"testing"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

// Answers the GasPriceOracle over eth_call as op-geth does; every other call goes to the outbound fake.
type rollupNode struct {
	*fakeOutboundNode
	l1Fee, operatorFee *big.Int
	l1Err, operatorErr error
	inputs             [][]byte
}

func (n *rollupNode) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if method != "eth_call" {
		return n.fakeOutboundNode.CallContext(ctx, result, method, args...)
	}
	call, ok := args[0].(map[string]any)
	if !ok || call["to"] != chainevm.GasPriceOracleAddress || len(args) != 2 || args[1] != "latest" {
		return errors.New("an eth_call that is not the GasPriceOracle at latest")
	}
	input := []byte(call["input"].(hexutil.Bytes))
	n.inputs = append(n.inputs, input)
	fee, err := n.l1Fee, n.l1Err
	if bytes.HasPrefix(input, chainevm.OperatorFeeCall(0)[:4]) {
		fee, err = n.operatorFee, n.operatorErr
	}
	if err != nil {
		return err
	}
	*(result.(*hexutil.Bytes)) = common.LeftPadBytes(fee.Bytes(), 32)
	return nil
}

// How geth answers a call into an oracle that lacks the function.
type revertedCall struct{}

func (revertedCall) Error() string  { return "execution reverted" }
func (revertedCall) ErrorCode() int { return -32000 }

func TestRollupFeeCeilingPricesTheWidestTransferAtTheOracle(t *testing.T) {
	t.Parallel()
	policy := testOutboundPolicy()
	for _, test := range []struct {
		name        string
		operatorFee *big.Int
		operatorErr error
		want        string
		wantErr     string
	}{
		// (1000 + 50) x 2, the base fee headroom.
		{name: "Isthmus", operatorFee: big.NewInt(50), want: "2100"},
		{name: "an oracle without the operator fee", operatorErr: revertedCall{}, want: "2000"},
		{name: "an operator fee that cannot be read", operatorErr: errors.New("503"), wantErr: "price the operator fee: 503"},
	} {
		t.Run(test.name, func(t *testing.T) {
			node := &rollupNode{fakeOutboundNode: &fakeOutboundNode{},
				l1Fee: big.NewInt(1000), operatorFee: test.operatorFee, operatorErr: test.operatorErr}
			ceiling, err := RollupFeeCeiling(t.Context(), LatestOracle(node), policy)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("error = %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil || ceiling.String() != test.want {
				t.Fatalf("ceiling = %v, %v; want %s", ceiling, err, test.want)
			}
			if len(node.inputs) != 2 || !bytes.Equal(node.inputs[1], chainevm.OperatorFeeCall(policy.MaximumGasLimit)) {
				t.Fatalf("oracle calls = %x, want getL1Fee then getOperatorFee at the gas ceiling", node.inputs)
			}
		})
	}

	node := &rollupNode{fakeOutboundNode: &fakeOutboundNode{}, l1Fee: big.NewInt(1000), operatorFee: new(big.Int)}
	if _, err := RollupFeeCeiling(t.Context(), LatestOracle(node), policy); err != nil {
		t.Fatal(err)
	}
	// getL1Fee(bytes): selector, offset, length, the transaction.
	length := new(big.Int).SetBytes(node.inputs[0][4+32 : 4+64]).Int64()
	var widest types.Transaction
	if err := widest.UnmarshalBinary(node.inputs[0][4+64 : 4+64+length]); err != nil {
		t.Fatalf("the priced bytes are not a transaction: %v", err)
	}
	if widest.Nonce() != math.MaxUint64 || widest.Gas() != policy.MaximumGasLimit ||
		widest.GasFeeCap().Cmp(policy.MaximumFeePerGasAtomic) != 0 || len(widest.Data()) != 68 {
		t.Fatalf("priced transaction nonce/gas/fee cap/data = %d/%d/%s/%d, want every field at its widest",
			widest.Nonce(), widest.Gas(), widest.GasFeeCap(), len(widest.Data()))
	}
	_, r, s := widest.RawSignatureValues()
	for name, filler := range map[string][]byte{
		"to": widest.To().Bytes(), "value": widest.Value().Bytes(), "data": widest.Data(),
		"r": r.Bytes(), "s": s.Bytes(),
	} {
		// Pre-Fjord oracles charge a zero byte a quarter of any other.
		if bytes.IndexByte(filler, 0) >= 0 || (name != "data" && name != "to" && len(filler) != 32) {
			t.Fatalf("priced %s = %x, want full width and no zero byte", name, filler)
		}
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	contract := common.HexToAddress(storeContract)
	payout, err := types.SignTx(types.NewTx(&types.DynamicFeeTx{
		ChainID: big.NewInt(8453), Nonce: 1 << 40, GasTipCap: policy.MaximumFeePerGasAtomic,
		GasFeeCap: policy.MaximumFeePerGasAtomic, Gas: policy.MaximumGasLimit, To: &contract,
		Value: new(big.Int), Data: erc20TransferData(common.HexToAddress(storeDestination), big.NewInt(1e18)),
	}), types.LatestSignerForChainID(big.NewInt(8453)), key)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := payout.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if int(length) < len(wire) {
		t.Fatalf("priced %d bytes, but a real token payout signs %d", length, len(wire))
	}
}

func TestTheRollupProbeFillerHasNoZeroByte(t *testing.T) {
	t.Parallel()
	for label := range 64 {
		filler := incompressible(strings.Repeat("x", label), 68)
		if len(filler) != 68 || filler[0] < 0x80 || bytes.IndexByte(filler, 0) >= 0 {
			t.Fatalf("filler %d = %x, want 68 bytes, a high first byte and no zero byte", label, filler)
		}
	}
}

func opStackWorker(t *testing.T, fixture preparationFixture, node NodeRPC, policy NetworkPolicy) *Worker {
	t.Helper()
	worker, err := newWorker(fixture.store, "evm-outbound-worker", 2*time.Minute, time.Second,
		map[uuid.UUID]Network{fixture.blockchainID: {
			Provider: preparationProviderID, Node: node,
			Signer: testWallet(t, strings.Repeat("1", 64)), Policy: policy, OPStack: true,
		}})
	if err != nil {
		t.Fatalf("new worker: %v", err)
	}
	return worker
}

func networkFeeHold(t *testing.T, fixture preparationFixture, withdrawalID uuid.UUID) (string, bool) {
	t.Helper()
	var holds []string
	if err := fixture.db.Raw(`
		SELECT amount::text FROM withdrawal_reservations WHERE withdrawal_id = ? AND purpose = 'network_fee'`,
		withdrawalID).Scan(&holds).Error; err != nil {
		t.Fatal(err)
	}
	if len(holds) != 1 {
		return "", false
	}
	return holds[0], true
}

func TestAnOPStackPayoutHoldsItsL1DataFeeBesideItsGas(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		operatorErr error
		rollup      int64
	}{
		{name: "with an operator fee", rollup: 2 * (3_000_000_000_000 + 7_000)},
		{name: "before Isthmus", operatorErr: revertedCall{}, rollup: 2 * 3_000_000_000_000},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
			node := &rollupNode{
				fakeOutboundNode: &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
					header: &types.Header{Number: big.NewInt(100), BaseFee: big.NewInt(1_000_000)}},
				l1Fee: big.NewInt(3_000_000_000_000), operatorFee: big.NewInt(7_000), operatorErr: test.operatorErr,
			}
			if err := opStackWorker(t, fixture, node, testOutboundPolicy()).ProcessNext(t.Context()); err != nil {
				t.Fatalf("process next: %v", err)
			}
			if len(node.sent) != 1 {
				t.Fatalf("broadcasts = %d, want 1", len(node.sent))
			}
			var signed types.Transaction
			if err := signed.UnmarshalBinary(node.sent[0]); err != nil {
				t.Fatal(err)
			}
			execution := new(big.Int).Mul(new(big.Int).SetUint64(signed.Gas()), signed.GasFeeCap())
			want, err := ledger.ExactAmountFromAtomic(new(big.Int).Add(execution, big.NewInt(test.rollup)), 18)
			if err != nil {
				t.Fatal(err)
			}
			if hold, _ := networkFeeHold(t, fixture, withdrawalID); hold != want.String() {
				t.Fatalf("network_fee hold = %s, want %s: gas limit x fee cap plus the L1 and operator fees with headroom",
					hold, want)
			}
		})
	}
}

func TestAnOPStackPayoutWaitsUnclaimedWhileItsL1FeeCannotBeHeld(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		l1Fee  *big.Int
		l1Err  error
		reason string
	}{
		{name: "an oracle that does not answer", l1Fee: big.NewInt(1), l1Err: errors.New("503 service unavailable"),
			reason: "503 service unavailable"},
		// Doubled by the headroom, it reaches the total fee ceiling.
		{name: "an L1 fee as dear as the fee ceiling", l1Fee: big.NewInt(50_000_000_000_000_000),
			reason: "reaches the total fee ceiling"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
			node := &rollupNode{fakeOutboundNode: &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)},
				l1Fee: test.l1Fee, l1Err: test.l1Err, operatorFee: new(big.Int)}
			err := opStackWorker(t, fixture, node, testOutboundPolicy()).ProcessNext(t.Context())
			if err == nil || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("process next = %v, want the unpriced rollup fee named (%q)", err, test.reason)
			}
			var withdrawal models.Withdrawal
			if err := fixture.db.First(&withdrawal, "id = ?", withdrawalID).Error; err != nil {
				t.Fatal(err)
			}
			if withdrawal.Status != models.WithdrawalStatusQueued || withdrawal.AttemptCount != 0 || len(node.sent) != 0 {
				t.Fatalf("payout = %s/%d attempts, %d sends; want queued with no attempt spent",
					withdrawal.Status, withdrawal.AttemptCount, len(node.sent))
			}
			if _, held := networkFeeHold(t, fixture, withdrawalID); held {
				t.Fatal("a payout whose L1 fee could not be held reserved a fee")
			}
		})
	}
}

func TestAnOPStackPayoutAboveTheTotalFeeCeilingIsNeverSigned(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	policy := testOutboundPolicy()
	// Gas alone fits (25200 x 1.25 gwei), and so does the L1 fee, but not both.
	policy.MaximumTotalFeeAtomic = big.NewInt(40_000_000_000_000)
	node := &rollupNode{fakeOutboundNode: &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)},
		l1Fee: big.NewInt(5_000_000_000_000), operatorFee: new(big.Int)}
	if err := opStackWorker(t, fixture, node, policy).ProcessNext(t.Context()); err != nil {
		t.Fatalf("process next: %v", err)
	}
	var withdrawal models.Withdrawal
	if err := fixture.db.First(&withdrawal, "id = ?", withdrawalID).Error; err != nil {
		t.Fatal(err)
	}
	// A fee spike is back-pressure: the payout waits for the fee to fall, spending nothing.
	if len(node.sent) != 0 || withdrawal.Status != models.WithdrawalStatusQueued || withdrawal.AttemptCount != 0 ||
		withdrawal.LastError == nil || *withdrawal.LastError != "network_fee_above_limit" {
		t.Fatalf("payout = %s/%d attempts (%v), %d sends; want it requeued unsigned over its limit, its attempt refunded",
			withdrawal.Status, withdrawal.AttemptCount, withdrawal.LastError, len(node.sent))
	}
	if _, held := networkFeeHold(t, fixture, withdrawalID); held {
		t.Fatal("a hold above the network's total fee ceiling was reserved")
	}
}
