package pilotcorpus

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	tronaddress "github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/address"
	trongrpc "github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/client/grpc"
	api "github.com/devforth/fiatless/application/backend/pkg/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/pkg/proto/tron/core"

	"github.com/ethereum/go-ethereum/crypto"
	"google.golang.org/protobuf/proto"
)

const (
	tronUSDT         = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	tronUSDTDecimals = 6
)

// Exchange hot wallets holding TRX and USDT; the first one funded at recording time is used.
var tronHolderCandidates = []string{
	"TNXoiAJ3dct8Fjg4M9fkLFh9S2v9TXc32G",
	"TWd4WrZ9wn84f5x1hZhL4DHvk738ns5jwb",
	"TJDENsfBJs4RFETt1X1W8wMDc8M5XnJhCe",
}

// The EVM fresh address's 20 bytes under Tron's prefix: no key is known for it either.
var tronFreshAddress = tronBase58(
	append([]byte{0x41}, crypto.Keccak256([]byte("fiatless pilot corpus: a fresh address"))[12:]...))

func dialLiveTron() (*trongrpc.TronClient, error) {
	return trongrpc.NewTronClient(tronEndpoints["wallet"], 1/tronRecordPause.Seconds(), false, "", "")
}

func retried[T any](call func() (T, error)) (T, error) {
	var value T
	err := tronRetry(func() (err error) {
		value, err = call()
		return err
	})
	return value, err
}

func tronBytes(base58 string) []byte {
	decoded, err := tronaddress.NewTronAddressFromBase58(base58)
	if err != nil {
		panic(err)
	}
	return decoded.Bytes()
}

func tronBase58(raw []byte) string {
	address, err := tronaddress.NewTronAddressFromBytes(raw)
	if err != nil {
		return "invalid:" + hex.EncodeToString(raw)
	}
	return address.String()
}

type tronTransfer struct {
	Kind   string `json:"kind"`
	Block  uint64 `json:"block"`
	Tx     string `json:"tx"`
	From   string `json:"from"`
	To     string `json:"to"`
	Amount string `json:"amount"`
	Fee    string `json:"fee"`
	// The receipt's result: SUCCESS, or why the contract failed.
	Result string `json:"result"`
}

// A free transfer is paid by staked or delegated resources: its fee is a known zero.
var tronTransferKinds = []string{"TRX", "USDT", "free", "reverted"}

func pickTronTransfers() ([]tronTransfer, error) {
	live, err := dialLiveTron()
	if err != nil {
		return nil, err
	}
	defer live.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	head, err := retried(func() (*api.BlockExtention, error) { return live.CanonicalNowBlock(ctx) })
	if err != nil {
		return nil, err
	}
	// One block holding every kind keeps the corpus to one block; else the first of each kind.
	picked := map[string]tronTransfer{}
	top := head.GetBlockHeader().GetRawData().GetNumber()
	for position := top - 20; position > top-60; position-- {
		block, err := retried(func() (*api.BlockExtention, error) { return live.CanonicalBlockByNum(ctx, position) })
		if err != nil {
			return nil, err
		}
		infos, err := retried(func() ([]*core.TransactionInfo, error) {
			return live.CanonicalTransactionInfoByBlockNum(ctx, position)
		})
		if err != nil {
			return nil, err
		}
		byID := map[string]*core.TransactionInfo{}
		for _, info := range infos {
			byID[hex.EncodeToString(info.GetId())] = info
		}
		inBlock := map[string]tronTransfer{}
		for _, transaction := range block.GetTransactions() {
			transfer, ok := classifyTronTransfer(uint64(position), transaction, byID[hex.EncodeToString(transaction.GetTxid())])
			if ok && inBlock[transfer.Kind].Tx == "" {
				inBlock[transfer.Kind] = transfer
			}
		}
		if len(inBlock) == len(tronTransferKinds) {
			picked = inBlock
			break
		}
		for kind, transfer := range inBlock {
			if picked[kind].Tx == "" {
				picked[kind] = transfer
			}
		}
	}
	transfers := make([]tronTransfer, 0, len(tronTransferKinds))
	var missing []string
	for _, kind := range tronTransferKinds {
		if picked[kind].Tx == "" {
			missing = append(missing, kind)
		}
		transfers = append(transfers, picked[kind])
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("no %s transfer in 40 blocks", strings.Join(missing, ", "))
	}
	return transfers, nil
}

