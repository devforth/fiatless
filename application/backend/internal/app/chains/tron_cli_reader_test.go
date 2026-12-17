package chains

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc"

	tronapi "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	"github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
)

// The configured node's two answers about one transaction; any other call panics.
type recordedWallet struct {
	tronapi.WalletClient
	transaction *core.Transaction
	info        *core.TransactionInfo
}

func (w recordedWallet) GetTransactionById(
	context.Context, *tronapi.BytesMessage, ...grpc.CallOption,
) (*core.Transaction, error) {
	return w.transaction, nil
}

func (w recordedWallet) GetTransactionInfoById(
	context.Context, *tronapi.BytesMessage, ...grpc.CallOption,
) (*core.TransactionInfo, error) {
	return w.info, nil
}

// tron-unreadable-check's configured node: what java-tron records, or a refusal where it records nothing.
func TestTheTronCLIReaderReportsTheTransactionAsTheNodeRecordsIt(t *testing.T) {
	t.Parallel()
	const txID = "9c78f385a8e3d6e80624089a3e57851f3db6fde3b587e810a4e7842a0f70a140"
	id, _ := hex.DecodeString(txID)
	transfer := &core.Transaction{RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{
		{Type: core.Transaction_Contract_TransferContract}}}}
	for name, tc := range map[string]struct {
		wallet recordedWallet
		want   string
	}{
		"recorded": {recordedWallet{transaction: transfer,
			info: &core.TransactionInfo{Id: id, BlockNumber: 72441760}}, "TransferContract 72441760"},
		"no such transaction": {recordedWallet{transaction: &core.Transaction{}, info: &core.TransactionInfo{Id: id}},
			"no transaction with a contract"},
		"executed in no block": {recordedWallet{transaction: transfer, info: &core.TransactionInfo{}},
			"no record of the transaction executing"},
	} {
		t.Run(name, func(t *testing.T) {
			contract, block, err := tronCLIReader{wallet: tc.wallet}.TronTransaction(context.Background(), txID)
			got := fmt.Sprintf("%s %d", contract, block)
			if err != nil {
				got = err.Error()
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("read %q, want %q", got, tc.want)
			}
		})
	}
}
