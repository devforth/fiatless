package solana

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"testing"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/vote"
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

// Built and serialized by solana-go, the encoding a node serves.
func builtTransaction(t *testing.T, instruction solanago.Instruction) solanarpc.TransactionWithMeta {
	t.Helper()
	transaction, err := solanago.NewTransaction(
		[]solanago.Instruction{instruction}, solanago.Hash{1}, solanago.TransactionPayer(votePayer()))
	if err != nil {
		t.Fatalf("build the transaction: %v", err)
	}
	transaction.Signatures = []solanago.Signature{{1}}
	raw, err := transaction.MarshalBinary()
	if err != nil {
		t.Fatalf("encode the transaction: %v", err)
	}
	return solanarpc.TransactionWithMeta{
		Transaction: solanarpc.DataBytesOrJSONFromBytes(raw),
		Meta:        &solanarpc.TransactionMeta{Fee: 5000},
	}
}

func votePayer() solanago.PublicKey {
	return solanago.MustPublicKeyFromBase58("9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM")
}

func voteInstruction(kind uint32) solanago.CompiledInstruction {
	return solanago.CompiledInstruction{
		ProgramIDIndex: 1, Data: binary.LittleEndian.AppendUint32(nil, kind),
	}
}

// Solana's VoteInstruction order; only the consensus votes may be dropped.
var consensusVoteNumbers = map[uint32]bool{2: true, 6: true, 8: true, 9: true, 12: true, 13: true, 14: true, 15: true}

func TestOnlyConsensusVoteKindsAreDropped(t *testing.T) {
	// 20 is past the last kind the library knows: a future instruction is kept, not guessed at.
	for kind := uint32(0); kind <= 20; kind++ {
		t.Run(fmt.Sprintf("%d %s", kind, vote.InstructionIDToName(kind)), func(t *testing.T) {
			transaction := transactionWith(t,
				[]solanago.PublicKey{votePayer(), solanago.VoteProgramID},
				[]solanago.CompiledInstruction{voteInstruction(kind)})
			dropped, err := isSimpleVoteTransaction(transaction)
			if err != nil {
				t.Fatalf("classify vote instruction %d: %v", kind, err)
			}
			if dropped != consensusVoteNumbers[kind] {
				t.Fatalf("vote instruction %d dropped = %v, want %v", kind, dropped, consensusVoteNumbers[kind])
			}
		})
	}
}

func TestAVoteAccountWithdrawalIsKept(t *testing.T) {
	voteAccount, recipient := solanago.PublicKey{0x0a}, solanago.PublicKey{0x0b}
	withdrawal := builtTransaction(t,
		vote.NewWithdrawInstruction(3_000_000_000, voteAccount, recipient, votePayer()).Build())

	dropped, err := isSimpleVoteTransaction(withdrawal)
	if err != nil {
		t.Fatalf("classify a vote-account withdrawal: %v", err)
	}
	if dropped {
		t.Fatal("a Withdraw paying a recipient was dropped as a consensus vote")
	}
}

// Non-vacuity for the test above, in the encoding validators send today.
func TestATowerSyncVoteIsDropped(t *testing.T) {
	sync := vote.TowerSyncUpdate{Lockouts: []vote.Lockout{{Slot: 100, ConfirmationCount: 1}}}
	tower := builtTransaction(t, vote.NewTowerSyncInstruction(sync, solanago.PublicKey{0x0a}, votePayer()).Build())

	dropped, err := isSimpleVoteTransaction(tower)
	if err != nil {
		t.Fatalf("classify a TowerSync vote: %v", err)
	}
	if !dropped {
		t.Fatal("a TowerSync consensus vote was kept")
	}
}

func TestAVoteInstructionWithoutAKindIsKept(t *testing.T) {
	short := transactionWith(t,
		[]solanago.PublicKey{votePayer(), solanago.VoteProgramID},
		[]solanago.CompiledInstruction{{ProgramIDIndex: 1, Data: []byte{14, 0, 0}}})

	dropped, err := isSimpleVoteTransaction(short)
	if err != nil {
		t.Fatalf("classify a truncated vote instruction: %v", err)
	}
	if dropped {
		t.Fatal("a vote instruction too short to name its kind was dropped")
	}
}

// Non-vacuity: a filter dropping everything would pass the consensus cases.
func TestATransferIsKept(t *testing.T) {
	transfer := transactionWith(t,
		[]solanago.PublicKey{votePayer(), solanago.SystemProgramID},
		[]solanago.CompiledInstruction{voteInstruction(vote.Instruction_TowerSync)})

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
		[]solanago.CompiledInstruction{voteInstruction(vote.Instruction_TowerSync), {ProgramIDIndex: 2}})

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
		[]solanago.CompiledInstruction{{ProgramIDIndex: 99, Data: binary.LittleEndian.AppendUint32(nil, 14)}})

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
