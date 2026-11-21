package assets

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const (
	fixtureEVMChecksum = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	fixtureEVMLower    = "0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaed"
	fixtureTronZero    = "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"
	fixtureTronBurn    = "T9yD14Nj9j7xAB4dbGeiX9h8upfCg3PBbY"
	fixtureSolanaUSDC  = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	fixtureXRPLIssuer1 = "r9cZA1mLK5R5Am25ArfXFmqgNwjZgnfk59"
	fixtureXRPLIssuer2 = "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn"
)

func TestNewNative(t *testing.T) {
	asset := NewNative()
	assertAsset(t, asset, "native", StandardNative, `{"kind":"native"}`)

	first := asset.IdentityJSON()
	first[0] = '['
	if got := string(asset.IdentityJSON()); got != `{"kind":"native"}` {
		t.Fatalf("IdentityJSON leaked mutable storage: %s", got)
	}
}

func TestNewEVMERC20CanonicalFixtures(t *testing.T) {
	fixtures := []struct {
		name  string
		input string
		want  string
	}{
		{name: "EIP-55 checksum", input: fixtureEVMChecksum, want: fixtureEVMLower},
		{name: "lowercase", input: fixtureEVMLower, want: fixtureEVMLower},
		{name: "uppercase prefix", input: "0X5AAEB6053F3E94C9B9A09F33669435E7EF1BEAED", want: fixtureEVMLower},
		{name: "no prefix", input: "5AAEB6053F3E94C9B9A09F33669435E7EF1BEAED", want: fixtureEVMLower},
		{name: "zero", input: "0x0000000000000000000000000000000000000000", want: "0x0000000000000000000000000000000000000000"},
	}

	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			asset, err := NewEVMERC20(fixture.input)
			if err != nil {
				t.Fatalf("NewEVMERC20() error = %v", err)
			}
			assertAsset(
				t,
				asset,
				"evm:erc20:"+fixture.want,
				StandardEVMERC20,
				`{"contract_address":"`+fixture.want+`"}`,
			)
		})
	}
}

func TestNewEVMERC20RejectsInvalidAddresses(t *testing.T) {
	invalid := []string{
		"",
		" " + fixtureEVMLower,
		fixtureEVMLower + " ",
		"0x",
		"0x1234",
		"0x5aaeb6053f3e94c9b9a09f33669435e7ef1beae",
		"0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaedd",
		"0x5aaeb6053f3e94c9b9a09f33669435e7ef1beag",
		"5aaeb6053f3e94c9b9a09f33669435e7ef1beaed00",
	}

	for _, input := range invalid {
		t.Run(input, func(t *testing.T) {
			_, err := NewEVMERC20(input)
			if !errors.Is(err, ErrInvalidEVMContractAddress) {
				t.Fatalf("NewEVMERC20(%q) error = %v, want ErrInvalidEVMContractAddress", input, err)
			}
		})
	}
}

func TestEVMTextFormsConverge(t *testing.T) {
	inputs := []string{
		fixtureEVMChecksum,
		fixtureEVMLower,
		strings.TrimPrefix(fixtureEVMLower, "0x"),
		strings.ToUpper(strings.TrimPrefix(fixtureEVMLower, "0x")),
	}

	var want AssetKey
	for i, input := range inputs {
		asset, err := NewEVMERC20(input)
		if err != nil {
			t.Fatalf("NewEVMERC20(%q) error = %v", input, err)
		}
		if i == 0 {
			want = asset.Key()
			continue
		}
		if asset.Key() != want {
			t.Fatalf("equivalent EVM address %q produced %q, want %q", input, asset.Key(), want)
		}
	}
}

func TestNewTronTRC20CanonicalFixtures(t *testing.T) {
	for _, contract := range []string{fixtureTronZero, fixtureTronBurn} {
		t.Run(contract, func(t *testing.T) {
			asset, err := NewTronTRC20(contract)
			if err != nil {
				t.Fatalf("NewTronTRC20() error = %v", err)
			}
			assertAsset(
				t,
				asset,
				"tron:trc20:"+contract,
				StandardTronTRC20,
				`{"contract_address":"`+contract+`"}`,
			)
		})
	}
}

