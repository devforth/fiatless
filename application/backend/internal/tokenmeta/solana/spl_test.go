package solana_test

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"

	"fiatless/internal/assets"
	"fiatless/internal/models"
	"fiatless/internal/tokenmeta"
	solanatokenmeta "fiatless/internal/tokenmeta/solana"
)

// usdcDevnet is USDC on devnet, in its canonical base58 spelling.
const usdcDevnet = "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU"

type readCall struct {
	key  solana.PublicKey
	opts *solanarpc.GetAccountInfoOpts
}

type fakeReader struct {
	accounts map[solana.PublicKey]*solanarpc.Account
	errs     map[solana.PublicKey]error
	calls    []readCall
}

func (f *fakeReader) GetAccountInfoWithOpts(
	_ context.Context, key solana.PublicKey, opts *solanarpc.GetAccountInfoOpts,
) (*solanarpc.GetAccountInfoResult, error) {
	f.calls = append(f.calls, readCall{key: key, opts: opts})
	if err := f.errs[key]; err != nil {
		return nil, err
	}
	// solanarpc.Client answers ErrNotFound, not a nil value, for an address
	// that holds no account.
	account, ok := f.accounts[key]
	if !ok {
		return nil, solanarpc.ErrNotFound
	}
	return &solanarpc.GetAccountInfoResult{Value: account}, nil
}

// mintAccount is an initialised mint of size bytes with the given decimals.
func mintAccount(owner solana.PublicKey, decimals byte, size int) *solanarpc.Account {
	data := make([]byte, size)
	if size > 45 {
		data[44], data[45] = decimals, 1
	}
	return &solanarpc.Account{Owner: owner, Data: solanarpc.DataBytesOrJSONFromBytes(data)}
}

// borsh is a u32-length-prefixed string padded with NULs to its on-chain size.
func borsh(text string, size int) []byte {
	out := make([]byte, 4+size)
	binary.LittleEndian.PutUint32(out, uint32(size))
	copy(out[4:], text)
	return out
}

// metadataAccount is a Metaplex metadata account naming mint, with its
// strings padded the way the program stores them (32, 10, 200).
func metadataAccount(mint solana.PublicKey, name, symbol string) *solanarpc.Account {
	data := []byte{4}
	data = append(data, make([]byte, 32)...)
	data = append(data, mint[:]...)
	data = append(data, borsh(name, 32)...)
	data = append(data, borsh(symbol, 10)...)
	data = append(data, borsh("https://example.invalid/usdc.json", 200)...)
	return &solanarpc.Account{Owner: solana.TokenMetadataProgramID, Data: solanarpc.DataBytesOrJSONFromBytes(data)}
}

