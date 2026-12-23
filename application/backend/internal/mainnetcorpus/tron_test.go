package mainnetcorpus

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"testing"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	tronsync "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/models"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	trontokenmeta "github.com/devforth/fiatless/application/backend/internal/tokenmeta/tron"
	"github.com/devforth/fiatless/application/backend/internal/treasuryreaders"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func tronDecoder(t *testing.T) *tronsync.Decoder {
	t.Helper()
	decoder, err := tronsync.NewDecoder(tronsync.Asset{ChainAssetID: assetID("tron", "native"), Decimals: 6},
		map[string]tronsync.Asset{tronUSDT: {ChainAssetID: assetID("tron", "USDT"), Decimals: tronUSDTDecimals}})
	if err != nil {
		t.Fatal(err)
	}
	return decoder
}

// Every transaction of a real block decodes, since one refusal halts the chain; each picked transfer is credited
// as the node's by-id answer says: amount and decimals, parties, success, paired effects and fee.
func TestTronBlocksCreditWhatTheChainMoved(t *testing.T) {
	transfers := Subject(t, "tron.transfers", pickTronTransfers)
	client := Tron(t)
	source, err := tronsync.NewRPCSource(tronsync.NewNodeRPC(client), tronsync.RPCSourceConfig{})
	if err != nil {
		t.Fatal(err)
	}
	decoder := tronDecoder(t)
	ctx := context.Background()
	envelopes := map[uint64]scan.BlockEnvelope[tronsync.Observation]{}
	for _, transfer := range transfers {
		t.Run(transfer.Kind, func(t *testing.T) {
			envelope, read := envelopes[transfer.Block]
			if !read {
				if envelope, err = source.Block(ctx, transfer.Block); err != nil {
					t.Fatalf("read block %d: %v", transfer.Block, err)
				}
				envelopes[transfer.Block] = envelope
			}
			block, err := client.CanonicalBlockByNum(ctx, int64(transfer.Block))
			if err != nil {
				t.Fatal(err)
			}
			if envelope.Hash != hex.EncodeToString(block.GetBlockid()) ||
				envelope.ParentHash != hex.EncodeToString(block.GetBlockHeader().GetRawData().GetParentHash()) ||
				envelope.BlockTime.UnixMilli() != block.GetBlockHeader().GetRawData().GetTimestamp() {
				t.Fatalf("block %d read as %s after %s at %s", transfer.Block, envelope.Hash, envelope.ParentHash, envelope.BlockTime)
			}
			var subject *scan.DecodedTransaction
			blockID := uuid.New()
			for index, observation := range envelope.Observations {
				transaction, err := decoder.Decode(observation)
				if err != nil {
					t.Fatalf("block %d transaction %d (%s %s) does not decode: %v",
						transfer.Block, index, observation.ContractType, observation.TxHash, err)
				}
				if _, err := scan.CanonicalTransaction(transaction, &blockID, &envelope.BlockTime, "mainnetcorpus:block:"+envelope.Hash); err != nil {
					t.Fatalf("block %d transaction %d (%s) does not map: %v", transfer.Block, index, observation.TxHash, err)
				}
				if observation.TxHash == transfer.Tx {
					subject = &transaction
				}
			}
			if subject == nil {
				t.Fatalf("block %d has no transaction %s", transfer.Block, transfer.Tx)
			}
			id, err := hex.DecodeString(transfer.Tx)
			if err != nil {
				t.Fatal(err)
			}
			// Another of the node's APIs than the per-block list the scanner reads.
			info, err := client.GetRawClient().GetTransactionInfoById(ctx, &api.BytesMessage{Value: id})
			if err != nil || !bytes.Equal(info.GetId(), id) || info.GetBlockNumber() != int64(transfer.Block) {
				t.Fatalf("transaction info %s: %v, %v", transfer.Tx, info, err)
			}
			checkTronCredit(t, transfer, *subject, info)
		})
	}
}

