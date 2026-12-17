package chainhash

import (
	"encoding/hex"
	"regexp"
	"strings"
	"testing"
)

const (
	bareHex  = "6d2492f0d62747510c6791168bd7be780735bb589bd6c3653c6a35878fa199f4"
	upperHex = "6D2492F0D62747510C6791168BD7BE780735BB589BD6C3653C6A35878FA199F4"
	sigHex   = bareHex + bareHex // 64 bytes, a Solana signature
)

func TestEachProtocolStoresItsOwnNativeSpelling(t *testing.T) {
	for _, test := range []struct {
		protocol Protocol
		want     string
	}{
		{EVM, "0x" + bareHex},
		{Tron, bareHex},
		{Bitcoin, bareHex},
		{XRPL, upperHex},
	} {
		t.Run(string(test.protocol), func(t *testing.T) {
			for _, input := range []string{bareHex, upperHex, "0x" + bareHex, "0X" + upperHex, " " + bareHex + " "} {
				got, err := Transaction(test.protocol, input)
				if err != nil {
					t.Fatalf("Transaction(%s, %q): %v", test.protocol, input, err)
				}
				if got != test.want {
					t.Fatalf("Transaction(%s, %q) = %q, want %q", test.protocol, input, got, test.want)
				}
			}
			if !ValidTransaction(test.protocol, test.want) {
				t.Fatalf("%s: its own output is not valid", test.protocol)
			}
		})
	}
}

func TestSolanaStoresBase58BecauseASignatureIsNotHex(t *testing.T) {
	raw, err := hex.DecodeString(sigHex)
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	want := base58Encode(t, raw)

	for _, input := range []string{sigHex, "0x" + sigHex, want} {
		got, err := Transaction(Solana, input)
		if err != nil {
			t.Fatalf("Transaction(solana, %q): %v", input, err)
		}
		if got != want {
			t.Fatalf("Transaction(solana, %q) = %q, want %q", input, got, want)
		}
	}
	if strings.HasPrefix(want, "0x") {
		t.Fatal("a base58 signature must not carry an 0x prefix")
	}
	block, err := Block(Solana, bareHex)
	if err != nil {
		t.Fatalf("Block(solana): %v", err)
	}
	if ValidTransaction(Solana, block) {
		t.Fatal("a 32-byte blockhash must not pass as a 64-byte signature")
	}
}

func TestOneSpellingPerProtocol(t *testing.T) {
	for _, protocol := range Protocols {
		canonical, err := Transaction(protocol, bareHex)
		if protocol == Solana {
			canonical, err = Transaction(protocol, sigHex)
		}
		if err != nil {
			t.Fatalf("%s: %v", protocol, err)
		}
		alternatives := []string{bareHex, upperHex, "0x" + bareHex, "0X" + bareHex, sigHex, "0x" + sigHex}
		for _, alternative := range alternatives {
			if alternative == canonical {
				continue
			}
			if ValidTransaction(protocol, alternative) {
				t.Fatalf("%s accepts %q as well as %q; one transaction has two identities",
					protocol, alternative, canonical)
			}
		}
	}
}

func TestPatternAndWriterAgree(t *testing.T) {
	for _, protocol := range Protocols {
		txPattern, ok := TransactionPattern(protocol)
		if !ok {
			t.Fatalf("%s: no transaction pattern", protocol)
		}
		blockPattern, ok := BlockPattern(protocol)
		if !ok {
			t.Fatalf("%s: no block pattern", protocol)
		}
		txRE := regexp.MustCompile(txPattern)
		blockRE := regexp.MustCompile(blockPattern)

		input := bareHex
		if protocol == Solana {
			input = sigHex
		}
		tx, err := Transaction(protocol, input)
		if err != nil {
			t.Fatalf("%s: %v", protocol, err)
		}
		if !txRE.MatchString(tx) {
			t.Fatalf("%s: CHECK %q rejects what the writer emits (%q)", protocol, txPattern, tx)
		}
		block, err := Block(protocol, bareHex)
		if err != nil {
			t.Fatalf("%s: %v", protocol, err)
		}
		if !blockRE.MatchString(block) {
			t.Fatalf("%s: block CHECK %q rejects what the writer emits (%q)", protocol, blockPattern, block)
		}
		for _, other := range Protocols {
			if other == protocol {
				continue
			}
			otherInput := bareHex
			if other == Solana {
				otherInput = sigHex
			}
			otherTx, err := Transaction(other, otherInput)
			if err != nil {
				t.Fatalf("%s: %v", other, err)
			}
			if otherTx != tx && txRE.MatchString(otherTx) {
				t.Fatalf("%s CHECK %q also admits %s's spelling %q",
					protocol, txPattern, other, otherTx)
			}
		}
	}
}

