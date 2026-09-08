// Package solana describes an SPL token by reading its mint account over
// the same RPC the runtime scans with, and its Metaplex metadata when it
// has any.
package solana

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"

	"fiatless/internal/assets"
	"fiatless/internal/models"
	"fiatless/internal/tokenmeta"
)

// AccountReader is the one node call a description needs, in the shape of
// solanarpc.Client (and solanaoutbound.RPC) so the runtime's own client
// satisfies it.
type AccountReader interface {
	GetAccountInfoWithOpts(
		ctx context.Context, account solana.PublicKey, opts *solanarpc.GetAccountInfoOpts,
	) (*solanarpc.GetAccountInfoResult, error)
}

// describeTimeout bounds the node calls together, so a hung node cannot pin
// the operator's request.
const describeTimeout = 20 * time.Second

// The SPL mint layout: mint_authority COption<Pubkey> (4+32), supply u64,
// decimals u8, is_initialized bool, freeze_authority COption<Pubkey>. The
// original program's mint is exactly this long; a Token-2022 mint carries
// its extensions after the same prefix.
const (
	mintSize          = 82
	mintDecimalsAt    = 44
	mintInitializedAt = 45
)

// metadataMintAt is where the Metaplex metadata account names its mint:
// after key u8 and update_authority (32). The Borsh strings name, symbol
// and uri follow the mint.
const metadataMintAt = 1 + 32

// SPLDescriber is a tokenmeta.Describer for one Solana network.
type SPLDescriber struct{ reader AccountReader }

func NewSPLDescriber(reader AccountReader) *SPLDescriber {
	return &SPLDescriber{reader: reader}
}

// Describe validates the mint through the constructor admission keys with,
// reads the mint account for its program and decimals, and the Metaplex
// metadata for a name and symbol when the token has any. The program is the
// chain's answer: a Token-2022 mint is described under its own standard so
// admission refuses it by name rather than the describer inventing support.
func (d *SPLDescriber) Describe(ctx context.Context, mint string) (tokenmeta.Description, error) {
	var none tokenmeta.Description
	mint = strings.TrimSpace(mint)
	// The spelling is checked under the original program; the identity is
	// rebuilt below under the program the account really belongs to.
	if _, err := assets.NewSolanaFungible(string(assets.SolanaOriginalTokenProgram), mint); err != nil {
		return none, fmt.Errorf("%w: %v", tokenmeta.ErrInvalidContract, err)
	}
	key, err := solana.PublicKeyFromBase58(mint)
	if err != nil {
		return none, fmt.Errorf("%w: %v", tokenmeta.ErrInvalidContract, err)
	}
	ctx, cancel := context.WithTimeout(ctx, describeTimeout)
	defer cancel()

	account, err := d.account(ctx, key)
	if err != nil {
		return none, fmt.Errorf("solana node: read mint %s: %w", mint, err)
	}
	if account == nil {
		return none, fmt.Errorf("%w: no account at %s", tokenmeta.ErrNotAToken, mint)
	}
	program := account.Owner.String()
	original := program == string(assets.SolanaOriginalTokenProgram)
	if !original && program != string(assets.SolanaToken2022Program) {
		return none, fmt.Errorf(
			"%w: %s belongs to program %s, not a token program", tokenmeta.ErrNotAToken, mint, program)
	}
	decimals, ok := mintDecimals(account.Data.GetBinary(), original)
	if !ok {
		return none, fmt.Errorf("%w: %s is not an initialised mint", tokenmeta.ErrNotAToken, mint)
	}
	// The constructor decides the standard from the program, as admission will.
	asset, err := assets.NewSolanaFungible(program, mint)
	if err != nil {
		return none, fmt.Errorf("%w: %v", tokenmeta.ErrInvalidContract, err)
	}
	name, symbol, err := d.metadata(ctx, key)
	if err != nil {
		return none, err
	}
	return tokenmeta.Description{
		Standard: models.AssetStandard(asset.Standard().String()), Contract: mint, TokenProgram: program,
		Name: name, Symbol: symbol, Decimals: decimals,
	}, nil
}

// account reads one account at the commitment the runtime decodes at; nil
// when none exists.
func (d *SPLDescriber) account(ctx context.Context, key solana.PublicKey) (*solanarpc.Account, error) {
	info, err := d.reader.GetAccountInfoWithOpts(ctx, key, &solanarpc.GetAccountInfoOpts{
		Encoding: solana.EncodingBase64, Commitment: solanarpc.CommitmentFinalized,
	})
	if errors.Is(err, solanarpc.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info == nil || info.Value == nil {
		return nil, nil
	}
	return info.Value, nil
}

// mintDecimals reads decimals from a mint account, refusing anything that is
// not an initialised mint of the right size for its program.
func mintDecimals(data []byte, original bool) (int, bool) {
	if len(data) < mintSize || (original && len(data) != mintSize) || data[mintInitializedAt] != 1 {
		return 0, false
	}
	return int(data[mintDecimalsAt]), true
}

// metadata reads the token's name and symbol from its Metaplex metadata
// account, "" for both when it has none. A node error is an error: it says
// nothing about the token.
func (d *SPLDescriber) metadata(ctx context.Context, mint solana.PublicKey) (string, string, error) {
	address, _, err := solana.FindTokenMetadataAddress(mint)
	if err != nil {
		return "", "", fmt.Errorf("derive the metadata address of %s: %w", mint, err)
	}
	account, err := d.account(ctx, address)
	if err != nil {
		return "", "", fmt.Errorf("solana node: read metadata of %s: %w", mint, err)
	}
	if account == nil || account.Owner != solana.TokenMetadataProgramID {
		return "", "", nil
	}
	name, symbol := metaplexStrings(account.Data.GetBinary(), mint)
	return name, symbol, nil
}

// metaplexStrings decodes the prefix of a Metaplex metadata account: key u8,
// update_authority (32), mint (32), then name and symbol as u32-length-
// prefixed Borsh strings, NUL-padded to their fixed on-chain sizes. Metadata
// naming another mint, or too short to hold both strings, yields "".
func metaplexStrings(data []byte, mint solana.PublicKey) (string, string) {
	if len(data) < metadataMintAt+32 || !bytes.Equal(data[metadataMintAt:metadataMintAt+32], mint[:]) {
		return "", ""
	}
	name, rest, ok := borshString(data[metadataMintAt+32:])
	if !ok {
		return "", ""
	}
	symbol, _, ok := borshString(rest)
	if !ok {
		return "", ""
	}
	return name, symbol
}

// borshString reads one u32-length-prefixed string and returns what follows
// it; the text is right-trimmed of NULs and held to the printable rule.
func borshString(data []byte) (string, []byte, bool) {
	if len(data) < 4 {
		return "", nil, false
	}
	length := int(binary.LittleEndian.Uint32(data))
	if length > len(data)-4 {
		return "", nil, false
	}
	text := tokenmeta.Printable(bytes.TrimRight(data[4:4+length], "\x00"))
	return text, data[4+length:], true
}
