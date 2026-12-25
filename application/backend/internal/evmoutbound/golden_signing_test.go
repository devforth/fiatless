package evmoutbound

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
)

// Pinned bytes: a library bump that changes one byte a node receives, the hash the ledger keys on, or the identity stored
// beside them fails here.
func TestTheSignedBytesStayTheGoldenVectors(t *testing.T) {
	signer := testWallet(t, strings.Repeat("1", 64))
	amount, _ := new(big.Int).SetString("123456789012345678901234", 10)
	legacy := func(gwei int64) *LegacyFee { return &LegacyFee{GasPrice: big.NewInt(gwei * 1_000_000_000)} }
	dynamic := &EIP1559Fee{MaxPriorityFeePerGas: big.NewInt(1_000_000), MaxFeePerGas: big.NewInt(50_000_000)}
	for _, golden := range []struct {
		name       string
		request    Request
		self       bool
		wire, hash string
		identity   string
	}{
		{
			name: "legacy native on chain 1",
			request: Request{ChainID: big.NewInt(1), Nonce: 7, Destination: testDestination,
				AmountAtomic: amount, GasLimit: 21_000, LegacyFee: legacy(20)},
			wire: "f86e078504a817c8008252089452908400098527886e0f7030069857d2e4169ee78a1a249b1f10a06c96aff28025a0e60d4ddfc2fa2aae9858168c523454341ea9cf297dd6fe08dd782adc7a3a50d6a05866d512e8219db6f8cdda765bcb8cc03a4cb9bca6bb2d8afde7b98c9e90ae5e", hash: "0xa6b69d812964b0741facfaddaff2c65003030477061ccc8c5126fb2f3537d4e6",
			identity: `{"nonce":7,"from_address":"0x19e7e376e7c213b7e7e7e46cc70a5dd086daff2a","to":"0x52908400098527886e0f7030069857d2e4169ee7","chain_id":"1","fee_mode":"legacy","asset_contract":"","amount_atomic":"123456789012345678901234","gas_limit":21000,"gas_price":"20000000000"}`,
		},
		{
			name: "legacy ERC-20 on chain 56",
			request: Request{ChainID: big.NewInt(56), Destination: testDestination, AmountAtomic: amount,
				GasLimit: 65_000, AssetContract: new(testContract), LegacyFee: legacy(3)},
			wire: "f8a98084b2d05e0082fde894a0b86991c6218b36c1d19d4a2e9eb0ce3606eb4880b844a9059cbb00000000000000000000000052908400098527886e0f7030069857d2e4169ee7000000000000000000000000000000000000000000001a249b1f10a06c96aff28193a071b01e52bc260b03493bb3f9fcdfe3f43c408c640c5e483b176af549e04f1570a0230dc35d97336a14c52e29d2e3da40e9d18e1da9087550aa552a675da69a250a", hash: "0x4c8aef1a5c2029c1ade97be53ec0941f7e000c9064651e453fb945b5c9903d86",
			identity: `{"nonce":0,"from_address":"0x19e7e376e7c213b7e7e7e46cc70a5dd086daff2a","to":"0x52908400098527886e0f7030069857d2e4169ee7","chain_id":"56","fee_mode":"legacy","asset_contract":"0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48","amount_atomic":"123456789012345678901234","gas_limit":65000,"gas_price":"3000000000"}`,
		},
		{
			name: "EIP-1559 native on chain 8453",
			request: Request{ChainID: big.NewInt(8453), Nonce: 42, Destination: testDestination,
				AmountAtomic: amount, GasLimit: 30_000, EIP1559Fee: dynamic},
			wire: "02f8758221052a830f42408402faf0808275309452908400098527886e0f7030069857d2e4169ee78a1a249b1f10a06c96aff280c001a0056fd6f9ca8a2f96f5b1caf3162d1641e64ecdc945f098dabcb1bc976e49ec50a00c948491a0e505f550e61c3d252095d219b012586317a5f3cb1805aab6fbffac", hash: "0x64d333f419cf40ed62703b5effb7317cd0b5179427132fbcaf41adde93945f03",
			identity: `{"nonce":42,"from_address":"0x19e7e376e7c213b7e7e7e46cc70a5dd086daff2a","to":"0x52908400098527886e0f7030069857d2e4169ee7","chain_id":"8453","fee_mode":"eip1559","asset_contract":"","amount_atomic":"123456789012345678901234","gas_limit":30000,"max_priority_fee_per_gas":"1000000","max_fee_per_gas":"50000000"}`,
		},
		{
			name: "EIP-1559 ERC-20 on chain 11155111",
			request: Request{ChainID: big.NewInt(11155111), Nonce: 300, Destination: testDestination,
				AmountAtomic: amount, GasLimit: 90_000, AssetContract: new(testContract), EIP1559Fee: dynamic},
			wire: "02f8b483aa36a782012c830f42408402faf08083015f9094a0b86991c6218b36c1d19d4a2e9eb0ce3606eb4880b844a9059cbb00000000000000000000000052908400098527886e0f7030069857d2e4169ee7000000000000000000000000000000000000000000001a249b1f10a06c96aff2c001a0fef9ce63a23ac392a0ec8ef7188c0d2827e8418ae4b2bbc16581f9a4e31224aca02b6442871aab06cb403fdc3ff1fb078b6263d24ed930d5a09774558ceeca7c10", hash: "0x016f93f66ac5c0c6f234ff74990fb1330344bfd0de9c8d325d63a64eefdf4681",
			identity: `{"nonce":300,"from_address":"0x19e7e376e7c213b7e7e7e46cc70a5dd086daff2a","to":"0x52908400098527886e0f7030069857d2e4169ee7","chain_id":"11155111","fee_mode":"eip1559","asset_contract":"0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48","amount_atomic":"123456789012345678901234","gas_limit":90000,"max_priority_fee_per_gas":"1000000","max_fee_per_gas":"50000000"}`,
		},
		{
			name: "EIP-1559 self transfer on chain 1", self: true,
			request: Request{ChainID: big.NewInt(1), Nonce: 8, GasLimit: 21_000, EIP1559Fee: dynamic},
			wire:    "02f8690108830f42408402faf0808252089419e7e376e7c213b7e7e7e46cc70a5dd086daff2a8080c001a04af387d3e50ee9a3c3622fcbfd5bc47d1e2ba84955eff85594a324f9cbe5decfa024e4ba3e9a78d9ea0f799f6915e7097d42b82c0b03bb906b7d0c9e4942e20d41", hash: "0x92a3e6f5773868e6c2718f0cef6e5cda2f629f846d4bdc29fb25b72fe24317b4",
			identity: `{"nonce":8,"from_address":"0x19e7e376e7c213b7e7e7e46cc70a5dd086daff2a","to":"0x19e7e376e7c213b7e7e7e46cc70a5dd086daff2a","chain_id":"1","fee_mode":"eip1559","asset_contract":"","amount_atomic":"0","gas_limit":21000,"max_priority_fee_per_gas":"1000000","max_fee_per_gas":"50000000"}`,
		},
	} {
		t.Run(golden.name, func(t *testing.T) {
			build := BuildSignedTransaction
			if golden.self {
				build = BuildSelfTransfer
			}
			signed, err := build(signer, golden.request)
			if err != nil {
				t.Fatalf("sign: %v", err)
			}
			// The caller's copy: changing it changes no byte the transaction keeps.
			signed.WireBytes()[0] ^= 0xff
			if signed.SHA256() != sha256.Sum256(signed.WireBytes()) {
				t.Fatalf("the digest %x is not the signed bytes' own", signed.SHA256())
			}
			identity, err := json.Marshal(signed.ProtocolIdentity())
			if err != nil || string(identity) != golden.identity {
				t.Fatalf("the stored identity changed (%v):\n%s\nwant\n%s", err, identity, golden.identity)
			}
			if wire := hex.EncodeToString(signed.WireBytes()); wire != golden.wire || signed.TxHash() != golden.hash {
				t.Fatalf("the signed transaction changed:\nwire %s\nhash %s\nwant wire %s\nwant hash %s",
					wire, signed.TxHash(), golden.wire, golden.hash)
			}
		})
	}
}
