package solana

import (
	"encoding/json"
	"testing"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

func transactionWith(
	t *testing.T, accounts []solanago.PublicKey, instructions []solanago.CompiledInstruction,
) solanarpc.TransactionWithMeta {
	t.Helper()
	transaction := solanago.Transaction{
		Signatures: []solanago.Signature{{1}},
		Message: solanago.Message{
			AccountKeys:  accounts,
			Instructions: instructions,
		},
	}
	encoded, err := json.Marshal(transaction)
	if err != nil {
		t.Fatalf("encode the transaction: %v", err)
	}
	var raw solanarpc.DataBytesOrJSON
	if err := raw.UnmarshalJSON(encoded); err != nil {
		t.Fatalf("wrap the transaction: %v", err)
	}
	return solanarpc.TransactionWithMeta{
		Transaction: &raw,
		Meta:        &solanarpc.TransactionMeta{Fee: 5000},
	}
}

func votePayer() solanago.PublicKey {
	return solanago.MustPublicKeyFromBase58("9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM")
}

func TestAConsensusVoteIsDropped(t *testing.T) {
	vote := transactionWith(t,
		[]solanago.PublicKey{votePayer(), solanago.VoteProgramID},
		[]solanago.CompiledInstruction{{ProgramIDIndex: 1}})

	dropped, err := isSimpleVoteTransaction(vote)
	if err != nil {
		t.Fatalf("classify a vote: %v", err)
	}
	if !dropped {
		t.Fatal("a consensus vote was kept")
	}
}

// Non-vacuity: a filter dropping everything would pass the test above.
func TestATransferIsKept(t *testing.T) {
	transfer := transactionWith(t,
		[]solanago.PublicKey{votePayer(), solanago.SystemProgramID},
		[]solanago.CompiledInstruction{{ProgramIDIndex: 1}})

	dropped, err := isSimpleVoteTransaction(transfer)
	if err != nil {
		t.Fatalf("classify a transfer: %v", err)
	}
	if dropped {
		t.Fatal("a system transfer was dropped as a vote")
	}
}

func TestAVoteAlongsideOtherWorkIsKept(t *testing.T) {
	mixed := transactionWith(t,
		[]solanago.PublicKey{votePayer(), solanago.VoteProgramID, solanago.SystemProgramID},
		[]solanago.CompiledInstruction{{ProgramIDIndex: 1}, {ProgramIDIndex: 2}})

	dropped, err := isSimpleVoteTransaction(mixed)
	if err != nil {
		t.Fatalf("classify a mixed transaction: %v", err)
	}
	if dropped {
		t.Fatal("a transaction carrying a transfer beside a vote was dropped")
	}
}

func TestAnUnresolvableProgramIsKept(t *testing.T) {
	broken := transactionWith(t,
		[]solanago.PublicKey{votePayer()},
		[]solanago.CompiledInstruction{{ProgramIDIndex: 99}})

	dropped, err := isSimpleVoteTransaction(broken)
	if err != nil {
		t.Fatalf("classify an unresolvable program: %v", err)
	}
	if dropped {
		t.Fatal("a transaction with an unresolvable program was dropped as a vote")
	}
}

func TestAnEmptyTransactionIsKept(t *testing.T) {
	empty := transactionWith(t, []solanago.PublicKey{votePayer()}, nil)
	dropped, err := isSimpleVoteTransaction(empty)
	if err != nil {
		t.Fatalf("classify an empty transaction: %v", err)
	}
	if dropped {
		t.Fatal("an instruction-less transaction was dropped as a vote")
	}
}
