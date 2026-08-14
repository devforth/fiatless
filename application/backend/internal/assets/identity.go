package assets

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
	"github.com/ethereum/go-ethereum/common"

	solanaaddress "fiatless/pkg/blockchains/solana/address"
	tronaddress "fiatless/pkg/blockchains/tron/address"
)

// AssetKey is the chain-local canonical identity stored in chain_assets.asset_key.
type AssetKey string

// String returns the database representation of the asset key.
func (k AssetKey) String() string { return string(k) }

// Standard is a chain_assets.standard value supported by the v1 identity model.
type Standard string

const (
	// StandardNative identifies a blockchain's native asset.
	StandardNative Standard = "native"
	// StandardEVMERC20 identifies an ERC-20-compatible EVM contract.
	StandardEVMERC20 Standard = "evm_erc20"
	// StandardTronTRC20 identifies a TRON TRC-20 contract.
	StandardTronTRC20 Standard = "tron_trc20"
	// StandardSolanaSPL identifies a mint owned by the original SPL Token Program.
	StandardSolanaSPL Standard = "solana_spl"
	// StandardSolanaToken2022 identifies a mint owned by the Token-2022 Program.
	StandardSolanaToken2022 Standard = "solana_token_2022"
	// StandardXRPLIssued identifies an XRPL issued fungible currency.
	StandardXRPLIssued Standard = "xrpl_issued"
)

// String returns the database representation of the standard.
func (s Standard) String() string { return string(s) }

// SolanaTokenProgram is a supported Solana fungible-token program address.
type SolanaTokenProgram string

const (
	// SolanaOriginalTokenProgram is the original SPL Token Program.
	SolanaOriginalTokenProgram SolanaTokenProgram = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
	// SolanaToken2022Program is the Token Extensions (Token-2022) Program.
	SolanaToken2022Program SolanaTokenProgram = "TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"
)

var (
	// ErrInvalidEVMContractAddress reports an address that is not exactly 20 bytes of hex.
	ErrInvalidEVMContractAddress = errors.New("invalid EVM contract address")
	// ErrInvalidTronContractAddress reports a non-canonical TRON Base58Check address.
	ErrInvalidTronContractAddress = errors.New("invalid TRON contract address")
	// ErrUnsupportedSolanaTokenProgram reports a program other than SPL Token or Token-2022.
	ErrUnsupportedSolanaTokenProgram = errors.New("unsupported Solana token program")
	// ErrInvalidSolanaMint reports a non-canonical 32-byte Solana mint public key.
	ErrInvalidSolanaMint = errors.New("invalid Solana mint")
	// ErrInvalidXRPLCurrency reports a currency outside the supported XRPL issued-currency formats.
	ErrInvalidXRPLCurrency = errors.New("invalid XRPL issued currency")
	// ErrInvalidXRPLIssuer reports an issuer that is not a canonical classic address.
	ErrInvalidXRPLIssuer = errors.New("invalid XRPL classic issuer")
)

// CanonicalAsset is a validated projection onto the asset_key, standard, and
// identity columns of chain_assets. Its zero value is not a valid asset.
type CanonicalAsset struct {
	key      AssetKey
	standard Standard
	identity json.RawMessage
}

// Key returns the canonical, blockchain-scoped asset key.
func (a CanonicalAsset) Key() AssetKey { return a.key }

// Standard returns the migration-1-compatible chain asset standard.
func (a CanonicalAsset) Standard() Standard { return a.standard }

// IdentityJSON returns an independent copy of the JSON object stored in
// chain_assets.identity.
func (a CanonicalAsset) IdentityJSON() json.RawMessage {
	return append(json.RawMessage(nil), a.identity...)
}

// NewNative constructs a blockchain's native asset identity. The surrounding
// blockchain_id provides the network scope.
func NewNative() CanonicalAsset {
	return newCanonicalAsset("native", StandardNative, struct {
		Kind string `json:"kind"`
	}{Kind: "native"})
}

// NewEVMERC20 validates a 20-byte EVM contract address and canonicalizes it to
// lowercase, 0x-prefixed hex. Address casing is presentation-only for this key.
func NewEVMERC20(contractAddress string) (CanonicalAsset, error) {
	canonical, err := canonicalEVMAddress(contractAddress)
	if err != nil {
		return CanonicalAsset{}, err
	}

	return newCanonicalAsset(
		AssetKey("evm:erc20:"+canonical),
		StandardEVMERC20,
		struct {
			ContractAddress string `json:"contract_address"`
		}{ContractAddress: canonical},
	), nil
}

// NewTronTRC20 validates a canonical TRON Base58Check contract address. TRON
// addresses are case-sensitive and are never case-folded.
func NewTronTRC20(contractAddress string) (CanonicalAsset, error) {
	canonical, err := canonicalTronAddress(contractAddress)
	if err != nil {
		return CanonicalAsset{}, err
	}

	return newCanonicalAsset(
		AssetKey("tron:trc20:"+canonical),
		StandardTronTRC20,
		struct {
			ContractAddress string `json:"contract_address"`
		}{ContractAddress: canonical},
	), nil
}

