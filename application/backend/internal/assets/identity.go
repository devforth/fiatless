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

type AssetKey string

func (k AssetKey) String() string { return string(k) }

type Standard string

const (
	StandardNative          Standard = "native"
	StandardEVMERC20        Standard = "evm_erc20"
	StandardTronTRC20       Standard = "tron_trc20"
	StandardSolanaSPL       Standard = "solana_spl"
	StandardSolanaToken2022 Standard = "solana_token_2022"
	StandardXRPLIssued      Standard = "xrpl_issued"
)

func (s Standard) String() string { return string(s) }

type SolanaTokenProgram string

const (
	SolanaOriginalTokenProgram SolanaTokenProgram = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
	SolanaToken2022Program     SolanaTokenProgram = "TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"
)

var (
	ErrInvalidEVMContractAddress     = errors.New("invalid EVM contract address")
	ErrInvalidTronContractAddress    = errors.New("invalid TRON contract address")
	ErrUnsupportedSolanaTokenProgram = errors.New("unsupported Solana token program")
	ErrInvalidSolanaMint             = errors.New("invalid Solana mint")
	ErrInvalidXRPLCurrency           = errors.New("invalid XRPL issued currency")
	ErrInvalidXRPLIssuer             = errors.New("invalid XRPL classic issuer")
)

type CanonicalAsset struct {
	key      AssetKey
	standard Standard
	identity json.RawMessage
}

func (a CanonicalAsset) Key() AssetKey { return a.key }

func (a CanonicalAsset) Standard() Standard { return a.standard }

func (a CanonicalAsset) IdentityJSON() json.RawMessage {
	return append(json.RawMessage(nil), a.identity...)
}

func NewNative() CanonicalAsset {
	return newCanonicalAsset("native", StandardNative, struct {
		Kind string `json:"kind"`
	}{Kind: "native"})
}

// Asset keys use lowercase hex; EIP-55 casing is presentation-only.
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

// Base58 is case-sensitive: never case-fold TRON addresses.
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

// The program is part of the identity: it disambiguates mints and derives token accounts.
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

// Three-character codes keep their case (the ASCII bytes are the identity); 160-bit hex codes are uppercased.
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
		// Every caller supplies a fixed string-only struct; encoding cannot fail.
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
		// XRPL: a leading 0x00 byte is the standard-currency encoding, not a custom code.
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
