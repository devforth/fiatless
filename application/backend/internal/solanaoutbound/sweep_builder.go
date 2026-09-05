package solanaoutbound

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/gagliardetto/solana-go"
	associatedtokenaccount "github.com/gagliardetto/solana-go/programs/associated-token-account"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/programs/token"
)

// ErrInvalidSweep means a consolidation could not be built from the plan given.
// It carries no signer or provider detail.
var ErrInvalidSweep = errors.New("invalid Solana consolidation")

// SPLTransferInstructionDataLength is the length of an SPL TransferChecked
// instruction's data: discriminator, little-endian u64 amount, decimals.
// ck_evm_sweep_erc20_plan_legs_kind_shape admits a token leg of 10 or 68
// bytes, so a different SPL instruction here would fail every plan's INSERT.
const SPLTransferInstructionDataLength = 10

// SPLTransferCheckedData is the exact instruction payload an SPL consolidation
// carries. The plan stores these bytes in evm_sweep_erc20_plan_legs.calldata
// and pins their digest; the builder re-encodes them and refuses to sign when
// they differ, which is a real cross-check only because both sides call this
// one encoder. A caller with an amount wider than u64 must refuse the plan
// rather than truncate.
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

// SweepSigner is the one capability a consolidation needs from a key. It is
// not Signer: a consolidation is paid for by the treasury and authorised by a
// deposit wallet, so neither key can build the transaction alone and the
// building lives here.
type SweepSigner interface {
	// Address is the base58 pubkey this key signs as. Case significant.
	Address() string
	// SignMessage signs the serialised transaction message.
	SignMessage(message []byte) ([]byte, error)
}

// SweepPlan is one consolidation: everything the transaction commits to. There
// is no funding leg: Solana names the fee payer separately, so the treasury
// pays for a transfer the deposit wallet authorises in one atomic transaction.
type SweepPlan struct {
	// Treasury is the fee payer and the destination.
	Treasury string
	// Source is the deposit wallet the money leaves; it authorises and pays nothing.
	Source string
	// Amount is in the asset's own atomic unit: lamports, or the mint's unit at Decimals.
	Amount uint64

	// Blockhash is the recent blockhash, base58 as the node reports it.
	Blockhash string
	// LastValidBlockHeight is carried into the signed evidence: it is what makes
	// a non-inclusion provable, and so what can release a crashed send's holds.
	LastValidBlockHeight uint64

	// Mint empty means native SOL. Everything below is the SPL case.
	Mint string
	// Decimals goes into the instruction so the cluster checks it against the mint.
	Decimals uint8
}

// SignedSweep is the built and signed transaction plus the facts a caller must
// persist; every accessor reads what was produced, never the request.
type SignedSweep struct {
	wire      []byte
	digest    [sha256.Size]byte
	txHash    string
	feePayer  string
	source    string
	blockhash string
	lastValid uint64
}

// WireBytes is the exact serialised transaction to broadcast.
func (s SignedSweep) WireBytes() []byte { return append([]byte(nil), s.wire...) }

// SHA256 is the digest of those bytes.
func (s SignedSweep) SHA256() [sha256.Size]byte { return s.digest }

// TxHash is the first signature as 0x-prefixed lowercase hex, the one spelling
// internal/chainsync/solana writes to chain_transactions; a base58 value could
// never join the transaction it sent.
func (s SignedSweep) TxHash() string { return s.txHash }

// ProtocolIdentity is the document the signed-intent trigger reads.
// from_address is the authority, not the fee payer: the trigger requires it to
// equal the address the lane allocated, which is the deposit wallet.
func (s SignedSweep) ProtocolIdentity() map[string]any {
	return map[string]any{
		"from_address":            s.source,
		"fee_payer":               s.feePayer,
		"recent_blockhash":        s.blockhash,
		"last_valid_block_height": s.lastValid,
	}
}