// NewSolanaFungible validates a mint and binds it to either the original SPL
// Token Program or Token-2022. Including the program prevents cross-program
// mint collisions and supplies the owner needed to derive token accounts.
func NewSolanaFungible(tokenProgramID, mint string) (CanonicalAsset, error) {
	program, standard, err := canonicalSolanaTokenProgram(tokenProgramID)
	if err != nil {
		return CanonicalAsset{}, err
	}

	canonicalMint, err := canonicalSolanaMint(mint)
	if err != nil {
		return CanonicalAsset{}, err
	}

	return newCanonicalAsset(
		AssetKey("solana:"+program+":"+canonicalMint),
		standard,
		struct {
			TokenProgramID string `json:"token_program_id"`
			Mint           string `json:"mint"`
		}{TokenProgramID: program, Mint: canonicalMint},
	), nil
}

// NewXRPLIssued validates an XRPL issued currency and its classic issuer.
// Three-character codes preserve case because their ASCII bytes are part of
// the protocol identity. Custom 160-bit hex codes canonicalize to uppercase.
func NewXRPLIssued(currency, issuer string) (CanonicalAsset, error) {
	canonicalCurrency, err := canonicalXRPLCurrency(currency)
	if err != nil {
		return CanonicalAsset{}, err
	}

	canonicalIssuer, err := canonicalXRPLIssuer(issuer)
	if err != nil {
		return CanonicalAsset{}, err
	}

	return newCanonicalAsset(
		AssetKey("xrpl:"+canonicalCurrency+":"+canonicalIssuer),
		StandardXRPLIssued,
		struct {
			Currency string `json:"currency"`
			Issuer   string `json:"issuer"`
		}{Currency: canonicalCurrency, Issuer: canonicalIssuer},
	), nil
}

func newCanonicalAsset(key AssetKey, standard Standard, identity any) CanonicalAsset {
	encoded, err := json.Marshal(identity)
	if err != nil {
		// Every caller supplies a fixed string-only struct, for which encoding/json
		// cannot fail. Panic keeps an impossible programming error from producing
		// an asset with invalid or missing identity metadata.
		panic(fmt.Sprintf("marshal canonical asset identity: %v", err))
	}

	return CanonicalAsset{key: key, standard: standard, identity: encoded}
}

func canonicalEVMAddress(input string) (string, error) {
	if input == "" || strings.TrimSpace(input) != input || !common.IsHexAddress(input) {
		return "", fmt.Errorf("%w: expected exactly 20 hex bytes", ErrInvalidEVMContractAddress)
	}

	return strings.ToLower(common.HexToAddress(input).Hex()), nil
}

func canonicalTronAddress(input string) (string, error) {
	parsed, err := tronaddress.NewTronAddressFromBase58(input)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidTronContractAddress, err)
	}

	canonical := parsed.String()
	if canonical != input {
		return "", fmt.Errorf("%w: non-canonical Base58Check encoding", ErrInvalidTronContractAddress)
	}

	return canonical, nil
}

func canonicalSolanaTokenProgram(input string) (string, Standard, error) {
	switch SolanaTokenProgram(input) {
	case SolanaOriginalTokenProgram:
		return input, StandardSolanaSPL, nil
	case SolanaToken2022Program:
		return input, StandardSolanaToken2022, nil
	default:
		return "", "", fmt.Errorf(
			"%w: expected %s or %s",
			ErrUnsupportedSolanaTokenProgram,
			SolanaOriginalTokenProgram,
			SolanaToken2022Program,
		)
	}
}

func canonicalSolanaMint(input string) (string, error) {
	parsed, err := solanaaddress.NewSolanaAddressFromBase58(input)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidSolanaMint, err)
	}

	canonical := parsed.String()
	if canonical != input {
		return "", fmt.Errorf("%w: non-canonical base58 encoding", ErrInvalidSolanaMint)
	}

	return canonical, nil
}

const xrplStandardCurrencyCharacters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789?!@#$%^&*<>(){}[]|"

func canonicalXRPLCurrency(input string) (string, error) {
	switch len(input) {
	case 3:
		if strings.EqualFold(input, "XRP") {
			return "", fmt.Errorf("%w: XRP is the native asset", ErrInvalidXRPLCurrency)
		}
		for i := range len(input) {
			if !strings.ContainsRune(xrplStandardCurrencyCharacters, rune(input[i])) {
				return "", fmt.Errorf("%w: unsupported character at byte %d", ErrInvalidXRPLCurrency, i)
			}
		}
		return input, nil
	case 40:
		decoded, err := hex.DecodeString(input)
		if err != nil {
			return "", fmt.Errorf("%w: custom currency must be hexadecimal", ErrInvalidXRPLCurrency)
		}
		// Per the XRPL binary format, a custom/nonstandard 160-bit currency
		// must have a nonzero first byte. Values starting with 0x00 belong to
		// the standard/reserved encoding space and are not accepted as custom.
		if decoded[0] == 0 {
			return "", fmt.Errorf("%w: custom currency must start with a nonzero byte", ErrInvalidXRPLCurrency)
		}
		return strings.ToUpper(input), nil
	default:
		return "", fmt.Errorf("%w: expected a 3-character code or 40 hex characters", ErrInvalidXRPLCurrency)
	}
}

func canonicalXRPLIssuer(input string) (string, error) {
	_, accountID, err := addresscodec.DecodeClassicAddressToAccountID(input)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidXRPLIssuer, err)
	}

	canonical, err := addresscodec.EncodeAccountIDToClassicAddress(accountID)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidXRPLIssuer, err)
	}
	if canonical != input {
		return "", fmt.Errorf("%w: non-canonical classic address", ErrInvalidXRPLIssuer)
	}

	return canonical, nil
}
