package sweeps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/solanaoutbound"
)

var (
	ErrSolanaPlanningNode = errors.New("Solana sweep planning node identity is invalid")
	ErrSolanaSPLPlanNode  = errors.New("Solana SPL sweep planning node identity is invalid")
	// A refusal, never a clamp.
	ErrSolanaSPLAmountRange = errors.New(
		"Solana SPL sweep amount does not fit the instruction's u64",
	)
)

// Treasury (fee payer) and deposit wallet (authority); BuildSignedSweep asserts the same count.
const SolanaConsolidationSignatures = int64(2)

const SolanaMaxLamportsPerSignature = int64(1_000_000)

// Bump when the ceiling derivation changes; its inputs are already in the digest.
const solanaFeePolicyVersion = "solana-sweep-fee-v1"

func SolanaFeePolicyDigest(lamportsPerSignature int64) string {
	sum := sha256.Sum256([]byte(solanaFeePolicyDigestInput(
		lamportsPerSignature, SolanaConsolidationSignatures,
	)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func solanaFeePolicyDigestInput(lamportsPerSignature, signatures int64) string {
	return fmt.Sprintf(
		"%s:lamports_per_signature=%d:signatures=%d"+
			":priority_fee=0:rent_paid_by_treasury=true",
		solanaFeePolicyVersion, lamportsPerSignature, signatures,
	)
}

type SolanaFeeRequirement struct {
	LamportsPerSignature int64
	// Kept apart from the fee: a reorged rent payment is compensated as rent.
	AccountRentLamports int64
}

// The treasury pays the fee, so the deposit gives up its whole balance; never subtract the fee from it.
func SolanaMaximumFeeLamports(requirement SolanaFeeRequirement) (int64, error) {
	if requirement.LamportsPerSignature <= 0 ||
		requirement.LamportsPerSignature > SolanaMaxLamportsPerSignature {
		return 0, fmt.Errorf(
			"Solana base fee of %d lamports per signature is not usable",
			requirement.LamportsPerSignature,
		)
	}
	if requirement.AccountRentLamports < 0 {
		return 0, fmt.Errorf(
			"Solana account rent cannot be negative, got %d",
			requirement.AccountRentLamports,
		)
	}
	if requirement.LamportsPerSignature > math.MaxInt64/SolanaConsolidationSignatures {
		return 0, errors.New("Solana fee ceiling overflows int64")
	}
	total := requirement.LamportsPerSignature * SolanaConsolidationSignatures
	if total > math.MaxInt64-requirement.AccountRentLamports {
		return 0, errors.New("Solana fee ceiling overflows int64")
	}
	total += requirement.AccountRentLamports
	if total <= 0 {
		return 0, errors.New("Solana fee ceiling computed as zero")
	}
	return total, nil
}

type SolanaPricingRPC interface {
	ReferenceNode
	// The rent the treasury's token account for mint still needs: zero once it exists.
	TokenAccountRentLamports(ctx context.Context, treasury, mint string) (int64, error)
}

// A native sweep: one co-signed transaction whose fee the treasury pays, so amount = ceiling - retain.
func PriceSolanaNative(
	ctx context.Context, node SolanaPricingRPC, network ReferenceNetwork, lamportsPerSignature int64,
	holding Holding, now Clock,
) (Plan, error) {
	return priceReferenceNative(holding, now, false, func(startedAt time.Time) (int64, error) {
		// Identity first: a node on the wrong cluster returns a well-formed quote for another chain.
		if err := identifyReference(ctx, network.BlockchainID, network.Reference, node, ErrSolanaPlanningNode); err != nil {
			return 0, err
		}
		if startedAt.IsZero() {
			return 0, errors.New("Solana fee quote requires a database timestamp")
		}
		// No account rent on the native path: the treasury system account exists.
		maximumFee, err := SolanaMaximumFeeLamports(SolanaFeeRequirement{LamportsPerSignature: lamportsPerSignature})
		if err != nil {
			return 0, fmt.Errorf("%w: %v", ErrSolanaPlanningNode, err)
		}
		// Anchored to the observation's canonical block, where the balance was projected, not the head.
		if holding.BlockHash == "" {
			return 0, fmt.Errorf("%w: observation carries no canonical block hash", ErrSolanaPlanningNode)
		}
		return maximumFee, nil
	})
}

// A token sweep, always one leg: the treasury pays fee and rent in the same transaction, so there is no top-up. The
// leg's To is the mint; the recipient token account is derived at signing, never stored.
func PriceSolanaSPL(
	ctx context.Context, node SolanaPricingRPC, network ReferenceNetwork, lamportsPerSignature int64,
	holding Holding, now Clock,
) (Plan, error) {
	verdict, amount := Amount(holding.Ceiling, holding.Minimum, holding.Retain, nil)
	if verdict != VerdictTransfer {
		return Plan{Verdict: verdict, Amount: amount, MaxFee: new(big.Int)}, nil
	}
	if err := identifyReference(ctx, network.BlockchainID, network.Reference, node, ErrSolanaSPLPlanNode); err != nil {
		return Plan{}, err
	}
	transferData, err := SolanaSPLTransferData(amount, holding.TokenDecimals)
	if err != nil {
		return Plan{}, err
	}
	startedAt, err := now()
	if err != nil {
		return Plan{}, err
	}
	// Asked of the node, and a node error stops the plan: a wrong rent either way misprices the hold.
	rent, err := node.TokenAccountRentLamports(ctx, holding.Treasury, holding.Token)
	if err != nil {
		return Plan{}, err
	}
	maximumFee, err := SolanaMaximumFeeLamports(SolanaFeeRequirement{
		LamportsPerSignature: lamportsPerSignature, AccountRentLamports: rent,
	})
	if err != nil {
		return Plan{}, fmt.Errorf("%w: %v", ErrSolanaSPLPlanNode, err)
	}
	maxFee := big.NewInt(maximumFee)
	return Plan{
		Verdict: verdict, Amount: amount, MaxFee: maxFee,
		Legs: []Leg{{
			Kind: LegTransfer, From: holding.Source, To: holding.Token, Value: new(big.Int), Data: transferData,
			MaxFee: maxFee,
		}},
		Quote: &Quote{StartedAt: startedAt, BlockHash: holding.BlockHash, BlockPosition: holding.BlockPosition},
	}, nil
}

// Encoded by the signing package, so the bytes priced are the bytes later signed.
func SolanaSPLTransferData(amount *big.Int, decimals int) ([]byte, error) {
	if amount == nil || amount.Sign() <= 0 {
		return nil, fmt.Errorf("%w: a Solana SPL sweep needs a positive amount",
			ErrSolanaSPLPlanNode)
	}
	// Checked before the conversion: Uint64 on a wider value truncates.
	if !amount.IsUint64() {
		return nil, ErrSolanaSPLAmountRange
	}
	if decimals < 0 || decimals > math.MaxUint8 {
		return nil, fmt.Errorf(
			"%w: a mint scale of %d is not a u8", ErrSolanaSPLPlanNode, decimals)
	}
	return solanaoutbound.SPLTransferCheckedData(amount.Uint64(), uint8(decimals))
}

// The treasury signs every consolidation as fee payer, and the cluster refuses one it would leave below its
// rent-exempt minimum: it is short while it cannot pay fee above that and above held, what every sweep and payout in
// flight holds. room is what those holds may total, for the reservation to check again under the lock; shortfall is
// what it lacks, and exactly one of the two is set.
func FeePayerRoom(lamports, rentExempt, held *big.Int, fee int64) (room, shortfall *big.Int) {
	need := new(big.Int).Add(rentExempt, held)
	need.Add(need, big.NewInt(fee))
	if lamports.Cmp(need) < 0 {
		return nil, need.Sub(need, lamports)
	}
	room = new(big.Int).Sub(lamports, big.NewInt(fee))
	return room.Sub(room, rentExempt), nil
}