func checkTronCredit(t *testing.T, transfer tronTransfer, decoded scan.DecodedTransaction, info *core.TransactionInfo) {
	t.Helper()
	amount, _ := new(big.Int).SetString(transfer.Amount, 10)
	reverted := info.GetResult() == core.TransactionInfo_FAILED
	if reverted != (transfer.Kind == "reverted") {
		t.Fatalf("the node reports %s (%s) for a %s transfer", info.GetResult(), info.GetReceipt().GetResult(), transfer.Kind)
	}
	if decoded.Succeeded == reverted || decoded.SenderAddress != transfer.From {
		t.Fatalf("decoded succeeded=%t sender %s, want %t %s", decoded.Succeeded, decoded.SenderAddress, !reverted, transfer.From)
	}
	// Tron records a known fee even at zero.
	fee := big.NewInt(info.GetFee())
	if decoded.RawFee == nil || *decoded.RawFee != fee.String() {
		t.Fatalf("decoded fee %s, the node charged %s", orNone(decoded.RawFee), fee)
	}
	var fees, transfers []scan.Event
	for _, event := range decoded.Events {
		if event.EventKind == tronsync.EventKindTransactionFee {
			fees = append(fees, event)
		} else {
			transfers = append(transfers, event)
		}
	}
	if fee.Sign() > 0 {
		if len(fees) != 1 || len(fees[0].Effects) != 1 {
			t.Fatalf("fee events %+v, want one charging %s", fees, fee)
		}
		checkEffect(t, fees[0].Effects[0], assetID("tron", "native"), transfer.From, new(big.Int).Neg(fee), 6)
	} else if len(fees) != 0 {
		t.Fatalf("a free transaction carries fee events %+v", fees)
	}

	if reverted {
		if len(transfers) != 0 {
			t.Fatalf("a reverted transaction (%s) credits %+v", transfer.Result, transfers)
		}
		return
	}
	asset, kind := assetID("tron", "native"), tronsync.EventKindNativeTransfer
	if transfer.Kind == "USDT" || transfer.Kind == "free" {
		asset, kind = assetID("tron", "USDT"), tronsync.EventKindTRC20Transfer
		// The token's own log, apart from the calldata the manifest read: a fee on transfer parts the two.
		from, to, moved := tronTransferLog(t, info)
		if from != transfer.From || to != transfer.To || moved.Cmp(amount) != 0 {
			t.Fatalf("the token logged %s from %s to %s; the call sent %s from %s to %s",
				moved, from, to, amount, transfer.From, transfer.To)
		}
	}
	if len(transfers) != 1 || len(transfers[0].Effects) != 2 {
		t.Fatalf("transfer events %+v, want one paired transfer", transfers)
	}
	if kind == tronsync.EventKindTRC20Transfer &&
		(transfers[0].ContractAddress == nil || *transfers[0].ContractAddress != tronUSDT) {
		t.Fatalf("token event names contract %v, want %s", transfers[0].ContractAddress, tronUSDT)
	}
	if transfers[0].EventKind != kind {
		t.Fatalf("event kind %s, want %s", transfers[0].EventKind, kind)
	}
	checkEffect(t, transfers[0].Effects[0], asset, transfer.From, new(big.Int).Neg(amount), 6)
	checkEffect(t, transfers[0].Effects[1], asset, transfer.To, amount, 6)
}

// The one Transfer log USDT wrote: java-tron gives the 20-byte addresses without the 0x41 prefix.
func tronTransferLog(t *testing.T, info *core.TransactionInfo) (string, string, *big.Int) {
	t.Helper()
	topic, _ := hex.DecodeString(tronsync.TRC20TransferTopic[2:])
	var found []*core.TransactionInfo_Log
	for _, log := range info.GetLog() {
		if bytes.Equal(log.GetAddress(), tronBytes(tronUSDT)[1:]) && len(log.GetTopics()) == 3 &&
			bytes.Equal(log.GetTopics()[0], topic) {
			found = append(found, log)
		}
	}
	if len(found) != 1 {
		t.Fatalf("USDT wrote %d Transfer logs: %v", len(found), info.GetLog())
	}
	party := func(word []byte) string { return tronBase58(append([]byte{0x41}, word[12:]...)) }
	return party(found[0].GetTopics()[1]), party(found[0].GetTopics()[2]), new(big.Int).SetBytes(found[0].GetData())
}

// The scanner's head, the describer's reads, and the transfer fee USDT payouts assume is off.
func TestTronHeadsAndTokenMetadata(t *testing.T) {
	client := Tron(t)
	ctx := context.Background()
	source, err := tronsync.NewRPCSource(tronsync.NewNodeRPC(client), tronsync.RPCSourceConfig{})
	if err != nil {
		t.Fatal(err)
	}
	heads, err := source.Heads(ctx)
	if err != nil {
		t.Fatal(err)
	}
	head, err := client.CanonicalNowBlock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if heads.Observed.Position != uint64(head.GetBlockHeader().GetRawData().GetNumber()) ||
		heads.Observed.Hash != hex.EncodeToString(head.GetBlockid()) {
		t.Fatalf("head %+v, the node's block %d %x", heads.Observed, head.GetBlockHeader().GetRawData().GetNumber(), head.GetBlockid())
	}

	description, err := trontokenmeta.NewTRC20Describer(client.GetRawClient()).Describe(ctx, tronUSDT)
	if err != nil {
		t.Fatal(err)
	}
	if description.Decimals != tronUSDTDecimals || description.Symbol != "USDT" || description.Name != "Tether USD" ||
		description.Contract != tronUSDT || description.Standard != models.AssetStandardTronTRC20 {
		t.Fatalf("described %+v", description)
	}

	// Payouts settle on the exact amount reaching the destination, which a non-zero rate would cut.
	owner, _ := tronaddress.NewTronAddressFromBytes(append([]byte{0x41}, make([]byte, 20)...))
	token, _ := tronaddress.NewTronAddressFromBase58(tronUSDT)
	for _, getter := range []string{"basisPointsRate()", "maximumFee()"} {
		answer, err := client.TriggerConstantContractContext(ctx, owner, token, hex.EncodeToString(crypto.Keccak256([]byte(getter))[:4]))
		if err != nil || !answer.GetResult().GetResult() || len(answer.GetConstantResult()) != 1 ||
			!bytes.Equal(answer.GetConstantResult()[0], make([]byte, 32)) {
			t.Fatalf("USDT %s answered %v: %v", getter, answer, err)
		}
	}
}

