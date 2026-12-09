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

	"github.com/devforth/fiatless/application/backend/internal/assets"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
)

type AccountReader interface {
	GetAccountInfoWithOpts(
		ctx context.Context, account solana.PublicKey, opts *solanarpc.GetAccountInfoOpts,
	) (*solanarpc.GetAccountInfoResult, error)
}

const describeTimeout = 20 * time.Second

// SPL mint: mint_authority COption<Pubkey> (4+32), supply u64, decimals u8, is_initialized bool, freeze_authority.
// A Token-2022 mint appends its extensions after the same 82 bytes.
const (
	mintSize          = 82
	mintDecimalsAt    = 44
	mintInitializedAt = 45
)

// Metaplex metadata: key u8, update_authority (32), then the mint.
const metadataMintAt = 1 + 32

type SPLDescriber struct{ reader AccountReader }

func NewSPLDescriber(reader AccountReader) *SPLDescriber {
	return &SPLDescriber{reader: reader}
}

// The node's own JSON-RPC, for the CLI's solana-unreadable-check, which opens the node through this reader.
func (d *SPLDescriber) RPCCallForInto(ctx context.Context, out any, method string, params []any) error {
	node, ok := d.reader.(interface {
		RPCCallForInto(ctx context.Context, out any, method string, params []any) error
	})
	if !ok {
		return errors.New("this reader of the node makes no JSON-RPC call")
	}
	return node.RPCCallForInto(ctx, out, method, params)
}

// A Token-2022 mint is described as such, so admission refuses it by name.
func (d *SPLDescriber) Describe(ctx context.Context, mint string) (tokenmeta.Description, error) {
	var none tokenmeta.Description
	mint = strings.TrimSpace(mint)
	// Checks the spelling only; the identity is rebuilt below under the account's real program.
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

func mintDecimals(data []byte, original bool) (int, bool) {
	if len(data) < mintSize || (original && len(data) != mintSize) || data[mintInitializedAt] != 1 {
		return 0, false
	}
	return int(data[mintDecimalsAt]), true
}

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

// Layout: key u8, update_authority, mint, then name and symbol as NUL-padded u32-prefixed Borsh strings.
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