func mustKey(t *testing.T, base58 string) solana.PublicKey {
	t.Helper()
	key, err := solana.PublicKeyFromBase58(base58)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func metadataKey(t *testing.T, mint solana.PublicKey) solana.PublicKey {
	t.Helper()
	address, _, err := solana.FindTokenMetadataAddress(mint)
	if err != nil {
		t.Fatal(err)
	}
	return address
}

func usdcLike(t *testing.T) *fakeReader {
	t.Helper()
	mint := mustKey(t, usdcDevnet)
	return &fakeReader{
		accounts: map[solana.PublicKey]*solanarpc.Account{
			mint:                 mintAccount(solana.TokenProgramID, 6, 82),
			metadataKey(t, mint): metadataAccount(mint, "USD Coin", "USDC"),
		},
		errs: map[solana.PublicKey]error{},
	}
}

func TestDescribeReadsTheMintAndItsMetadata(t *testing.T) {
	node := usdcLike(t)
	got, err := solanatokenmeta.NewSPLDescriber(node).Describe(context.Background(), " "+usdcDevnet+" ")
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	want := tokenmeta.Description{
		Standard: models.AssetStandardSolanaSPL, Contract: usdcDevnet,
		TokenProgram: string(assets.SolanaOriginalTokenProgram),
		Name:         "USD Coin", Symbol: "USDC", Decimals: 6,
	}
	if got != want {
		t.Fatalf("description = %+v, want %+v", got, want)
	}

	// The decoder is only as good as what it asked for: the mint, then the
	// Metaplex PDA derived from it, both as raw bytes at the runtime's
	// commitment.
	mint := mustKey(t, usdcDevnet)
	wantKeys := []solana.PublicKey{mint, metadataKey(t, mint)}
	if len(node.calls) != len(wantKeys) {
		t.Fatalf("%d account reads, want %d: %+v", len(node.calls), len(wantKeys), node.calls)
	}
	for i, call := range node.calls {
		if call.key != wantKeys[i] {
			t.Fatalf("read %d asked for %s, want %s", i, call.key, wantKeys[i])
		}
		if call.opts == nil || call.opts.Encoding != solana.EncodingBase64 ||
			call.opts.Commitment != solanarpc.CommitmentFinalized {
			t.Fatalf("read %d options = %+v, want base64 at finalized", i, call.opts)
		}
	}
}

func TestDescribeNamesAToken2022MintByItsStandard(t *testing.T) {
	node := usdcLike(t)
	mint := mustKey(t, usdcDevnet)
	// Extensions follow the 82-byte prefix on a Token-2022 mint.
	node.accounts[mint] = mintAccount(solana.Token2022ProgramID, 9, 82+83)
	got, err := solanatokenmeta.NewSPLDescriber(node).Describe(context.Background(), usdcDevnet)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if got.Standard != models.AssetStandardSolanaToken2022 ||
		got.TokenProgram != string(assets.SolanaToken2022Program) || got.Decimals != 9 {
		t.Fatalf("description = %+v, want solana_token_2022 under the Token-2022 program with 9 decimals", got)
	}
}

func TestDescribeToleratesAMintWithoutMetadata(t *testing.T) {
	node := usdcLike(t)
	delete(node.accounts, metadataKey(t, mustKey(t, usdcDevnet)))
	got, err := solanatokenmeta.NewSPLDescriber(node).Describe(context.Background(), usdcDevnet)
	if err != nil {
		t.Fatalf("a mint with no metadata must not fail the description: %v", err)
	}
	if got.Name != "" || got.Symbol != "" || got.Decimals != 6 {
		t.Fatalf("description = %+v, want empty names with decimals intact", got)
	}
}

func TestDescribeDropsANameThatIsNotOne(t *testing.T) {
	mint := mustKey(t, usdcDevnet)
	other := mustKey(t, "So11111111111111111111111111111111111111112")
	cases := map[string]*solanarpc.Account{
		"another mint's metadata": metadataAccount(other, "Wrapped SOL", "SOL"),
		"control chars":           metadataAccount(mint, "USD\x07Coin", "USDC"),
		"truncated":               {Owner: solana.TokenMetadataProgramID, Data: solanarpc.DataBytesOrJSONFromBytes(append([]byte{4}, make([]byte, 40)...))},
		"length past end":         {Owner: solana.TokenMetadataProgramID, Data: solanarpc.DataBytesOrJSONFromBytes(append(append([]byte{4}, make([]byte, 32)...), append(mint[:], 0xff, 0xff, 0xff, 0x7f)...))},
	}
	for name, metadata := range cases {
		t.Run(name, func(t *testing.T) {
			node := usdcLike(t)
			node.accounts[metadataKey(t, mint)] = metadata
			got, err := solanatokenmeta.NewSPLDescriber(node).Describe(context.Background(), usdcDevnet)
			if err != nil {
				t.Fatalf("describe: %v", err)
			}
			if got.Name != "" || got.Decimals != 6 {
				t.Fatalf("description = %+v, want name \"\"", got)
			}
		})
	}
}

func TestDescribeRefusesAnAccountThatIsNotAMint(t *testing.T) {
	mint := mustKey(t, usdcDevnet)
	cases := map[string]*solanarpc.Account{
		"missing":              nil,
		"system account":       mintAccount(solana.SystemProgramID, 6, 82),
		"short":                mintAccount(solana.TokenProgramID, 6, 81),
		"oversized SPL mint":   mintAccount(solana.TokenProgramID, 6, 90),
		"uninitialised":        {Owner: solana.TokenProgramID, Data: solanarpc.DataBytesOrJSONFromBytes(make([]byte, 82))},
		"token account layout": mintAccount(solana.TokenProgramID, 6, 165),
	}
	for name, account := range cases {
		t.Run(name, func(t *testing.T) {
			node := usdcLike(t)
			if account == nil {
				delete(node.accounts, mint)
			} else {
				node.accounts[mint] = account
			}
			_, err := solanatokenmeta.NewSPLDescriber(node).Describe(context.Background(), usdcDevnet)
			if !errors.Is(err, tokenmeta.ErrNotAToken) {
				t.Fatalf("err = %v, want ErrNotAToken", err)
			}
			if len(node.calls) != 1 {
				t.Fatalf("an address with no mint still had its metadata read: %+v", node.calls)
			}
		})
	}
}

func TestDescribeRefusesAMalformedMint(t *testing.T) {
	for _, mint := range []string{
		"", "not-a-mint",
		"TXLAQ63Xg1NAzckPwKHvzw7CSEmLMEqcdj",
		"0xdac17f958d2ee523a2206206994597c13d831ec7",
	} {
		node := usdcLike(t)
		_, err := solanatokenmeta.NewSPLDescriber(node).Describe(context.Background(), mint)
		if !errors.Is(err, tokenmeta.ErrInvalidContract) {
			t.Fatalf("%q: err = %v, want ErrInvalidContract", mint, err)
		}
		if len(node.calls) != 0 {
			t.Fatalf("%q reached the node", mint)
		}
	}
}

func TestDescribePropagatesANodeError(t *testing.T) {
	transport := errors.New("Post \"https://api.devnet.solana.com\": connection refused")
	mint := mustKey(t, usdcDevnet)

	node := usdcLike(t)
	node.errs[mint] = transport
	_, err := solanatokenmeta.NewSPLDescriber(node).Describe(context.Background(), usdcDevnet)
	if !errors.Is(err, transport) || errors.Is(err, tokenmeta.ErrNotAToken) {
		t.Fatalf("err = %v, want the transport error and not ErrNotAToken", err)
	}

	node = usdcLike(t)
	node.errs[metadataKey(t, mint)] = transport
	_, err = solanatokenmeta.NewSPLDescriber(node).Describe(context.Background(), usdcDevnet)
	if !errors.Is(err, transport) || errors.Is(err, tokenmeta.ErrNotAToken) {
		t.Fatalf("metadata err = %v, want the transport error and not ErrNotAToken", err)
	}
}
