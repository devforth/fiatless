package xrploutbound

import "testing"

// Pinned bytes: a library bump that changes one byte a node receives, or the hash the ledger keys on, fails here.
func TestTheSignedBytesStayTheGoldenVectors(t *testing.T) {
	signer := deterministicSigner(t, 3)
	destination := deterministicSigner(t, 5).Address()
	tag := uint32(4_000_000_001)
	for _, golden := range []struct {
		name       string
		execution  Execution
		blob, hash string
	}{
		{
			name:      "XRP with a destination tag",
			execution: Execution{AmountDrops: 1_500_000, DestinationTag: &tag},
			blob:      "120000240000002A2EEE6B2801201B055D4A8061400000000016E36068400000000000000C73210253DEE90BDFF9EED793C398F679C13325A5E1AE7B5DB2B6D0A2F8CB05C9AD2D497447304502210094C89348A43361FA7ED8F1FE9D72D078C6BF453084B8C94CD1D2727E9DFA416702204ACAC8EE3CED2E4DD74263A2C5D19167B65A66C18C0290F59F6702EFCE3CCB4D811456C4FAC31E749E647639881A7EA1A04738F4489483146E37EDB9D4604DE341911B83624B9DEF476BB70F", hash: "53DC19BB1D2246B5B884058014DD70E1A53C939C5602C45404A1C05C2C877042",
		},
	} {
		t.Run(golden.name, func(t *testing.T) {
			execution := golden.execution
			execution.SourceAddress, execution.DestinationAddress = signer.Address(), destination
			blob, hash, err := signer.Sign(withdrawalPayment(execution, 12, 42, 90_000_000))
			if err != nil {
				t.Fatalf("sign: %v", err)
			}
			if blob != golden.blob || hash != golden.hash {
				t.Fatalf("the signed payment changed:\nblob %s\nhash %s\nwant blob %s\nwant hash %s",
					blob, hash, golden.blob, golden.hash)
			}
		})
	}
}
