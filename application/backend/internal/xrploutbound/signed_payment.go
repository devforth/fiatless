package xrploutbound

import (
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	binarycodec "github.com/Peersyst/xrpl-go/binary-codec"
	"github.com/Peersyst/xrpl-go/keypairs"
)

var ErrSignedPaymentMismatch = errors.New("XRPL signed bytes are not the payment that was asked for")

// Decoded, never trusted: the bytes must be exactly the payment asked for, signed by its Account's own key.
func VerifySignedPayment(raw []byte, payment map[string]any) error {
	blob := strings.ToUpper(hex.EncodeToString(raw))
	signed, err := binarycodec.Decode(blob)
	if err != nil {
		return fmt.Errorf("%w: the bytes do not decode: %v", ErrSignedPaymentMismatch, err)
	}
	key, _ := signed["SigningPubKey"].(string)
	signature, _ := signed["TxnSignature"].(string)
	expected := maps.Clone(payment)
	expected["SigningPubKey"] = key
	whole := maps.Clone(expected)
	whole["TxnSignature"] = signature
	// Byte for byte: a field nobody asked for, a partial-payment flag say, is a difference too.
	if rebuilt, err := binarycodec.Encode(whole); err != nil || rebuilt != blob {
		return fmt.Errorf("%w: they differ in %s",
			ErrSignedPaymentMismatch, differingFields(signed, whole))
	}
	account, _ := payment["Account"].(string)
	if owner, err := keypairs.DeriveClassicAddress(key); err != nil || owner != account {
		return fmt.Errorf("%w: SigningPubKey is not the key of %s", ErrSignedPaymentMismatch, account)
	}
	message, err := binarycodec.EncodeForSigning(expected)
	if err != nil {
		return fmt.Errorf("%w: the payment does not encode for signing: %v", ErrSignedPaymentMismatch, err)
	}
	digest, err := hex.DecodeString(message)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSignedPaymentMismatch, err)
	}
	if valid, err := keypairs.Validate(string(digest), key, signature); err != nil || !valid {
		return fmt.Errorf("%w: TxnSignature does not verify under SigningPubKey", ErrSignedPaymentMismatch)
	}
	return nil
}

// Both sides are decoded, so the codec's normal forms compare equal and only real differences are named.
func differingFields(signed, expected map[string]any) string {
	want := map[string]any{}
	if rebuilt, err := binarycodec.Encode(expected); err == nil {
		if decoded, err := binarycodec.Decode(rebuilt); err == nil {
			want = decoded
		}
	}
	names := map[string]bool{}
	for name := range signed {
		names[name] = !reflect.DeepEqual(signed[name], want[name])
	}
	for name := range want {
		names[name] = !reflect.DeepEqual(signed[name], want[name])
	}
	var differing []string
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if names[name] {
			differing = append(differing, name)
		}
	}
	if len(differing) == 0 {
		return "their encoding"
	}
	return strings.Join(differing, ", ")
}
