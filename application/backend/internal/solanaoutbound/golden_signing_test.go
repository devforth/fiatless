package solanaoutbound

import (
	"encoding/hex"
	"testing"
)

// Pinned bytes: a library bump that changes one byte a node receives, or the signature the ledger keys on, fails here.
func TestTheSignedBytesStayTheGoldenVectors(t *testing.T) {
	signer := deterministicSigner(t, 7)
	destination := deterministicSigner(t, 9).Address()
	mint := deterministicSigner(t, 13).Address()
	tokenAccountOf := func(owner string) string {
		account, err := AssociatedTokenAccount(owner, mint)
		if err != nil {
			t.Fatal(err)
		}
		return account
	}
	token := TransferPlan{
		From: signer.Address(), To: destination, Amount: 2_000_000, Blockhash: aBlockhash(t),
		Mint: mint, Decimals: 6,
		SourceTokenAccount: tokenAccountOf(signer.Address()), DestinationTokenAccount: tokenAccountOf(destination),
	}
	creating := token
	creating.CreateDestinationAccount = true
	for _, golden := range []struct {
		name            string
		plan            TransferPlan
		wire, signature string
	}{
		{name: "native SOL", plan: TransferPlan{
			From: signer.Address(), To: destination, Amount: 1_500_000, Blockhash: aBlockhash(t),
		}, wire: "AWKea9b42Y5SOZfAgZapF9cMf9Lq4QuauJOnWZpQQ+HP2P3oaCaRdanbYav6A64AHrIiIlBM+Yi6hwss0zRBZgYBAAED6kpsY+KcUgq+9VB7Ey7F+ZVHdq6+vnuSQh7qaRRG0iz9FyQ4WqDHW2T7eM1gL6HZkf3r92sTxY7XAurINen2GAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyABAgIAAQwCAAAAYOMWAAAAAAA=", signature: "2yMpZxAhfggmnqB8FhAVk6rgz5bmsUjAiC7mqDSNrqC1NYQfFE9boweUXtUAnGCbwBGPKfnZfDTwFges8j8d6dxR"},
		{name: "SPL to an existing account", plan: token, wire: "AbwNK+2Df0BGZW1Frg1f9nxnjPsCSH2XloVXpapzAdTEOUBkFZrJPrvOZ90tfS07yEZRd1KRCsKHFxbYutY+XgMBAAIF6kpsY+KcUgq+9VB7Ey7F+ZVHdq6+vnuSQh7qaRRG0ix1P+aqlYBCu+C4vYR0sooZwDsDEqp8rNz7GJFIjG7SULqfUvyDQ0du9q+e/h66DRMyYWBeYwnKWGh2fK3czAJsBt324ddloZPZy+FGzut5rBy0he1fWzeROoz1hX7/AKmRoooLdDgVk6TZRpV5IIkmr8itgsiDm3ZENZueuppLOgECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gAQMEAgQBAAoMgIQeAAAAAAAG", signature: "4m4oWJpvhKxUsXHq2QUZrwRddy76cNgTxdvrFBkeXWNgoGUX5TZUBhZTauikrAKfaKvFgQsb7yn6viZ16JBdLm86"},
		{name: "SPL creating the account", plan: creating, wire: "AeMu8btRr/MUs44vSZTPuDvkN12yEP2cpbUAOsiQyxvOhwKU4NUfgJBVJkjlcNw6Mga230oPn5Py+A2+d/0KowsBAAUI6kpsY+KcUgq+9VB7Ey7F+ZVHdq6+vnuSQh7qaRRG0ix1P+aqlYBCu+C4vYR0sooZwDsDEqp8rNz7GJFIjG7SULqfUvyDQ0du9q+e/h66DRMyYWBeYwnKWGh2fK3czAJsAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAG3fbh12Whk9nL4UbO63msHLSF7V9bN5E6jPWFfv8AqYyXJY9OJInxuz0QKRSODYMLWhOZ2v8QhASOe9jb6fhZkaKKC3Q4FZOk2UaVeSCJJq/IrYLIg5t2RDWbnrqaSzr9FyQ4WqDHW2T7eM1gL6HZkf3r92sTxY7XAurINen2GAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gAgUGAAEHBgMEAQEEBAIGAQAKDICEHgAAAAAABg==", signature: "5YShmfwwKnPdDauE5A51UT7ME1WHqLePmXhPFVLiqoLSVm1Qot5j2MXH8HkhP8BgLWDZngNwpG3gdShgP85yRt74"},
	} {
		t.Run(golden.name, func(t *testing.T) {
			wire, signature, err := signer.Sign(golden.plan)
			if err != nil {
				t.Fatalf("sign: %v", err)
			}
			if wire != golden.wire || signature != golden.signature {
				t.Fatalf("the signed transfer changed:\nwire %s\nsignature %s\nwant wire %s\nwant signature %s",
					wire, signature, golden.wire, golden.signature)
			}
		})
	}

	treasury, source := deterministicSigner(t, 21), deterministicSigner(t, 23)
	for _, golden := range []struct {
		name       string
		mint       string
		wire, hash string
	}{
		{name: "native consolidation", wire: "0259b06eccaa6536ae90386f54b84d0d91a44ade8b72c816532486db6c69b487e62601b32d337429281b94453cf4c7dd5ddd0204694d2b70078e8f9e22cfd10e0f70643e7b8e08e8af32e125dc1a6948be8fedb2fed7bf48dd29341935354964971c4011c332d1364d48a41bdcaa8ec707ef09ae168a75028e2196092a5b84640502000103d54207da194977dcf46adbfec2bc2e75b52d5a8a42184fedfdc00024f0e3e8da31debe55d37c722768b137131caa6087080b2e0b60b94bd785d14575cfa498bc00000000000000000000000000000000000000000000000000000000000000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f2001020201000c02000000c0c62d0000000000", hash: "0x59b06eccaa6536ae90386f54b84d0d91a44ade8b72c816532486db6c69b487e62601b32d337429281b94453cf4c7dd5ddd0204694d2b70078e8f9e22cfd10e0f"},
		{name: "SPL consolidation", mint: mint, wire: "029c0c6e878c4e03634f360bdc2fefcc8945773ad6b26191b3df306e5cc2f99a4dec554ef064af69b0e787202c4c15e3260a8627c3d4274117e1a8c4d0572b200ed828c66b7d189712e73e561965d680a2d955350ab3f0264c83b295931c6e8e53f287fc7b9b9e5839d890476432fed8f968a82f6d0434c4bdff17e767ea1e0e0d02010408d54207da194977dcf46adbfec2bc2e75b52d5a8a42184fedfdc00024f0e3e8da31debe55d37c722768b137131caa6087080b2e0b60b94bd785d14575cfa498bc686073b0c49259e2e6236fc33fb6876252fd6234de4ecfb3725a938582712d73cd93bc4b417acadd3b7fbc06522895a578e2623ffebfb610034bc0d4882d7c91000000000000000000000000000000000000000000000000000000000000000006ddf6e1d765a193d9cbe146ceeb79ac1cb485ed5f5b37913a8cf5857eff00a98c97258f4e2489f1bb3d1029148e0d830b5a1399daff1084048e7bd8dbe9f85991a28a0b74381593a4d9469579208926afc8ad82c8839b7644359b9eba9a4b3a0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f2002060600020007040501010504030702010a0cc0c62d000000000006", hash: "0x9c0c6e878c4e03634f360bdc2fefcc8945773ad6b26191b3df306e5cc2f99a4dec554ef064af69b0e787202c4c15e3260a8627c3d4274117e1a8c4d0572b200e"},
	} {
		t.Run(golden.name, func(t *testing.T) {
			signed, err := BuildSignedSweep(treasury, source, SweepPlan{
				Treasury: treasury.Address(), Source: source.Address(), Amount: 3_000_000,
				Blockhash: aBlockhash(t), LastValidBlockHeight: 300_000_000, Mint: golden.mint, Decimals: 6,
			})
			if err != nil {
				t.Fatalf("sign: %v", err)
			}
			if wire := hex.EncodeToString(signed.WireBytes()); wire != golden.wire || signed.TxHash() != golden.hash {
				t.Fatalf("the signed consolidation changed:\nwire %s\nhash %s\nwant wire %s\nwant hash %s",
					wire, signed.TxHash(), golden.wire, golden.hash)
			}
		})
	}
}
