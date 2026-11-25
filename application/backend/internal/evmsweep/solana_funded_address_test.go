package evmsweep

import (
	"context"
	"testing"

	"fiatless/internal/solanaoutbound"

	"github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// Lamports an outsider sent to a token account's address before anyone opened it.
type fundedAddressRPC struct {
	solanaoutbound.RPC
	lamports uint64
}

func (r fundedAddressRPC) GetAccountInfoWithOpts(
	context.Context, solana.PublicKey, *solanarpc.GetAccountInfoOpts,
) (*solanarpc.GetAccountInfoResult, error) {
	return &solanarpc.GetAccountInfoResult{Value: &solanarpc.Account{
		Lamports: r.lamports, Owner: solana.SystemProgramID, Data: solanarpc.DataBytesOrJSONFromBytes(nil),
	}}, nil
}

func (fundedAddressRPC) GetMinimumBalanceForRentExemption(
	context.Context, uint64, solanarpc.CommitmentType,
) (uint64, error) {
	return 2_039_280, nil
}

// Round 22b: such an address is missing, not unusable, or one outsider's transfer stops every sweep of the mint.
func TestATokenAccountAddressAnOutsiderFundedReadsMissing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	owner, mint := solana.NewWallet().PublicKey().String(), solana.NewWallet().PublicKey().String()
	for _, test := range []struct {
		name     string
		lamports uint64
		rent     int64
	}{
		{"below the minimum", 890_880, 1_148_400},
		{"past the minimum", 5_000_000, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			outbound, err := solanaoutbound.NewNodeRPC(fundedAddressRPC{lamports: test.lamports}, "")
			if err != nil {
				t.Fatal(err)
			}
			node := &SolanaSweepNode{outbound: outbound}
			if balance, err := node.SPLBalanceAtHead(ctx, owner, mint); err != nil || balance.Sign() != 0 {
				t.Errorf("a deposit's funded token account address holds %v (%v), want none of the mint", balance, err)
			}
			if rent, err := node.TokenAccountRentLamports(ctx, owner, mint); err != nil || rent != test.rent {
				t.Errorf("opening the treasury's funded token account costs %d (%v), want %d", rent, err, test.rent)
			}
		})
	}
}
