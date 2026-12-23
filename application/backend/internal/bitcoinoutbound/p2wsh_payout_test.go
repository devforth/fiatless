package bitcoinoutbound

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/txsize"
	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/bitcointest"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/withdrawaldestination"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// BIP-173's testnet P2WSH vector: custody and multisig wallets receive on witness v0 script hashes.
const p2wshDestination = "tb1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3q0sl5k7"

func admittedOnSignet(t *testing.T, address string) withdrawaldestination.Result {
	t.Helper()
	admitted, err := withdrawaldestination.Validate(withdrawaldestination.Config{
		ChainCode: "bitcoin", Network: models.BlockchainNetwork(models.BitcoinSignet),
		AssetStandard: models.AssetStandardNative, DestinationType: models.WithdrawalDestinationAddress, Address: address,
	})
	if err != nil {
		t.Fatalf("the destination check refuses %s: %v", address, err)
	}
	return admitted
}

// A payout to a P2WSH address end to end: admitted, signed to the script it names with its own 43-vbyte output in the
// fee, read back by the scanner from the block as that address, and settled on it.
func TestAPayoutToAP2WSHAddressSignsAtItsOwnSizeAndSettlesOnTheOutputTheChainShows(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	destination := admittedOnSignet(t, strings.ToUpper(p2wshDestination))
	if destination.AddressType != withdrawaldestination.AddressTypeBitcoinP2WSH || destination.CanonicalAddress !=
		p2wshDestination {
		t.Fatalf("admitted as %s %s, want the canonical P2WSH address", destination.AddressType, destination.CanonicalAddress)
	}
	// The fixture's P2TR payout waits; this one goes.
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour' WHERE id = ?`,
		f.withdrawalID)
	f.withdrawalID = f.seedWithdrawalTo(t, "0.005", destination.CanonicalAddress)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	node := &dryRunNode{}
	f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) { f.cycles(t, worker, 1) })
	if len(node.sends) != 1 {
		t.Fatalf("the lane sent %d transaction(s), want the payout", len(node.sends))
	}
	payout, err := deserialize(node.sends[0])
	if err != nil {
		t.Fatal(err)
	}

	var plan struct {
		TxID      string `gorm:"column:txid"`
		FeeSat    int64  `gorm:"column:fee_sat"`
		ChangeSat int64  `gorm:"column:change_sat"`
		Rate      int64  `gorm:"column:fee_rate_sat_per_vbyte"`
		VSize     int64  `gorm:"column:estimated_vsize"`
		Recipient []byte `gorm:"column:recipient_script"`
	}
	if err := f.db.Raw(`SELECT txid, fee_sat, change_sat, fee_rate_sat_per_vbyte, estimated_vsize, recipient_script
		  FROM bitcoin_transaction_intents WHERE withdrawal_id = ?`, f.withdrawalID).Scan(&plan).Error; err != nil {
		t.Fatal(err)
	}
	// Overhead 12, the treasury's P2TR input 58, the P2WSH output 43 and the P2TR change 43.
	if hex.EncodeToString(plan.Recipient) != "00201863143c14c5166804bd19203356da136c985678cd4d27a1b8c6329604903262" ||
		!bytes.Equal(plan.Recipient, destination.ScriptPubKey) || plan.VSize != 156 || plan.Rate != 10 ||
		plan.FeeSat != plan.Rate*plan.VSize {
		t.Fatalf("the plan pays %x at %d vB for %d sat, want OP_0 and the 32-byte hash at 156 vB for 1560 sat",
			plan.Recipient, plan.VSize, plan.FeeSat)
	}
	if len(payout.TxOut) != 2 || !bytes.Equal(payout.TxOut[0].PkScript, plan.Recipient) ||
		payout.TxOut[0].Value != 500_000 || !bytes.Equal(payout.TxOut[1].PkScript, f.script) ||
		payout.TxOut[1].Value != plan.ChangeSat || 900_000-500_000-plan.ChangeSat != plan.FeeSat ||
		payout.TxHash().String() != plan.TxID {
		t.Fatalf("the signed bytes are not the plan: %d output(s), txid %s", len(payout.TxOut), payout.TxHash())
	}
	// High by the marker and flag at most: a low estimate prices the fee under the relay floor.
	if actual := int64(payout.SerializeSizeStripped()*3+payout.SerializeSize()+3) / 4; plan.VSize < actual ||
		plan.VSize > actual+2 {
		t.Fatalf("the plan sized %d vB, the signed transaction is %d vB", plan.VSize, actual)
	}

	decoded := f.scannerReads(t, payout, 900_000)
	var inputs []consolidationCoin
	var outputs []treasuryOutput
	for _, effect := range decoded.Events[0].Effects {
		sats, err := strconv.ParseInt(strings.TrimPrefix(effect.RawAmount, "-"), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if outpoint, spent := strings.CutPrefix(effect.EffectKey, "in:"); spent {
			inputs = append(inputs, consolidationCoin{outpoint: outpoint, address: effect.Address, sats: sats})
		} else if effect.EffectKey == "out:"+strconv.Itoa(len(outputs)) {
			outputs = append(outputs, treasuryOutput{address: effect.Address, sats: sats})
		}
	}
	if len(inputs) != 1 || len(outputs) != 2 || outputs[0] != (treasuryOutput{p2wshDestination, 500_000}) ||
		decoded.RawFee == nil || *decoded.RawFee != strconv.FormatInt(plan.FeeSat, 10) {
		t.Fatalf("the scanner read %+v in, %+v out, fee %s; want the payout's output to %s", inputs, outputs,
			decoded.Fee, p2wshDestination)
	}
	spend := f.landSpend(t, decoded.TxHash, inputs, outputs)
	mustExec(t, f.db, `UPDATE chain_transactions SET fee = trim_scale(?::numeric / 100000000), raw_fee = ? WHERE id = ?`,
		plan.FeeSat, *decoded.RawFee, spend)
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 100, observed_position = 99
		 WHERE blockchain_id = ?`, f.blockchainID)
	f.drainConfirmations(t)
	f.ingest(t)
	f.asRuntime(t, node, &stubFees{rate: 10}, func(worker *Worker) {
		if err := worker.SettleNext(context.Background()); err != nil {
			t.Fatalf("settle: %v", err)
		}
	})
	if got := f.scalar(t, payoutPostings, f.withdrawalID); got != "confirmed network_fee=0.0000156,principal=0.005" {
		t.Fatalf("the payout ended %s, want confirmed on its fee and principal", got)
	}
}

// One block's getblock answers, as a node serves them.
type oneBlockNode struct{ hash, answer string }

func (n oneBlockNode) BlockCount(context.Context) (uint64, error)        { return 7, nil }
func (n oneBlockNode) BlockHash(context.Context, uint64) (string, error) { return n.hash, nil }
func (n oneBlockNode) Block(context.Context, string, int) (json.RawMessage, error) {
	return json.RawMessage(n.answer), nil
}
func (n oneBlockNode) StreamBlock(_ context.Context, _ string, read func(*httpclient.JSONStream) error) error {
	return bitcointest.Stream(json.RawMessage(n.answer), nil, read)
}

// A block of a coinbase and the payout as Core renders them, each output's address read from its signed script, read
// back through the scanner's own source and decoder.
func (f *outboundFixture) scannerReads(t *testing.T, payout *wire.MsgTx, spentSat int64) scan.DecodedTransaction {
	t.Helper()
	var outputs []string
	for index, output := range payout.TxOut {
		_, addresses, _, err := txscript.ExtractPkScriptAddrs(output.PkScript, &chaincfg.SigNetParams)
		if err != nil || len(addresses) != 1 {
			t.Fatalf("output %d pays %v: %v", index, addresses, err)
		}
		outputs = append(outputs, fmt.Sprintf(`{"value":%s,"n":%d,"scriptPubKey":{"address":%q}}`,
			btcText(output.Value), index, addresses[0]))
	}
	blockHash, spent := strings.Repeat("b7", 32), payout.TxIn[0].PreviousOutPoint
	answer := fmt.Sprintf(`{"hash":%q,"height":7,"time":1700000000,"previousblockhash":%q,"tx":[`+
		`{"txid":%q,"vin":[{"coinbase":"0107"}],"vout":[{"value":3.125,"n":0,"scriptPubKey":{"address":%q}}]},`+
		`{"txid":%q,"vin":[{"txid":%q,"vout":%d,"prevout":{"value":%s,"scriptPubKey":{"address":%q}}}],"vout":[%s]}]}`,
		blockHash, strings.Repeat("b6", 32), strings.Repeat("c7", 32), f.treasury, payout.TxHash(), spent.Hash,
		spent.Index, btcText(spentSat), f.treasury, strings.Join(outputs, ","))
	source, err := chainbitcoin.NewRPCSource(oneBlockNode{hash: blockHash, answer: answer}, chainbitcoin.RPCSourceConfig{})
	if err != nil {
		t.Fatal(err)
	}
	var read []chainbitcoin.Observation
	if _, err := source.Block(t.Context(), 7, func(observation chainbitcoin.Observation) error {
		read = append(read, observation)
		return nil
	}); err != nil || len(read) != 2 {
		t.Fatalf("the scanner read %d transaction(s): %v", len(read), err)
	}
	decoder, err := chainbitcoin.NewDecoder(chainbitcoin.Asset{ChainAssetID: f.assetID})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decoder.Decode(read[1])
	if err != nil || len(decoded.Events) != 1 {
		t.Fatalf("decode the payout: %v", err)
	}
	return decoded
}

// The gate, the fee quote and the payable figure price a payout's output at one size: the widest any admitted
// destination takes, P2WSH's and P2TR's 43 vbytes.
func TestTheFixedSizeIsTheWidestOutputAnAdmittedDestinationTakes(t *testing.T) {
	t.Parallel()
	widest := 0
	for _, address := range []string{
		"mww4LvqtTMKvmeQvizPz2EQv26xTneWrbg", "2N1r7aC69VHeE7yQJPDLi9T1PYq4wnwvjuT",
		"tb1q3vya2h5435jkugq2few7dmktlrwq4ejmfaw7kr", p2wshDestination,
		"tb1pae5um27ahn8n73pgexe3kcwlp8dhswpn684h2k2w6t9a7w3eq65qephd5y",
	} {
		widest = max(widest, txsize.TransactionVBytes(nil, [][]byte{admittedOnSignet(t, address).ScriptPubKey}))
	}
	if fixedVBytes != int64(widest) {
		t.Fatalf("the fixed size is %d vB, the widest admitted destination's %d", fixedVBytes, widest)
	}
}
