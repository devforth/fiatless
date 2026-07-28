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
// It never carries a signer or provider detail, for the same reason
// ErrInvalidSigner does not.
var ErrInvalidSweep = errors.New("invalid Solana consolidation")

// SPLTransferInstructionDataLength is how long an SPL TransferChecked
// instruction's data is: a one-byte discriminator, a little-endian u64 amount,
// and a one-byte decimals field.
//
// It is exported and asserted rather than merely known, because the sweep
// schema pins it too. ck_evm_sweep_erc20_plan_legs_kind_shape (migration 86)
// admits a token leg whose calldata is 10 or 68 bytes -- 68 being the
// ERC-20/TRC-20 ABI encoding -- so a change to a different SPL instruction here
// would make every Solana token plan fail its INSERT, one row at a time, with a
// constraint name and no explanation.
const SPLTransferInstructionDataLength = 10

// SPLTransferCheckedData is the exact instruction payload an SPL consolidation
// carries: the bytes a plan prices, pins a digest for, and later signs.
//
// It is exported and shared rather than encoded twice. The consolidation plan
// stores these bytes in evm_sweep_erc20_plan_legs.calldata and pins their
// digest; the builder below re-encodes them from the plan's own amount and
// decimals and refuses to sign when the two differ. Both sides calling ONE
// encoder is what makes that comparison a real cross-check instead of two
// implementations of a wire format agreeing by luck — which is how a
// calldata_digest ends up describing something that was never sent.
//
// The amount is a u64 because that is what the instruction holds. A caller with
// a wider value must refuse the plan rather than truncate: a truncated amount is
// a transfer of the wrong number that every check on the ADDRESSES still passes.
func SPLTransferCheckedData(amount uint64, decimals uint8) ([]byte, error) {
	// Encoded through the same program bindings the instruction itself uses, so
	// a discriminator change in solana-go moves both sides together.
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

// SweepSigner is the one capability a consolidation needs from a key: a raw
// ed25519 signature over a serialised message.
//
// It is not Signer. Signer.Sign BUILDS a whole transaction from a TransferPlan
// and pays for it with the same key that authorises it -- which is exactly the
// shape a consolidation cannot use, because a consolidation is paid for by the
// treasury and authorised by a deposit wallet. Neither key can build this
// transaction alone, so the building moves here and the keys keep only the one
// thing they must not delegate.
type SweepSigner interface {
	// Address is the base58 pubkey this key signs as. Case significant.
	Address() string
	// SignMessage signs the serialised transaction message.
	SignMessage(message []byte) ([]byte, error)
}

// SweepPlan is one consolidation: everything the transaction commits to.
//
// # Why there is no funding leg
//
// A Solana transaction names its FEE PAYER separately from the accounts it acts
// on. So the treasury pays for a transfer the deposit wallet authorises, in ONE
// atomic transaction carrying two signatures, and both keys are already in this
// system's custody. There is no gas top-up to send first, no second fee, and no
// permanent native dust left in a deposit address to pay for its own next sweep.
type SweepPlan struct {
	// Treasury is the fee payer AND the destination. On a consolidation those
	// are the same account by definition: the money is going home.
	Treasury string
	// Source is the deposit wallet the money leaves. It authorises, and pays
	// nothing.
	Source string
	// Amount is in the asset's own atomic unit: lamports when Mint is empty, and
	// the mint's own unit at Decimals otherwise.
	Amount uint64

	// Blockhash is the recent blockhash the cluster checks against its window,
	// in base58 as the node reports it.
	Blockhash string
	// LastValidBlockHeight is the last block height at which Blockhash is still
	// accepted. It is carried into the signed evidence because it is what makes
	// a non-inclusion PROVABLE rather than merely unobserved -- the only thing
	// that can terminalise a crashed-after-send attempt without a node round
	// trip, and therefore the only thing that can release its fee hold.
	LastValidBlockHeight uint64

	// Mint empty means native SOL. Everything below is the SPL case.
	Mint string
	// Decimals is the mint's own scale. It goes into the instruction so the
	// CLUSTER re-derives it from the mint and refuses a transfer whose scale
	// disagrees, rather than moving an amount computed at the wrong scale.
	Decimals uint8
}

// SignedSweep is the built and signed transaction plus the facts a caller must
// persist about it. Every accessor reads what was actually produced, never the
// request.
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

// TxHash is the transaction's identity in this deployment's ONE spelling: the
// first signature, 0x-prefixed lowercase hex.
//
// Not base58, which is how the RPC reports it. internal/chainsync/solana's
// decoder normalises every identifier to 0x-hex before it reaches
// chain_transactions, so a base58 value here would be a second spelling of one
// identity — and a sweep stored that way could never join the transaction it
// actually sent. That is how a settlement fails to find its own transaction.
func (s SignedSweep) TxHash() string { return s.txHash }

// ProtocolIdentity is the document the signed-intent trigger reads.
//
// from_address is the AUTHORITY, not the fee payer. The trigger requires it to
// equal the address the lane allocated, and the lane allocates against the
// deposit wallet the money leaves — the treasury is paying, which is a different
// question from whose money moved.
func (s SignedSweep) ProtocolIdentity() map[string]any {
	return map[string]any{
		"from_address":            s.source,
		"fee_payer":               s.feePayer,
		"recent_blockhash":        s.blockhash,
		"last_valid_block_height": s.lastValid,
	}
}

// BuildSignedSweep builds one consolidation and signs it with both keys.
//
// The treasury signs first because it is the fee payer, and on Solana the fee
// payer is account key zero and therefore signature zero. That ordering is not a
// convention this code chooses: it is what the cluster verifies against, and
// getting it backwards produces a transaction whose signatures verify against
// the wrong keys and which is rejected on arrival.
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
	// A sweep to itself spends a fee to move nothing, and on the SPL path it
	// would derive one token account for both sides of a transfer.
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
	// Exactly two required signatures, and they are the two keys we hold. A third
	// would mean an instruction was added that needs an authority this lane
	// cannot produce, and one would mean the source's authorisation was dropped —
	// which would be a transaction the treasury pays for and nobody authorised.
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
		// Verified against the message here, not trusted. A signer that returned
		// bytes for a DIFFERENT message would otherwise produce a transaction the
		// cluster rejects after the fee window is already spent, and the failure
		// would name nothing.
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

// sweepInstructions is the whole difference between a SOL and an SPL
// consolidation.
func sweepInstructions(
	plan SweepPlan, treasuryKey, sourceKey solana.PublicKey,
) ([]solana.Instruction, error) {
	if plan.Mint == "" {
		// Native. The lamports leave the deposit wallet and the treasury pays the
		// fee, so the deposit wallet can be emptied completely — a system account
		// at zero lamports is reaped and recreated by its next deposit, which is
		// why nothing has to be retained here.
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
	// Checked, so the cluster refuses a transfer whose decimals disagree with
	// the mint. The AUTHORITY is the source wallet, not the fee payer: an SPL
	// instruction names ACCOUNTS, and the account that must consent to a debit is
	// the one holding the tokens.
	transfer := token.NewTransferCheckedInstruction(
		plan.Amount, plan.Decimals,
		sourceAccount, mint, destinationAccount, sourceKey, nil,
	).Build()
	data, err := transfer.Data()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSweep, err)
	}
	// The EXACT bytes the plan priced, not merely their length.
	//
	// A length check alone admits any ten-byte payload, so a different amount or
	// a different scale would pass it — and the amount is the whole money value
	// of this transaction. Comparing against the shared encoder means the bytes
	// the plan pinned a digest for and the bytes being signed are the same bytes
	// or the signing fails.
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
		// Always, and idempotent.
		//
		// Whether the treasury's token account for this mint already exists is a
		// question with two answers over time and no durable place to record
		// which one was true when the plan was priced. Asking the node and
		// storing the answer would add a column, a staleness window, and a race
		// this lane does not control; the idempotent instruction is a no-op when
		// the account is there and costs only its rent when it is not, which the
		// fee ceiling covers either way. Payer is the treasury, which is also the
		// owner: it is funding its own account.
		//
		// ponytail: always paying for the possibility of a create. If the rent in
		// the ceiling ever matters, ask the node once per (treasury, mint) and
		// cache it — never per plan.
		associatedtokenaccount.NewCreateIdempotentInstruction(
			treasuryKey, treasuryKey, mint).Build(),
		transfer,
	}, nil
}

// sweepTokenAccount derives one associated token account.
//
// Derived, never carried in the plan. An SPL instruction names ACCOUNTS rather
// than owners, so a wrong one sends the right token to the wrong holder while
// every check on the OWNER addresses still passes — and a value that travels
// through a row is a value that can be wrong. The derivation is deterministic
// and is the same one the cluster performs, so there is nothing to disagree
// about.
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