func TestNewTronTRC20RejectsInvalidAddressesWithoutCaseFolding(t *testing.T) {
	badChecksum := fixtureTronZero[:len(fixtureTronZero)-1] + "c"
	caseMutation := strings.ToLower(fixtureTronZero[:1]) + fixtureTronZero[1:]
	invalid := []string{
		"",
		" " + fixtureTronZero,
		fixtureTronZero + " ",
		"410000000000000000000000000000000000000000",
		"0x0000000000000000000000000000000000000000",
		badChecksum,
		caseMutation,
		fixtureTronZero[:len(fixtureTronZero)-1],
	}

	for _, input := range invalid {
		t.Run(input, func(t *testing.T) {
			_, err := NewTronTRC20(input)
			if !errors.Is(err, ErrInvalidTronContractAddress) {
				t.Fatalf("NewTronTRC20(%q) error = %v, want ErrInvalidTronContractAddress", input, err)
			}
		})
	}
}

func TestNewSolanaFungibleProgramsAndFixtures(t *testing.T) {
	const token2022Mint = "2b1kV6DkPAnxd5ixfnxCpjxmKwqjjaYmCZfHsFu24GXo"

	fixtures := []struct {
		name     string
		program  SolanaTokenProgram
		mint     string
		standard Standard
	}{
		{name: "original SPL USDC", program: SolanaOriginalTokenProgram, mint: fixtureSolanaUSDC, standard: StandardSolanaSPL},
		{name: "Token-2022 PYUSD", program: SolanaToken2022Program, mint: token2022Mint, standard: StandardSolanaToken2022},
	}

	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			asset, err := NewSolanaFungible(string(fixture.program), fixture.mint)
			if err != nil {
				t.Fatalf("NewSolanaFungible() error = %v", err)
			}
			assertAsset(
				t,
				asset,
				"solana:"+string(fixture.program)+":"+fixture.mint,
				fixture.standard,
				`{"token_program_id":"`+string(fixture.program)+`","mint":"`+fixture.mint+`"}`,
			)
		})
	}
}

func TestNewSolanaFungibleRejectsUnsupportedPrograms(t *testing.T) {
	invalid := []string{
		"",
		"11111111111111111111111111111111",
		strings.ToLower(string(SolanaOriginalTokenProgram)),
		string(SolanaOriginalTokenProgram) + "1",
		"TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnUEwKZeytTj",
	}

	for _, program := range invalid {
		t.Run(program, func(t *testing.T) {
			_, err := NewSolanaFungible(program, fixtureSolanaUSDC)
			if !errors.Is(err, ErrUnsupportedSolanaTokenProgram) {
				t.Fatalf("NewSolanaFungible(%q, mint) error = %v, want ErrUnsupportedSolanaTokenProgram", program, err)
			}
		})
	}
}

func TestNewSolanaFungibleRejectsInvalidMints(t *testing.T) {
	invalid := []string{
		"",
		" " + fixtureSolanaUSDC,
		fixtureSolanaUSDC + " ",
		"0PjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v",
		"1111",
		fixtureSolanaUSDC + "1",
	}

	for _, mint := range invalid {
		t.Run(mint, func(t *testing.T) {
			_, err := NewSolanaFungible(string(SolanaOriginalTokenProgram), mint)
			if !errors.Is(err, ErrInvalidSolanaMint) {
				t.Fatalf("NewSolanaFungible(program, %q) error = %v, want ErrInvalidSolanaMint", mint, err)
			}
		})
	}
}

func TestSolanaProgramIsPartOfIdentity(t *testing.T) {
	original, err := NewSolanaFungible(string(SolanaOriginalTokenProgram), fixtureSolanaUSDC)
	if err != nil {
		t.Fatal(err)
	}
	token2022, err := NewSolanaFungible(string(SolanaToken2022Program), fixtureSolanaUSDC)
	if err != nil {
		t.Fatal(err)
	}

	if original.Key() == token2022.Key() {
		t.Fatalf("same mint under distinct token programs collided at %q", original.Key())
	}
	if original.Standard() == token2022.Standard() {
		t.Fatalf("original and Token-2022 standards both resolved to %q", original.Standard())
	}
}

