package solanaoutbound

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"

	"github.com/gagliardetto/solana-go"
	associatedtokenaccount "github.com/gagliardetto/solana-go/programs/associated-token-account"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/programs/token"
)

var ErrInvalidSweep = errors.New("invalid Solana consolidation")

// TransferChecked's data: its tag, a u64 amount and the decimals; any other length is another instruction.
const SPLTransferInstructionDataLength = 10

// Planner and builder must both use this encoder: the digest cross-check depends on it.
// A caller with an amount wider than u64 must refuse the plan, not truncate.
func SPLTransferCheckedData(amount uint64, decimals uint8) ([]byte, error) {
	instruction := token.NewTransferCheckedInstruction(
		amount, decimals,
		solana.PublicKey{}, solana.PublicKey{}, solana.PublicKey{},
		solana.PublicKey{}, nil,
	).Build()
	data, err := instruction.Data()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSweep, err)
	}
	if len(data) != SPLTransferInstructionDataLength {
		return nil, fmt.Errorf(
			"%w: an SPL transfer instruction is %d bytes, and the sweep schema admits %d",
			ErrInvalidSweep, len(data), SPLTransferInstructionDataLength)
	}
	return data, nil
}

type SweepSigner interface {
	Address() string
	SignMessage(message []byte) ([]byte, error)
}

// No funding leg: the treasury is the fee payer of a transfer the deposit wallet authorises.
type SweepPlan struct {
	// Treasury pays the fee and the token account's rent; Destination gets the amount: the treasury too, or the address
	// the shop named for a held payment.
	Treasury    string
	Source      string
	Destination string
	Amount      uint64

	Blockhash            string
	LastValidBlockHeight uint64

	// Empty means native SOL.
	Mint     string
	Decimals uint8
}

type SignedSweep struct {
	wire      []byte
	digest    [sha256.Size]byte
	txHash    string
	feePayer  string
	source    string
	blockhash string
	lastValid uint64
}

func (s SignedSweep) WireBytes() []byte { return append([]byte(nil), s.wire...) }

func (s SignedSweep) SHA256() [sha256.Size]byte { return s.digest }

// The first signature as ingestion spells it (base58), so settlement joins on it.
func (s SignedSweep) TxHash() string { return s.txHash }

// from_address is the authority, not the fee payer: the trigger matches it to the allocated deposit wallet.
func (s SignedSweep) ProtocolIdentity() map[string]any {
	return map[string]any{
		"from_address":            s.source,
		"fee_payer":               s.feePayer,
		"recent_blockhash":        s.blockhash,
		"last_valid_block_height": s.lastValid,
	}
}

func BuildSignedSweep(
	treasury SweepSigner,
	source SweepSigner,
	plan SweepPlan,
) (SignedSweep, error) {
	if treasury == nil || source == nil {
		return SignedSweep{}, fmt.Errorf("%w: two signers are required", ErrInvalidSweep)
	}
	if plan.Treasury == "" || plan.Treasury != treasury.Address() {
		return SignedSweep{}, fmt.Errorf(
			"%w: the plan's fee payer is %q but the treasury key holds %q",
			ErrInvalidSweep, plan.Treasury, treasury.Address())
	}
	if plan.Source == "" || plan.Source != source.Address() {
		return SignedSweep{}, fmt.Errorf(
			"%w: the plan sweeps %q but the source key holds %q",
			ErrInvalidSweep, plan.Source, source.Address())
	}
	if err := checkSweepPlan(plan); err != nil {
		return SignedSweep{}, err
	}
	if plan.LastValidBlockHeight == 0 {
		return SignedSweep{}, fmt.Errorf(
			"%w: a consolidation must pin the last block height its blockhash is "+
				"valid at, or a crashed send can never be terminalised", ErrInvalidSweep)
	}
	transaction, treasuryKey, sourceKey, err := sweepTransaction(plan)
	if err != nil {
		return SignedSweep{}, err
	}

	message, err := transaction.Message.MarshalBinary()
	if err != nil {
		return SignedSweep{}, fmt.Errorf("serialise the consolidation message: %w", err)
	}
	// Exactly two: one drops the source's authorisation, three needs a key this lane lacks.
	required := int(transaction.Message.Header.NumRequiredSignatures)
	if required != 2 {
		return SignedSweep{}, fmt.Errorf(
			"%w: the consolidation needs %d signatures, want 2", ErrInvalidSweep, required)
	}
	signatures := make([]solana.Signature, required)
	for index := range required {
		account := transaction.Message.AccountKeys[index]
		var signer SweepSigner
		switch account {
		case treasuryKey:
			signer = treasury
		case sourceKey:
			signer = source
		default:
			return SignedSweep{}, fmt.Errorf(
				"%w: the consolidation requires a signature from %s, which this lane "+
					"holds no key for", ErrInvalidSweep, account)
		}
		raw, err := signer.SignMessage(message)
		if err != nil {
			return SignedSweep{}, fmt.Errorf("%w: %v", ErrInvalidSweep, err)
		}
		if len(raw) != len(solana.Signature{}) {
			return SignedSweep{}, fmt.Errorf(
				"%w: a signature is %d bytes, want %d",
				ErrInvalidSweep, len(raw), len(solana.Signature{}))
		}
		copy(signatures[index][:], raw)
		// Verified here, not on the cluster after the window was spent.
		if !signatures[index].Verify(account, message) {
			return SignedSweep{}, fmt.Errorf(
				"%w: the signature for %s does not verify against the message it signs",
				ErrInvalidSweep, account)
		}
	}
	transaction.Signatures = signatures

	wire, err := transaction.MarshalBinary()
	if err != nil {
		return SignedSweep{}, fmt.Errorf("serialise the Solana consolidation: %w", err)
	}
	txHash, err := chainsolana.NormalizeSignature(signatures[0].String())
	if err != nil {
		return SignedSweep{}, fmt.Errorf("%w: %v", ErrInvalidSweep, err)
	}
	return SignedSweep{
		wire:      wire,
		digest:    sha256.Sum256(wire),
		txHash:    txHash,
		feePayer:  plan.Treasury,
		source:    plan.Source,
		blockhash: plan.Blockhash,
		lastValid: plan.LastValidBlockHeight,
	}, nil
}