// The sweep's node reads at the head, and the network identity the runtime provisions.
func TestTronSweepNodeReads(t *testing.T) {
	holder := Subject(t, "tron.holder", pickTronHolder)
	client := Tron(t)
	ctx := context.Background()
	node, err := tronoutbound.NewReadNode(client)
	if err != nil {
		t.Fatal(err)
	}
	if reference, err := node.NetworkReference(ctx); err != nil || reference != tronruntime.MainnetReference {
		t.Fatalf("network reference %s, the runtime provisions %s: %v", reference, tronruntime.MainnetReference, err)
	}
	for account, funded := range map[string]bool{holder.Holder: true, holder.Fresh: false} {
		trx, err := node.AccountBalanceAtHead(ctx, account)
		if err != nil {
			t.Fatal(err)
		}
		usdt, err := node.TRC20BalanceAtHead(ctx, tronUSDT, account)
		if err != nil {
			t.Fatal(err)
		}
		if (trx.Sign() > 0) != funded || (usdt.Sign() > 0) != funded {
			t.Fatalf("%s holds %s sun and %s USDT units, funded %t", account, trx, usdt, funded)
		}
	}
	prices, err := node.FeePricesAtHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if prices.BandwidthPerByte <= 0 || prices.EnergyPerUnit <= 0 || prices.AccountCreationSun <= 0 ||
		prices.EnergyIncreaseFactor <= 0 {
		t.Fatalf("fee prices %+v", prices)
	}
	head, err := client.CanonicalNowBlock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reference, err := tronoutbound.ReferenceBlockOf(head)
	if err != nil {
		t.Fatal(err)
	}
	if reference.Number != head.GetBlockHeader().GetRawData().GetNumber() || !bytes.Equal(reference.ID, head.GetBlockid()) {
		t.Fatalf("reference block %d %x, the head is %d %x", reference.Number, reference.ID, head.GetBlockHeader().GetRawData().GetNumber(), head.GetBlockid())
	}
}

func trc20Transfer(t *testing.T, to string, amount *big.Int) []byte {
	t.Helper()
	data, err := tronoutbound.TRC20TransferData(to, amount)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// How mainnet USDT answers a transfer simulation from a funded holder: a false word, with the Transfer it would make.
func TestTronUSDTSimulationReturnsFalseWithItsTransfer(t *testing.T) {
	holder := Subject(t, "tron.holder", pickTronHolder)
	client := Tron(t)
	owner, _ := tronaddress.NewTronAddressFromBase58(holder.Holder)
	token, _ := tronaddress.NewTronAddressFromBase58(tronUSDT)
	amount := big.NewInt(1_000_000)
	answer, err := client.TriggerConstantContractContext(context.Background(), owner, token,
		hex.EncodeToString(trc20Transfer(t, holder.Fresh, amount)))
	if err != nil {
		t.Fatal(err)
	}
	if !answer.GetResult().GetResult() || len(answer.GetResult().GetMessage()) != 0 || answer.GetEnergyUsed() <= 0 ||
		len(answer.GetConstantResult()) != 1 || !bytes.Equal(answer.GetConstantResult()[0], make([]byte, 32)) {
		t.Fatalf("simulation answered %+v", answer)
	}
	logs := answer.GetLogs()
	if len(logs) != 1 || !bytes.Equal(logs[0].GetAddress(), tronBytes(tronUSDT)[1:]) || len(logs[0].GetTopics()) != 3 ||
		hex.EncodeToString(logs[0].GetTopics()[0]) != tronsync.TRC20TransferTopic[2:] ||
		!bytes.Equal(logs[0].GetTopics()[1][12:], tronBytes(holder.Holder)[1:]) ||
		!bytes.Equal(logs[0].GetTopics()[2][12:], tronBytes(holder.Fresh)[1:]) ||
		new(big.Int).SetBytes(logs[0].GetData()).Cmp(amount) != 0 {
		t.Fatalf("simulation logs %+v, want Transfer(%s, %s, %s)", logs, holder.Holder, holder.Fresh, amount)
	}
	t.Logf("USDT transfer simulation: constant_result %x, energy_used %d, energy_penalty %d",
		answer.GetConstantResult()[0], answer.GetEnergyUsed(), answer.GetEnergyPenalty())

	// A payout signs what this transfer to a new holder can burn; the default limit covers it at the recorded price.
	node, err := tronoutbound.NewReadNode(client)
	if err != nil {
		t.Fatal(err)
	}
	prices, err := node.FeePricesAtHead(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var defaults tronoutbound.TaskConfig
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: &defaults, Lookuper: envconfig.MapLookuper(nil),
	}); err != nil {
		t.Fatal(err)
	}
	newHolder := tronoutbound.Energy{Used: answer.GetEnergyUsed(), Penalty: answer.GetEnergyPenalty()}
	// USDT stands at the highest factor (getcontractinfo, 2026-11-15).
	feeLimit, err := tronoutbound.TRC20FeeLimitSun(prices, prices.EnergyMaxFactor, newHolder, &newHolder)
	if err != nil {
		t.Fatal(err)
	}
	if feeLimit.Cmp(big.NewInt(defaults.FeeLimitSun)) > 0 || feeLimit.Int64() < answer.GetEnergyUsed()*prices.EnergyPerUnit {
		t.Fatalf("a USDT payout to a new holder signs %s sun at %d sun an energy, want at least its %d energy and at "+
			"most the default fee limit of %d", feeLimit, prices.EnergyPerUnit, answer.GetEnergyUsed(), defaults.FeeLimitSun)
	}
	t.Logf("a USDT payout to a new holder signs a fee limit of %s sun at %d sun an energy", feeLimit, prices.EnergyPerUnit)
}

