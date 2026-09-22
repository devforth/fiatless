package evmsweep

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"

	"fiatless/internal/models"
)

const solanaLamportsFeeMode = models.EVMSweepFeeMode("solana_lamports")

const solanaSweepFeePolicy = "normal"

// Treasury (fee payer) and deposit wallet (authority); BuildSignedSweep asserts the same count.
const solanaConsolidationSignatures = int64(2)

const solanaMaxLamportsPerSignature = int64(1_000_000)

// Bump when the ceiling derivation changes; its inputs are already in the digest.
const solanaFeePolicyVersion = "solana-sweep-fee-v1"

func SolanaFeePolicyDigest(lamportsPerSignature int64) string {
	sum := sha256.Sum256([]byte(solanaFeePolicyDigestInput(
		lamportsPerSignature, solanaConsolidationSignatures,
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
func solanaMaximumFeeLamports(requirement SolanaFeeRequirement) (int64, error) {
	if requirement.LamportsPerSignature <= 0 ||
		requirement.LamportsPerSignature > solanaMaxLamportsPerSignature {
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
	if requirement.LamportsPerSignature > math.MaxInt64/solanaConsolidationSignatures {
		return 0, errors.New("Solana fee ceiling overflows int64")
	}
	total := requirement.LamportsPerSignature * solanaConsolidationSignatures
	if total > math.MaxInt64-requirement.AccountRentLamports {
		return 0, errors.New("Solana fee ceiling overflows int64")
	}
	total += requirement.AccountRentLamports
	if total <= 0 {
		return 0, errors.New("Solana fee ceiling computed as zero")
	}
	return total, nil
}