func TestAProtocolWithNoRuleIsRefused(t *testing.T) {
	for _, protocol := range []Protocol{"", "dogecoin", "EVM", "Tron", "eip155"} {
		if _, err := Transaction(protocol, bareHex); err == nil {
			t.Fatalf("Transaction(%q) was accepted", protocol)
		}
		if _, err := Block(protocol, bareHex); err == nil {
			t.Fatalf("Block(%q) was accepted", protocol)
		}
		if ValidTransaction(protocol, bareHex) {
			t.Fatalf("ValidTransaction(%q) was true", protocol)
		}
	}
}

func TestGarbageIsRefusedRatherThanStored(t *testing.T) {
	for _, protocol := range Protocols {
		notHex, zero := "value is not 32-byte hex", "is all zero"
		if protocol == Solana {
			// A signature's hex is 128 digits, which no input here has, and '0' is outside base58.
			notHex = "value is neither 64-byte hex nor base58"
			zero = notHex
		}
		for input, refusal := range map[string]string{
			"": "empty transaction hash", "   ": "empty transaction hash", "0x": notHex, bareHex[:63]: notHex,
			bareHex + "a": notHex, "0x" + bareHex[:63]: notHex, "zz" + bareHex[2:]: notHex,
			strings.Repeat("0", 64): zero, "0x" + strings.Repeat("0", 64): zero,
		} {
			if _, err := Transaction(protocol, input); err == nil || !strings.Contains(err.Error(), refusal) {
				t.Fatalf("Transaction(%s, %q) answered %v, want %q", protocol, input, err, refusal)
			}
		}
	}
}

func TestTheZeroHashIsNeverStored(t *testing.T) {
	zeros := strings.Repeat("0", 64)
	for _, protocol := range Protocols {
		if _, err := Block(protocol, zeros); err == nil || !strings.HasSuffix(err.Error(), "is all zero") {
			t.Fatalf("Block(%s, zero) answered %v, want the all-zero refusal", protocol, err)
		}
	}
	if _, err := Transaction(Solana, strings.Repeat("0", 128)); err == nil ||
		!strings.HasSuffix(err.Error(), "is all zero") {
		t.Fatalf("Transaction(solana, zero signature) answered %v, want the all-zero refusal", err)
	}
}

func base58Encode(t *testing.T, raw []byte) string {
	t.Helper()
	encoded, err := Transaction(Solana, hex.EncodeToString(raw))
	if err != nil {
		t.Fatalf("encode fixture: %v", err)
	}
	return encoded
}

func TestGenesisHasAZeroParentAndBlockStillRefusesOne(t *testing.T) {
	zeros := strings.Repeat("0", 64)
	for _, protocol := range Protocols {
		parent, err := ParentBlock(protocol, zeros)
		if err != nil {
			t.Fatalf("ParentBlock(%s, zero): %v", protocol, err)
		}
		if parent == "" {
			t.Fatalf("ParentBlock(%s, zero) returned empty", protocol)
		}
		if protocol != Solana && !strings.Contains(strings.ToLower(parent), "0000") {
			t.Fatalf("ParentBlock(%s, zero) = %q", protocol, parent)
		}
		if _, err := Block(protocol, zeros); err == nil {
			t.Fatalf("Block(%s, zero) was accepted; a node's \"no such block\" would be stored", protocol)
		}
		real, err := ParentBlock(protocol, bareHex)
		if err != nil {
			t.Fatalf("ParentBlock(%s): %v", protocol, err)
		}
		want, err := Block(protocol, bareHex)
		if err != nil {
			t.Fatalf("Block(%s): %v", protocol, err)
		}
		if real != want {
			t.Fatalf("%s: parent %q and block %q disagree on one hash", protocol, real, want)
		}
	}
}