func TestNewXRPLIssuedCanonicalFixtures(t *testing.T) {
	const customLower = "03abcdefabcdefabcdefabcdefabcdefabcdefab"
	const customUpper = "03ABCDEFABCDEFABCDEFABCDEFABCDEFABCDEFAB"

	fixtures := []struct {
		name     string
		currency string
		want     string
		issuer   string
	}{
		{name: "ISO style", currency: "USD", want: "USD", issuer: fixtureXRPLIssuer1},
		{name: "lowercase remains distinct", currency: "usd", want: "usd", issuer: fixtureXRPLIssuer1},
		{name: "permitted symbols", currency: "?@|", want: "?@|", issuer: fixtureXRPLIssuer2},
		{name: "custom 160-bit uppercase", currency: customUpper, want: customUpper, issuer: fixtureXRPLIssuer1},
		{name: "custom 160-bit lowercase", currency: customLower, want: customUpper, issuer: fixtureXRPLIssuer2},
	}

	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			asset, err := NewXRPLIssued(fixture.currency, fixture.issuer)
			if err != nil {
				t.Fatalf("NewXRPLIssued() error = %v", err)
			}
			assertAsset(
				t,
				asset,
				"xrpl:"+fixture.want+":"+fixture.issuer,
				StandardXRPLIssued,
				`{"currency":"`+fixture.want+`","issuer":"`+fixture.issuer+`"}`,
			)
		})
	}
}

func TestNewXRPLIssuedRejectsInvalidCurrencies(t *testing.T) {
	invalid := []string{
		"",
		"US",
		"USDD",
		"USD ",
		"U:D",
		"U_D",
		"€",
		"XRP",
		"xrp",
		"XrP",
		strings.Repeat("0", 40),
		"00" + strings.Repeat("A", 38),
		"03" + strings.Repeat("A", 37),
		"03" + strings.Repeat("A", 39),
		"03" + strings.Repeat("G", 38),
	}

	for _, currency := range invalid {
		t.Run(currency, func(t *testing.T) {
			_, err := NewXRPLIssued(currency, fixtureXRPLIssuer1)
			if !errors.Is(err, ErrInvalidXRPLCurrency) {
				t.Fatalf("NewXRPLIssued(%q, issuer) error = %v, want ErrInvalidXRPLCurrency", currency, err)
			}
		})
	}
}

func TestNewXRPLIssuedRejectsInvalidClassicIssuers(t *testing.T) {
	badChecksum := fixtureXRPLIssuer1[:len(fixtureXRPLIssuer1)-1] + "8"
	invalid := []string{
		"",
		" " + fixtureXRPLIssuer1,
		fixtureXRPLIssuer1 + " ",
		badChecksum,
		"X7qvLs7gSnNoKvZzNWUT2e8st17QPY64PPe7zriLNuJszeg",
		fixtureTronZero,
		"0x0000000000000000000000000000000000000000",
		// Round 29: xrpl-go's decoder panicked on these.
		"r" + string(rune(0x100)) + fixtureXRPLIssuer1[2:],
		"r\xff" + fixtureXRPLIssuer1[2:],
	}

	for _, issuer := range invalid {
		t.Run(issuer, func(t *testing.T) {
			defer func() {
				if recovered := recover(); recovered != nil {
					t.Fatalf("NewXRPLIssued(USD, %q) panicked: %v", issuer, recovered)
				}
			}()
			_, err := NewXRPLIssued("USD", issuer)
			if !errors.Is(err, ErrInvalidXRPLIssuer) {
				t.Fatalf("NewXRPLIssued(USD, %q) error = %v, want ErrInvalidXRPLIssuer", issuer, err)
			}
		})
	}
}

