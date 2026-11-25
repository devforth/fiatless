package tronoutbound

import (
	"encoding/hex"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

// Pinned bytes: a library bump that changes one byte a node receives, or the id the ledger keys on, fails here.
func TestTheSignedBytesStayTheGoldenVectors(t *testing.T) {
	key, err := crypto.HexToECDSA(strings.Repeat("2", 64))
	if err != nil {
		t.Fatal(err)
	}
	signer, err := NewKeySigner(key)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 7, 26, 4, 0, 0, 0, time.UTC)
	refBlock := make([]byte, 32)
	for index := range refBlock {
		refBlock[index] = byte(index)
	}
	contract := testAddress(t, 0xaa)
	for _, golden := range []struct {
		name       string
		contract   *string
		feeLimit   int64
		amount     int64
		wire, hash string
	}{
		{name: "native TRX", amount: 2_500_000, wire: "0a86010a020405220808090a0b0c0d0e0f40e0a8d5e4f9335a68080112640a2d747970652e676f6f676c65617069732e636f6d2f70726f746f636f6c2e5472616e73666572436f6e747261637412330a15411563915e194d8cfba1943570603f7606a3115508121541000000000000000000000000000000000000002218a0cb98017080d4d1e4f9331241aab90458e3af57575aeda475158531c57d817fe2b566cef535394b8c5e3772ad6d291659d0ad454764b285a2c0b7955ee6168b0c6fc4da1b21c8457b9f95bf9301", hash: "af390daf69f6626b747b8e823c0db72d5f6034abcb4524ef8e139d7efc6d6483"},
		{name: "TRC-20", contract: &contract, feeLimit: 15_000_000, amount: 1_000_000, wire: "0ad3010a020405220808090a0b0c0d0e0f40e0a8d5e4f9335aae01081f12a9010a31747970652e676f6f676c65617069732e636f6d2f70726f746f636f6c2e54726967676572536d617274436f6e747261637412740a15411563915e194d8cfba1943570603f7606a311550812154100000000000000000000000000000000000000aa2244a9059cbb000000000000000000000000000000000000000000000000000000000000002200000000000000000000000000000000000000000000000000000000000f42407080d4d1e4f9339001c0c39307124167af98e89797b1f5313a084186a4d75eb685393f8a34ad61a98568cf818f80cf674749ea7b0dc91f70c6b59739a150f6315ad73e8e5a7cd50ca655afaa375b8600", hash: "f860df2f0e62d41b1cbcaba397af8a1fb79535ce3caa9634ef74c3833c3cdd78"},
	} {
		t.Run(golden.name, func(t *testing.T) {
			signed, err := BuildSignedTransaction(signer, Request{
				RefBlockNumber: 0x0102030405, RefBlockID: refBlock,
				Timestamp: now, Expiration: now.Add(time.Minute), FeeLimitSun: golden.feeLimit,
				From: signer.Address(), To: testAddress(t, 0x22),
				Contract: golden.contract, AmountSun: big.NewInt(golden.amount),
			})
			if err != nil {
				t.Fatalf("sign: %v", err)
			}
			if wire := hex.EncodeToString(signed.WireBytes()); wire != golden.wire || signed.TxHash() != golden.hash {
				t.Fatalf("the signed transaction changed:\nwire %s\nhash %s\nwant wire %s\nwant hash %s",
					wire, signed.TxHash(), golden.wire, golden.hash)
			}
		})
	}
}