// Read straight off the wire, apart from the product's own source.
func classifyTronTransfer(position uint64, transaction *api.TransactionExtention, info *core.TransactionInfo) (tronTransfer, bool) {
	contracts := transaction.GetTransaction().GetRawData().GetContract()
	rets := transaction.GetTransaction().GetRet()
	if info == nil || len(contracts) != 1 || len(rets) != 1 {
		return tronTransfer{}, false
	}
	transfer := tronTransfer{
		Block: position, Tx: hex.EncodeToString(transaction.GetTxid()), Fee: fmt.Sprint(info.GetFee()),
		Result: info.GetReceipt().GetResult().String(),
	}
	switch contracts[0].GetType() {
	case core.Transaction_Contract_TransferContract:
		var native core.TransferContract
		// A dust amount is address poisoning, and a free one leaves the fee effect unread.
		if proto.Unmarshal(contracts[0].GetParameter().GetValue(), &native) != nil || native.GetAmount() < 1_000_000 ||
			info.GetFee() <= 0 || bytes.Equal(native.GetOwnerAddress(), native.GetToAddress()) ||
			rets[0].GetContractRet() != core.Transaction_Result_SUCCESS {
			return tronTransfer{}, false
		}
		transfer.Kind, transfer.From, transfer.To = "TRX", tronBase58(native.GetOwnerAddress()), tronBase58(native.GetToAddress())
		transfer.Amount = fmt.Sprint(native.GetAmount())
		return transfer, true
	case core.Transaction_Contract_TriggerSmartContract:
		var call core.TriggerSmartContract
		if proto.Unmarshal(contracts[0].GetParameter().GetValue(), &call) != nil ||
			!bytes.Equal(call.GetContractAddress(), tronBytes(tronUSDT)) || call.GetCallValue() != 0 {
			return tronTransfer{}, false
		}
		data := call.GetData()
		if len(data) != 68 || !bytes.Equal(data[:4], erc20TransferSelector) || !bytes.Equal(data[4:16], make([]byte, 12)) {
			return tronTransfer{}, false
		}
		transfer.From = tronBase58(call.GetOwnerAddress())
		transfer.To = tronBase58(append([]byte{0x41}, data[16:36]...))
		amount := new(big.Int).SetBytes(data[36:68])
		transfer.Amount = amount.String()
		if amount.Sign() == 0 || transfer.From == transfer.To {
			return tronTransfer{}, false
		}
		succeeded := rets[0].GetContractRet() == core.Transaction_Result_SUCCESS &&
			info.GetResult() == core.TransactionInfo_SUCESS && info.GetReceipt().GetResult() == core.Transaction_Result_SUCCESS
		switch {
		case succeeded && len(info.GetLog()) == 1 && info.GetFee() > 0:
			transfer.Kind = "USDT"
		case succeeded && len(info.GetLog()) == 1:
			transfer.Kind = "free"
		case !succeeded && info.GetFee() > 0:
			transfer.Kind = "reverted"
		default:
			return tronTransfer{}, false
		}
		return transfer, true
	}
	return tronTransfer{}, false
}

type tronHolder struct {
	Holder string `json:"holder"`
	Fresh  string `json:"fresh"`
}

// A funded account (not a contract) holding TRX and USDT, and a fresh address the chain has never created.
func pickTronHolder() (tronHolder, error) {
	live, err := dialLiveTron()
	if err != nil {
		return tronHolder{}, err
	}
	defer live.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	account := func(address []byte) (*core.Account, error) {
		return retried(func() (*core.Account, error) { return live.GetAccount(ctx, &core.Account{Address: address}) })
	}
	fresh, err := account(tronBytes(tronFreshAddress))
	if err != nil {
		return tronHolder{}, err
	}
	if len(fresh.GetAddress()) != 0 {
		return tronHolder{}, fmt.Errorf("the fresh address %s exists on chain", tronFreshAddress)
	}
	candidates := slices.Clone(tronHolderCandidates)
	// Then whoever just moved USDT: exchanges do, every block.
	if head, err := retried(func() (*api.BlockExtention, error) { return live.CanonicalNowBlock(ctx) }); err == nil {
		for _, transaction := range head.GetTransactions() {
			contracts := transaction.GetTransaction().GetRawData().GetContract()
			var call core.TriggerSmartContract
			if len(contracts) == 1 && proto.Unmarshal(contracts[0].GetParameter().GetValue(), &call) == nil &&
				bytes.Equal(call.GetContractAddress(), tronBytes(tronUSDT)) {
				candidates = append(candidates, tronBase58(call.GetOwnerAddress()))
			}
		}
	}
	token, _ := tronaddress.NewTronAddressFromBase58(tronUSDT)
	for _, candidate := range candidates {
		owner, err := tronaddress.NewTronAddressFromBase58(candidate)
		if err != nil {
			continue
		}
		held, err := account(owner.Bytes())
		if err != nil {
			return tronHolder{}, err
		}
		if held.GetType() != core.AccountType_Normal || held.GetBalance() < 100_000_000 {
			continue
		}
		data := append([]byte{0x70, 0xa0, 0x82, 0x31}, append(make([]byte, 12), owner.Bytes()[1:]...)...)
		reply, err := retried(func() (*api.TransactionExtention, error) {
			return live.TriggerConstantContractContext(ctx, owner, token, hex.EncodeToString(data))
		})
		if err != nil {
			return tronHolder{}, err
		}
		if len(reply.GetConstantResult()) != 1 {
			continue
		}
		if new(big.Int).SetBytes(reply.GetConstantResult()[0]).Cmp(big.NewInt(1000_000_000)) >= 0 {
			return tronHolder{Holder: candidate, Fresh: tronFreshAddress}, nil
		}
	}
	return tronHolder{}, errors.New("no candidate holder is funded with TRX and USDT")
}
