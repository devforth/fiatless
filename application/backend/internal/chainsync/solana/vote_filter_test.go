package solana

import (
	"encoding/json"
	"testing"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// transactionWith builds a TransactionWithMeta from a message the node would
// have returned as JSON, which is the encoding the source reads.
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

// TestAConsensusVoteIsDropped is the capacity fix. Roughly three quarters of
// Solana mainnet is validators voting, every vote pays a fee, and the decoder
// emits a fee event for anything that paid one — so without this filter each
// vote became a chain_transactions row plus a chain_effects row recording a
// validator paying itself. On the order of 400 million rows a day, none of them
// ever read.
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

// TestATransferIsKept, first among the negatives, because a filter that dropped
// everything would also pass the test above.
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

// TestAVoteAlongsideOtherWorkIsKept is the narrowness the filter depends on.
//
// The test is ONE instruction and it must stay that way: a transaction that
// touches the vote program alongside anything else is where a real transfer
// could hide, and dropping it would lose a deposit with no error anywhere. This
// matches Solana's own is_simple_vote_transaction.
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

// TestAnUnresolvableProgramIsKept. A program index the message cannot resolve is
// not evidence of a vote. Keeping it costs one row; dropping it on a failed
// lookup could discard a real transfer.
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

// TestAnEmptyTransactionIsKept. Zero instructions is not one instruction.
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
