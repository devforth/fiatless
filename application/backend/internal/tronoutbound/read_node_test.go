package tronoutbound

import (
	"encoding/hex"
	"strings"
	"testing"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
)

const readNodeTestAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

// Encoding all 21 bytes queries a different, empty address: the read returns zero and the item is silently skipped.
func TestBalanceOfCalldataDropsTheTronPrefix(t *testing.T) {
	t.Parallel()
	address, err := tronaddress.NewTronAddressFromBase58(readNodeTestAddress)
	if err != nil {
		t.Fatalf("decode the test address: %v", err)
	}
	raw := address.Bytes()
	if len(raw) != 21 || raw[0] != 0x41 {
		t.Fatalf("the test address is not 21 bytes prefixed 0x41: %x", raw)
	}

	data, err := balanceOfCalldata(address)
	if err != nil {
		t.Fatalf("encode balanceOf: %v", err)
	}
	if len(data) != 36 {
		t.Fatalf("calldata is %d bytes, want 36", len(data))
	}
	if got := hex.EncodeToString(data[:4]); got != "70a08231" {
		t.Fatalf("selector = %s, want 70a08231", got)
	}
	// 12 zero bytes of padding, then the trailing 20 bytes of the address.
	for index, b := range data[4:16] {
		if b != 0 {
			t.Fatalf("calldata byte %d in the pad is %#x, want 0", index+4, b)
		}
	}
	if got := hex.EncodeToString(data[16:]); got != hex.EncodeToString(raw[1:]) {
		t.Fatalf("address word = %s, want %s", got, hex.EncodeToString(raw[1:]))
	}
	if data[16] == 0x41 && hex.EncodeToString(data[16:]) != hex.EncodeToString(raw[1:]) {
		t.Fatal("the Tron address prefix leaked into the ABI word")
	}
}

func TestBalanceOfCalldataRefusesAMalformedAddress(t *testing.T) {
	t.Parallel()
	// Padding an empty address would query the zero address and silently read zero.
	_, err := balanceOfCalldata(&tronaddress.TronAddress{})
	if err == nil ||
		!strings.Contains(err.Error(), "want 21 bytes prefixed 0x41") {
		t.Fatalf("a zero-value address gave %v, want the address-shape refusal", err)
	}
}

// A corrupted string decodes cleanly, so only the round trip catches it.
func TestAddressDecodeRoundTripsBecauseBase58HasNoChecksumCheck(t *testing.T) {
	t.Parallel()
	decoded, err := decodeReadAddress(readNodeTestAddress)
	if err != nil {
		t.Fatalf("decode a valid address: %v", err)
	}
	if decoded.String() != readNodeTestAddress {
		t.Fatalf("round trip = %q, want %q", decoded.String(), readNodeTestAddress)
	}

	for name, address := range map[string]string{
		"empty":             "",
		"EVM":               "0xab5801a7d398351b8be11c439e05c5b3259aec9b",
		"wrong length":      "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6",
		"wrong prefix":      "AR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		"base58 exclusions": "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjL0Ol",
		"lowercased":        "tr7nhqjekqxgtci8q8zy4pl8otszgjlj6t",
	} {
		_, err := decodeReadAddress(address)
		if err == nil || !strings.Contains(err.Error(), "is not a canonical Tron address") {
			t.Fatalf("%s address (%q): err = %v, want the canonical-shape refusal",
				name, address, err)
		}
	}
}

// A reverted constant call still fills ConstantResult; parsing it would yield a plausible balance.
func TestConstantCallOutcomeRefusesAFailedCall(t *testing.T) {
	t.Parallel()
	if err := constantCallOutcome(&api.TransactionExtention{}); err == nil {
		t.Fatal("a call with no result status was accepted")
	}
	failed := &api.TransactionExtention{
		Result:         &api.Return{Result: false, Message: []byte("REVERT")},
		ConstantResult: [][]byte{make([]byte, 32)},
	}
	if err := constantCallOutcome(failed); err == nil {
		t.Fatal("a reverted call was accepted")
	}
	ok := &api.TransactionExtention{Result: &api.Return{Result: true}}
	if err := constantCallOutcome(ok); err != nil {
		t.Fatalf("a successful call was refused: %v", err)
	}
}

// Either signal alone is a failed call; a successful one carries neither.
func TestConstantCallOutcomeReadsJavaTronsRevertSignals(t *testing.T) {
	t.Parallel()
	for name, extension := range map[string]*api.TransactionExtention{
		"message only": {Result: &api.Return{Result: true, Message: []byte("REVERT opcode executed")}},
		"FAILED ret only": {
			Result: &api.Return{Result: true},
			Transaction: &core.Transaction{
				Ret: []*core.Transaction_Result{{Ret: core.Transaction_Result_FAILED}},
			},
		},
	} {
		if err := constantCallOutcome(extension); err == nil ||
			!strings.Contains(err.Error(), "Tron constant call failed") {
			t.Errorf("%s: a reverted call returned %v, want it refused as a failed call", name, err)
		}
	}
	succeeded := &api.TransactionExtention{
		Result:      &api.Return{Result: true, Code: api.Return_SUCCESS},
		Transaction: &core.Transaction{Ret: []*core.Transaction_Result{{}}},
	}
	if err := constantCallOutcome(succeeded); err != nil {
		t.Fatalf("a successful call was refused: %v", err)
	}
}