// The consolidation the node runs dry: unsigned, both signature slots zero, as a dry run without sigVerify takes it.
func UnsignedSweep(plan SweepPlan) ([]byte, error) {
	if err := checkSweepPlan(plan); err != nil {
		return nil, err
	}
	transaction, _, _, err := sweepTransaction(plan)
	if err != nil {
		return nil, err
	}
	return transaction.MarshalBinary()
}

func checkSweepPlan(plan SweepPlan) error {
	if plan.Treasury == plan.Source {
		return fmt.Errorf("%w: the source and the treasury are the same account", ErrInvalidSweep)
	}
	if plan.Amount == 0 {
		return fmt.Errorf("%w: a positive amount is required", ErrInvalidSweep)
	}
	return nil
}

// The treasury pays the fee, so it is account zero; the source authorises, so it is the other signer.
func sweepTransaction(plan SweepPlan) (*solana.Transaction, solana.PublicKey, solana.PublicKey, error) {
	treasuryKey, err := solana.PublicKeyFromBase58(plan.Treasury)
	if err != nil {
		return nil, solana.PublicKey{}, solana.PublicKey{}, fmt.Errorf("%w: unusable treasury %q: %v",
			ErrInvalidSweep, plan.Treasury, err)
	}
	sourceKey, err := solana.PublicKeyFromBase58(plan.Source)
	if err != nil {
		return nil, solana.PublicKey{}, solana.PublicKey{}, fmt.Errorf("%w: unusable source %q: %v",
			ErrInvalidSweep, plan.Source, err)
	}
	blockhash, err := solana.HashFromBase58(plan.Blockhash)
	if err != nil {
		return nil, solana.PublicKey{}, solana.PublicKey{}, fmt.Errorf("%w: unusable blockhash: %v",
			ErrInvalidSweep, err)
	}
	instructions, err := sweepInstructions(plan, treasuryKey, sourceKey)
	if err != nil {
		return nil, solana.PublicKey{}, solana.PublicKey{}, err
	}
	transaction, err := solana.NewTransaction(instructions, blockhash, solana.TransactionPayer(treasuryKey))
	if err != nil {
		return nil, solana.PublicKey{}, solana.PublicKey{}, fmt.Errorf("build the Solana consolidation: %w", err)
	}
	return transaction, treasuryKey, sourceKey, nil
}

func sweepInstructions(
	plan SweepPlan, treasuryKey, sourceKey solana.PublicKey,
) ([]solana.Instruction, error) {
	destinationKey, err := solana.PublicKeyFromBase58(plan.Destination)
	if err != nil {
		return nil, fmt.Errorf("%w: unusable destination %q: %v", ErrInvalidSweep, plan.Destination, err)
	}
	if plan.Mint == "" {
		// Native: the treasury pays the fee, so the deposit wallet may be emptied to zero.
		return []solana.Instruction{
			system.NewTransferInstruction(plan.Amount, sourceKey, destinationKey).Build(),
		}, nil
	}
	mint, err := solana.PublicKeyFromBase58(plan.Mint)
	if err != nil {
		return nil, fmt.Errorf("%w: unusable mint %q: %v", ErrInvalidSweep, plan.Mint, err)
	}
	sourceAccount, err := sweepTokenAccount(plan.Source, plan.Mint)
	if err != nil {
		return nil, err
	}
	destinationAccount, err := sweepTokenAccount(plan.Destination, plan.Mint)
	if err != nil {
		return nil, err
	}
	// TransferChecked: the cluster refuses a scale that disagrees with the mint.
	transfer := token.NewTransferCheckedInstruction(
		plan.Amount, plan.Decimals,
		sourceAccount, mint, destinationAccount, sourceKey, nil,
	).Build()
	data, err := transfer.Data()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSweep, err)
	}
	// The exact bytes the plan priced; a length check alone admits any ten-byte payload.
	expected, err := SPLTransferCheckedData(plan.Amount, plan.Decimals)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(data, expected) {
		return nil, fmt.Errorf(
			"%w: the SPL transfer instruction does not encode the plan's amount and scale",
			ErrInvalidSweep)
	}

	return []solana.Instruction{
		// Always and idempotent: nothing records whether the destination's account exists; the ceiling covers rent.
		associatedtokenaccount.NewCreateIdempotentInstruction(
			treasuryKey, destinationKey, mint).Build(),
		transfer,
	}, nil
}

// Derived, never carried in the plan: a wrong account sends the token to the wrong holder unnoticed.
func sweepTokenAccount(owner, mint string) (solana.PublicKey, error) {
	derived, err := AssociatedTokenAccount(owner, mint)
	if err != nil {
		return solana.PublicKey{}, fmt.Errorf("%w: %v", ErrInvalidSweep, err)
	}
	key, err := solana.PublicKeyFromBase58(derived)
	if err != nil {
		return solana.PublicKey{}, fmt.Errorf("%w: %v", ErrInvalidSweep, err)
	}
	return key, nil
}