func TestXRPLIdentityCollisionRules(t *testing.T) {
	upper, err := NewXRPLIssued("USD", fixtureXRPLIssuer1)
	if err != nil {
		t.Fatal(err)
	}
	lower, err := NewXRPLIssued("usd", fixtureXRPLIssuer1)
	if err != nil {
		t.Fatal(err)
	}
	otherIssuer, err := NewXRPLIssued("USD", fixtureXRPLIssuer2)
	if err != nil {
		t.Fatal(err)
	}
	hexLower, err := NewXRPLIssued("03abcdefabcdefabcdefabcdefabcdefabcdefab", fixtureXRPLIssuer1)
	if err != nil {
		t.Fatal(err)
	}
	hexUpper, err := NewXRPLIssued("03ABCDEFABCDEFABCDEFABCDEFABCDEFABCDEFAB", fixtureXRPLIssuer1)
	if err != nil {
		t.Fatal(err)
	}

	if upper.Key() == lower.Key() {
		t.Fatalf("case-sensitive 3-byte XRPL currencies collided at %q", upper.Key())
	}
	if upper.Key() == otherIssuer.Key() {
		t.Fatalf("different XRPL issuers collided at %q", upper.Key())
	}
	if hexLower.Key() != hexUpper.Key() {
		t.Fatalf("hex case variants did not canonicalize: %q != %q", hexLower.Key(), hexUpper.Key())
	}
}

func TestCanonicalKeysDoNotCollideAcrossSupportedNonNativeAssets(t *testing.T) {
	evm, err := NewEVMERC20("0x0000000000000000000000000000000000000000")
	if err != nil {
		t.Fatal(err)
	}
	tron, err := NewTronTRC20(fixtureTronZero)
	if err != nil {
		t.Fatal(err)
	}
	spl, err := NewSolanaFungible(string(SolanaOriginalTokenProgram), fixtureSolanaUSDC)
	if err != nil {
		t.Fatal(err)
	}
	token2022, err := NewSolanaFungible(string(SolanaToken2022Program), fixtureSolanaUSDC)
	if err != nil {
		t.Fatal(err)
	}
	xrpl, err := NewXRPLIssued("USD", fixtureXRPLIssuer1)
	if err != nil {
		t.Fatal(err)
	}

	assets := []CanonicalAsset{NewNative(), evm, tron, spl, token2022, xrpl}
	seen := make(map[AssetKey]Standard, len(assets))
	for _, asset := range assets {
		if previous, exists := seen[asset.Key()]; exists {
			t.Fatalf("key %q collided between standards %q and %q", asset.Key(), previous, asset.Standard())
		}
		seen[asset.Key()] = asset.Standard()
	}
}

func TestStandardValuesMatchTheAssetConstraint(t *testing.T) {
	want := map[Standard]bool{
		"native":            true,
		"evm_erc20":         true,
		"tron_trc20":        true,
		"solana_spl":        true,
		"solana_token_2022": true,
		"xrpl_issued":       true,
	}
	standards := []Standard{
		StandardNative,
		StandardEVMERC20,
		StandardTronTRC20,
		StandardSolanaSPL,
		StandardSolanaToken2022,
		StandardXRPLIssued,
	}

	for _, standard := range standards {
		if !want[standard] {
			t.Fatalf("standard %q is not migration-1-compatible", standard)
		}
		if standard.String() != string(standard) {
			t.Fatalf("Standard.String() = %q, want %q", standard.String(), standard)
		}
	}
	if AssetKey("native").String() != "native" {
		t.Fatal("AssetKey.String() did not preserve the database key")
	}
}

func assertAsset(t *testing.T, asset CanonicalAsset, key string, standard Standard, identity string) {
	t.Helper()

	if got := asset.Key(); got != AssetKey(key) {
		t.Errorf("Key() = %q, want %q", got, key)
	}
	if got := asset.Standard(); got != standard {
		t.Errorf("Standard() = %q, want %q", got, standard)
	}
	gotIdentity := asset.IdentityJSON()
	if !json.Valid(gotIdentity) {
		t.Fatalf("IdentityJSON() is invalid JSON: %q", gotIdentity)
	}
	if got := string(gotIdentity); got != identity {
		t.Errorf("IdentityJSON() = %s, want %s", got, identity)
	}
	var object map[string]string
	if err := json.Unmarshal(gotIdentity, &object); err != nil {
		t.Fatalf("IdentityJSON() did not decode as a string object: %v", err)
	}
}