// The payout lane's two simulations: the transfer and the treasury's transfer to itself pass despite USDT's
// false word; an unfunded sender is the token's refusal.
func TestTronPayoutSimulation(t *testing.T) {
	holder := Subject(t, "tron.holder", pickTronHolder)
	node := tronoutbound.NewNodeRPC(Tron(t))
	ctx := context.Background()
	amount := big.NewInt(1_000_000)
	if energy, err := node.SimulateTRC20Transfer(ctx, holder.Holder, tronUSDT, trc20Transfer(t, holder.Fresh, amount)); err != nil ||
		energy.Used <= energy.Penalty || energy.Penalty < 0 {
		t.Fatalf("a funded USDT transfer simulates as %+v, %v", energy, err)
	}
	if _, err := node.SimulateTRC20Transfer(ctx, holder.Holder, tronUSDT, trc20Transfer(t, holder.Holder, big.NewInt(1))); err != nil {
		t.Fatalf("the funded holder's transfer to itself simulates as %v", err)
	}
	_, err := node.SimulateTRC20Transfer(ctx, holder.Fresh, tronUSDT, trc20Transfer(t, holder.Holder, amount))
	if !errors.Is(err, tronoutbound.ErrTransferRefused) {
		t.Fatalf("an unfunded USDT transfer simulates as %v, want the token's refusal", err)
	}
	t.Logf("an unfunded USDT transfer: %v", err)
}

// The custody reader on the WalletSolidity node: TronGrid keeps no balance history, so TRX custody runs unbound.
func TestTronTreasuryReader(t *testing.T) {
	holder := Subject(t, "tron.holder", pickTronHolder)
	client := Tron(t)
	ctx := context.Background()
	solidity := TronSolidityAddress(t)
	reader, err := treasuryreaders.DialTronSolidity(solidity, 1000, false, "", "", client.GetRawClient())
	if err != nil {
		t.Fatal(err)
	}
	head, err := reader.SolidifiedHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	account, err := reader.Account(ctx, holder.Holder, head)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient(solidity, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	solidified, err := api.NewWalletSolidityClient(conn).GetAccount(ctx, &core.Account{Address: tronBytes(holder.Holder)})
	if err != nil {
		t.Fatal(err)
	}
	if account.Unbound == nil || account.Spendable.Cmp(big.NewInt(solidified.GetBalance())) != 0 ||
		solidified.GetBalance() <= 0 || account.Staked.Sign() < 0 {
		t.Fatalf("the holder's account %+v, solidified balance %d", account, solidified.GetBalance())
	}
	t.Logf("solidified head %d, spendable %s sun, staked %s, unbound: %v", head.Position, account.Spendable, account.Staked, account.Unbound)
	usdt, err := reader.TRC20Balance(ctx, tronUSDT, holder.Holder)
	if err != nil || usdt.Sign() <= 0 {
		t.Fatalf("the holder's USDT %v: %v", usdt, err)
	}
}