// BuildSignedSweep builds one consolidation and signs it with both keys. The
// treasury signs first: on Solana the fee payer is account key zero and
// therefore signature zero, and the cluster verifies against that order.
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
			"%w: the plan consolidates to %q but the treasury key holds %q",
			ErrInvalidSweep, plan.Treasury, treasury.Address())
	}
	if plan.Source == "" || plan.Source != source.Address() {
		return SignedSweep{}, fmt.Errorf(
			"%w: the plan sweeps %q but the source key holds %q",
			ErrInvalidSweep, plan.Source, source.Address())
	}
	// A self-sweep pays a fee to move nothing; on the SPL path both sides
	// derive one token account.
	if plan.Treasury == plan.Source {
		return SignedSweep{}, fmt.Errorf(
			"%w: the source and the treasury are the same account", ErrInvalidSweep)
	}
	if plan.Amount == 0 {
		return SignedSweep{}, fmt.Errorf("%w: a positive amount is required", ErrInvalidSweep)
	}
	if plan.LastValidBlockHeight == 0 {
		return SignedSweep{}, fmt.Errorf(
			"%w: a consolidation must pin the last block height its blockhash is "+
				"valid at, or a crashed send can never be terminalised", ErrInvalidSweep)
	}
	treasuryKey, err := solana.PublicKeyFromBase58(plan.Treasury)
	if err != nil {
		return SignedSweep{}, fmt.Errorf("%w: unusable treasury %q: %v",
			ErrInvalidSweep, plan.Treasury, err)
	}
	sourceKey, err := solana.PublicKeyFromBase58(plan.Source)
	if err != nil {
		return SignedSweep{}, fmt.Errorf("%w: unusable source %q: %v",
			ErrInvalidSweep, plan.Source, err)
	}
	blockhash, err := solana.HashFromBase58(plan.Blockhash)
	if err != nil {
		return SignedSweep{}, fmt.Errorf("%w: unusable blockhash: %v", ErrInvalidSweep, err)
	}

	instructions, err := sweepInstructions(plan, treasuryKey, sourceKey)
	if err != nil {
		return SignedSweep{}, err
	}
	transaction, err := solana.NewTransaction(
		instructions, blockhash, solana.TransactionPayer(treasuryKey))
	if err != nil {
		return SignedSweep{}, fmt.Errorf("build the Solana consolidation: %w", err)
	}

	message, err := transaction.Message.MarshalBinary()
	if err != nil {
		return SignedSweep{}, fmt.Errorf("serialise the consolidation message: %w", err)
	}
	// Exactly two: a third means an instruction needs a key this lane lacks,
	// one means the source's authorisation was dropped.
	required := int(transaction.Message.Header.NumRequiredSignatures)
	if required != 2 {
		return SignedSweep{}, fmt.Errorf(
			"%w: the consolidation needs %d signatures, want 2", ErrInvalidSweep, required)
	}
	signatures := make([]solana.Signature, required)
	for index := 0; index < required; index++ {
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
	return SignedSweep{
		wire:      wire,
		digest:    sha256.Sum256(wire),
		txHash:    "0x" + hex.EncodeToString(signatures[0][:]),
		feePayer:  plan.Treasury,
		source:    plan.Source,
		blockhash: plan.Blockhash,
		lastValid: plan.LastValidBlockHeight,
	}, nil
}

// sweepInstructions is the whole difference between a SOL and an SPL consolidation.
func sweepInstructions(
	plan SweepPlan, treasuryKey, sourceKey solana.PublicKey,
) ([]solana.Instruction, error) {
	if plan.Mint == "" {
		// Native: the treasury pays the fee, so the deposit wallet may be emptied to zero.
		return []solana.Instruction{
			system.NewTransferInstruction(plan.Amount, sourceKey, treasuryKey).Build(),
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
	destinationAccount, err := sweepTokenAccount(plan.Treasury, plan.Mint)
	if err != nil {
		return nil, err
	}
	// TransferChecked, so the cluster refuses a scale that disagrees with the
	// mint. The authority is the source wallet, the account holding the tokens.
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
		// Always, and idempotent: whether the treasury's token account exists
		// has no durable record and can change; the no-op costs nothing and
		// the create costs rent the fee ceiling covers.
		//
		// ponytail: always paying for the possibility of a create. If the rent
		// in the ceiling ever matters, ask the node once per (treasury, mint)
		// and cache it, never per plan.
		associatedtokenaccount.NewCreateIdempotentInstruction(
			treasuryKey, treasuryKey, mint).Build(),
		transfer,
	}, nil
}

// sweepTokenAccount derives one associated token account. Derived, never
// carried in the plan: an SPL instruction names accounts, so a wrong one sends
// the right token to the wrong holder while every owner check still passes.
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
