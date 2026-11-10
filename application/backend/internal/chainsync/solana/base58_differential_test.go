package solana

import (
	"bytes"
	"math/rand/v2"
	"strings"
	"testing"

	solanaaddress "fiatless/pkg/blockchains/solana/address"

	btcbase58 "github.com/btcsuite/btcd/address/v2/base58"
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

// Settlement joins on the address ingestion wrote, so the faster base58 must spell every key as btcd did.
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
	for _, length := range []int{signatureBytes, blockhashBytes} {
		for range 100_000 {
			value := randomBytes(random, length)
			for _, text := range []string{btcbase58.Encode(value), randomText(random)} {
				old := btcbase58.Decode(text)
				oldAccepted := len(old) == length
				got, err := decodeHash(text, length)
				if (err == nil) != oldAccepted || (oldAccepted && !bytes.Equal(got, old)) {
					t.Fatalf("hash %q of %d bytes: got %x, %v; btcd %x", text, length, got, err, old)
				}
			}
		}
	}
}
