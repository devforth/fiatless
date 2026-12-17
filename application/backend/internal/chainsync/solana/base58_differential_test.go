package solana

import (
	"encoding/hex"
	"math/rand/v2"
	"strings"
	"testing"

	solanaaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/solana/address"
	"github.com/devforth/fiatless/application/backend/internal/chainhash"

	btcbase58 "github.com/btcsuite/btcd/address/v2/base58"
	solanago "github.com/gagliardetto/solana-go"
)

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// btcd's spelling of a key, which the decoder used before solana-go's: both must accept and print the same.
func btcdAddress(value string) (string, bool) {
	parsed, err := solanaaddress.NewSolanaAddressFromBase58(strings.TrimSpace(value))
	if err != nil || strings.TrimSpace(value) == "" {
		return "", false
	}
	return parsed.String(), true
}

func randomBytes(random *rand.Rand, length int) []byte {
	value := make([]byte, length)
	zeros := 0
	if random.IntN(4) == 0 {
		zeros = random.IntN(length + 1)
	}
	for index := zeros; index < length; index++ {
		value[index] = byte(random.UintN(256))
	}
	return value
}

func randomText(random *rand.Rand) string {
	var b strings.Builder
	for range random.IntN(5) {
		b.WriteByte('1')
	}
	for range 1 + random.IntN(48) {
		if random.IntN(40) == 0 {
			b.WriteByte("0OIl+/ \x80"[random.IntN(8)])
			continue
		}
		b.WriteByte(base58Alphabet[random.IntN(len(base58Alphabet))])
	}
	return b.String()
}

// Settlement joins on the address and hash ingestion wrote, so the faster base58 must spell every one as btcd does.
func TestTheDecodersBase58AgreesWithBtcdOnEveryInput(t *testing.T) {
	random := rand.New(rand.NewPCG(24, 7))
	for range 200_000 {
		key := btcbase58.Encode(randomBytes(random, 32))
		want, _ := btcdAddress(key)
		got, err := NormalizeAddress(key)
		if err != nil || got != want || got != key {
			t.Fatalf("key %q: got %q, %v; btcd %q", key, got, err, want)
		}
	}
	for range 200_000 {
		text := randomText(random)
		want, accepted := btcdAddress(text)
		got, err := NormalizeAddress(text)
		if (err == nil) != accepted || got != want {
			t.Fatalf("text %q: got %q, %v; btcd %q, accepted %v", text, got, err, want, accepted)
		}
	}
	// The source spells block hashes with solana-go and the outbound lanes signatures, ingestion with internal/chainhash.
	for range 100_000 {
		var hash solanago.Hash
		var signature solanago.Signature
		copy(hash[:], randomBytes(random, len(hash)))
		copy(signature[:], randomBytes(random, len(signature)))
		if !allZero(hash[:]) {
			got, err := normalizeHash("block hash", hex.EncodeToString(hash[:]), chainhash.Block)
			if again, againErr := normalizeHash("block hash", hash.String(), chainhash.Block); err != nil ||
				againErr != nil || got != hash.String() || again != got {
				t.Fatalf("block hash %x: solana-go %q, ingestion %q (%v) and %q (%v)", hash[:], hash, got, err, again,
					againErr)
			}
		}
		if !allZero(signature[:]) {
			got, err := NormalizeSignature(hex.EncodeToString(signature[:]))
			if again, againErr := NormalizeSignature(signature.String()); err != nil || againErr != nil ||
				got != signature.String() || again != got {
				t.Fatalf("signature %x: solana-go %q, ingestion %q (%v) and %q (%v)", signature[:], signature, got, err,
					again, againErr)
			}
		}
	}
}
