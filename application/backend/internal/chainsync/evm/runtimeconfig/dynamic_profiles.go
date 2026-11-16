package runtimeconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	"fiatless/internal/applog"
)

const DynamicEVMSchemaVersion = 1

const (
	DynamicEnvironmentTestnet = "testnet"
	DynamicEnvironmentMainnet = "mainnet"
)

var (
	dynamicProfileNamePattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
	dynamicEnvNamePattern     = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,127}$`)
)

// Secret-free: endpoints and env names live in the deployment's profile catalog, never here.
type DynamicEVMMetaV1 struct {
	SchemaVersion  int    `json:"schema_version"`
	Environment    string `json:"environment"`
	ChainID        int64  `json:"chain_id"`
	SignerProfile  string `json:"signer_profile"`
	NodeProfile    string `json:"node_profile"`
	IndexerProfile string `json:"indexer_profile"`
	Slip44         uint32 `json:"slip44"`
	NativeDecimals int    `json:"native_decimals"`
}

type DynamicSignerProfileConfig struct {
	ID            string `json:"id"`
	Environment   string `json:"environment"`
	MnemonicEnv   string `json:"mnemonic_env"`
	PassphraseEnv string `json:"passphrase_env"`
}

type DynamicNodeProfileConfig struct {
	ID          string  `json:"id"`
	Environment string  `json:"environment"`
	ChainID     int64   `json:"chain_id"`
	Provider    string  `json:"provider"`
	RPCURLEnv   string  `json:"rpc_url_env"`
	RPS         float64 `json:"rps"`
	// Optional; zero keeps the schedule's depth.
	ScannerPrefetchDepth int `json:"scanner_prefetch_depth"`
}

type DynamicIndexerProfileConfig struct {
	ID          string  `json:"id"`
	Environment string  `json:"environment"`
	Provider    string  `json:"provider"`
	BaseURL     string  `json:"base_url"`
	APIKeyEnv   string  `json:"api_key_env"`
	RPS         float64 `json:"rps"`
}

type ResolvedDynamicSignerProfile struct {
	ID         string
	Mnemonic   string
	Passphrase string
	// The variables that held them, for a refusal to name.
	MnemonicEnv, PassphraseEnv string
}

type ResolvedDynamicNodeProfile struct {
	ID                   string
	ChainID              int64
	Provider             string
	RPCURL               string
	RPS                  float64
	AllowPrivate         bool
	ScannerPrefetchDepth int
}

type ResolvedDynamicIndexerProfile struct {
	ID           string
	Provider     string
	BaseURL      string
	APIKeyEnv    string
	RPS          float64
	AllowPrivate bool
}

type ResolvedDynamicProfiles struct {
	Signer  ResolvedDynamicSignerProfile
	Node    ResolvedDynamicNodeProfile
	Indexer ResolvedDynamicIndexerProfile
}

// Only selected profiles resolve secrets, so a stale unused profile cannot break other networks.
type DynamicProfileCatalog struct {
	allowPrivate bool
	signers      map[string]DynamicSignerProfileConfig
	nodes        map[string]DynamicNodeProfileConfig
	indexers     map[string]DynamicIndexerProfileConfig
}

func ParseDynamicProfileCatalog(signerJSON, nodeJSON, indexerJSON string, allowPrivate bool) (*DynamicProfileCatalog, error) {
	catalog := &DynamicProfileCatalog{
		allowPrivate: allowPrivate,
		signers:      make(map[string]DynamicSignerProfileConfig),
		nodes:        make(map[string]DynamicNodeProfileConfig),
		indexers:     make(map[string]DynamicIndexerProfileConfig),
	}

	var signers []DynamicSignerProfileConfig
	if err := decodeOptionalStrictJSONArray(signerJSON, &signers); err != nil {
		return nil, catalogRefusal("EVM_DYNAMIC_SIGNER_PROFILES_JSON", "signer", err)
	}
	for _, profile := range signers {
		if !ValidDynamicProfileName(profile.ID) ||
			!validDynamicEnvironment(profile.Environment) ||
			!ValidDynamicEnvName(profile.MnemonicEnv) ||
			(profile.PassphraseEnv != "" && !ValidDynamicEnvName(profile.PassphraseEnv)) {
			return nil, errors.New("EVM dynamic signer profile catalog contains an invalid name, environment, or environment reference")
		}
		// The release contract knows a secret variable by its suffix.
		for _, variable := range []struct{ field, name, suffix string }{
			{"mnemonic_env", profile.MnemonicEnv, "_MNEMONIC"}, {"passphrase_env", profile.PassphraseEnv, "_PASSPHRASE"},
		} {
			if variable.name == "" || strings.HasSuffix(variable.name, variable.suffix) {
				continue
			}
			err := fmt.Errorf("EVM dynamic signer profile %q: %s %s must end in %s, so the release contract treats it "+
				"as a secret; rename the variable and set %s to the new name in EVM_DYNAMIC_SIGNER_PROFILES_JSON",
				profile.ID, variable.field, variable.name, variable.suffix, variable.field)
			if profile.Environment == DynamicEnvironmentMainnet {
				return nil, err
			}
			applog.L().Warn("mainnet refuses this signer profile's seed variable name", "reason", err.Error())
		}
		if _, duplicate := catalog.signers[profile.ID]; duplicate {
			return nil, fmt.Errorf("EVM dynamic signer profile %q is duplicated", profile.ID)
		}
		catalog.signers[profile.ID] = profile
	}

	var nodes []DynamicNodeProfileConfig
	if err := decodeOptionalStrictJSONArray(nodeJSON, &nodes); err != nil {
		return nil, catalogRefusal("EVM_DYNAMIC_NODE_PROFILES_JSON", "node", err)
	}
	for _, profile := range nodes {
		if !ValidDynamicProfileName(profile.ID) ||
			!validDynamicEnvironment(profile.Environment) || profile.ChainID <= 0 ||
			!ValidDynamicProfileName(profile.Provider) ||
			!ValidDynamicEnvName(profile.RPCURLEnv) || !ValidDynamicRPS(profile.RPS) ||
			profile.ScannerPrefetchDepth < 0 || profile.ScannerPrefetchDepth > MaximumLivePrefetchDepth {
			return nil, errors.New("EVM dynamic node profile catalog contains invalid identity, provider, environment reference, RPS, or scanner prefetch depth")
		}
		// The release contract and the NAME_FILE form know an endpoint variable by its suffix.
		if !strings.HasSuffix(profile.RPCURLEnv, "_URL") {
			err := fmt.Errorf("EVM dynamic node profile %q: rpc_url_env %s must end in _URL, so the release contract "+
				"checks it as an endpoint and %s_FILE can hold it; rename the variable and set rpc_url_env to the new "+
				"name in EVM_DYNAMIC_NODE_PROFILES_JSON", profile.ID, profile.RPCURLEnv, profile.RPCURLEnv)
			if profile.Environment == DynamicEnvironmentMainnet {
				return nil, err
			}
			applog.L().Warn("mainnet refuses this node profile's endpoint variable name", "reason", err.Error())
		}
		if _, duplicate := catalog.nodes[profile.ID]; duplicate {
			return nil, fmt.Errorf("EVM dynamic node profile %q is duplicated", profile.ID)
		}
		catalog.nodes[profile.ID] = profile
	}

	var indexers []DynamicIndexerProfileConfig
	if err := decodeOptionalStrictJSONArray(indexerJSON, &indexers); err != nil {
		return nil, catalogRefusal("EVM_DYNAMIC_INDEXER_PROFILES_JSON", "indexer", err)
	}
	for _, profile := range indexers {
		if !ValidDynamicProfileName(profile.ID) ||
			!validDynamicEnvironment(profile.Environment) ||
			profile.Provider != "etherscan_v2" ||
			!ValidDynamicEnvName(profile.APIKeyEnv) || !ValidDynamicRPS(profile.RPS) {
			return nil, errors.New("EVM dynamic indexer profile catalog contains invalid identity, provider, environment reference, or RPS")
		}
		if err := ValidateDynamicServiceURL(profile.BaseURL, profile.Environment, allowPrivate, DynamicServiceIndexer); err != nil {
			return nil, fmt.Errorf("EVM dynamic indexer profile %q endpoint is unsafe: %w", profile.ID, err)
		}
		if _, duplicate := catalog.indexers[profile.ID]; duplicate {
			return nil, fmt.Errorf("EVM dynamic indexer profile %q is duplicated", profile.ID)
		}
		catalog.indexers[profile.ID] = profile
	}

	return catalog, nil
}

// Errors name only profile IDs, never env names or values.
func (c *DynamicProfileCatalog) Resolve(environment string, chainID int64, signerID, nodeID, indexerID string) (ResolvedDynamicProfiles, error) {
	if c == nil || !validDynamicEnvironment(environment) || chainID <= 0 {
		return ResolvedDynamicProfiles{}, errors.New("dynamic EVM profile resolution requires a catalog, environment, and positive chain ID")
	}
	if !ValidDynamicProfileName(signerID) || !ValidDynamicProfileName(nodeID) || !ValidDynamicProfileName(indexerID) {
		return ResolvedDynamicProfiles{}, errors.New("dynamic EVM metadata contains an invalid profile reference")
	}

	signer, ok := c.signers[signerID]
	if !ok || signer.Environment != environment {
		return ResolvedDynamicProfiles{}, fmt.Errorf("dynamic EVM signer profile %q is unavailable for %s", signerID, environment)
	}
	mnemonic, ok := os.LookupEnv(signer.MnemonicEnv)
	if !ok || strings.TrimSpace(mnemonic) == "" {
		return ResolvedDynamicProfiles{}, fmt.Errorf("dynamic EVM signer profile %q mnemonic reference is unresolved", signerID)
	}
	passphrase := ""
	if signer.PassphraseEnv != "" {
		var exists bool
		passphrase, exists = os.LookupEnv(signer.PassphraseEnv)
		if !exists {
			return ResolvedDynamicProfiles{}, fmt.Errorf("dynamic EVM signer profile %q passphrase reference is unresolved", signerID)
		}
	}

	node, ok := c.nodes[nodeID]
	if !ok || node.Environment != environment || node.ChainID != chainID {
		return ResolvedDynamicProfiles{}, fmt.Errorf("dynamic EVM node profile %q is unavailable for %s chain %d", nodeID, environment, chainID)
	}
	rpcURL, ok := os.LookupEnv(node.RPCURLEnv)
	if !ok || strings.TrimSpace(rpcURL) == "" {
		return ResolvedDynamicProfiles{}, fmt.Errorf("dynamic EVM node profile %q RPC reference is unresolved", nodeID)
	}
	if err := ValidateDynamicServiceURL(rpcURL, environment, c.allowPrivate, DynamicServiceNode); err != nil {
		return ResolvedDynamicProfiles{}, fmt.Errorf("dynamic EVM node profile %q endpoint is unsafe: %w", nodeID, err)
	}

	indexer, ok := c.indexers[indexerID]
	if !ok || indexer.Environment != environment {
		return ResolvedDynamicProfiles{}, fmt.Errorf("dynamic EVM indexer profile %q is unavailable for %s", indexerID, environment)
	}
	if key, exists := os.LookupEnv(indexer.APIKeyEnv); !exists || strings.TrimSpace(key) == "" {
		return ResolvedDynamicProfiles{}, fmt.Errorf("dynamic EVM indexer profile %q API-key reference is unresolved", indexerID)
	}

	return ResolvedDynamicProfiles{
		Signer: ResolvedDynamicSignerProfile{
			ID: signer.ID, Mnemonic: mnemonic, Passphrase: passphrase,
			MnemonicEnv: signer.MnemonicEnv, PassphraseEnv: signer.PassphraseEnv,
		},
		Node: ResolvedDynamicNodeProfile{
			ID: node.ID, ChainID: node.ChainID, Provider: node.Provider,
			RPCURL: rpcURL, RPS: node.RPS, AllowPrivate: c.allowPrivate,
			ScannerPrefetchDepth: node.ScannerPrefetchDepth,
		},
		Indexer: ResolvedDynamicIndexerProfile{
			ID: indexer.ID, Provider: indexer.Provider, BaseURL: indexer.BaseURL,
			APIKeyEnv: indexer.APIKeyEnv, RPS: indexer.RPS, AllowPrivate: c.allowPrivate,
		},
	}, nil
}

// By ID; the secrets stay in the environment.
func (c *DynamicProfileCatalog) Signers() []DynamicSignerProfileConfig {
	if c == nil {
		return nil
	}
	return slices.SortedFunc(maps.Values(c.signers), func(a, b DynamicSignerProfileConfig) int {
		return strings.Compare(a.ID, b.ID)
	})
}

func ValidDynamicProfileName(value string) bool {
	return dynamicProfileNamePattern.MatchString(value)
}

func ValidDynamicEnvName(value string) bool {
	return dynamicEnvNamePattern.MatchString(value)
}

func ValidDynamicRPS(value float64) bool {
	return value > 0 && value <= 100_000 && !math.IsNaN(value) && !math.IsInf(value, 0)
}

func IsReservedBuiltinEVMChainID(chainID int64) bool {
	switch chainID {
	case 1, 56, 97, 11155111:
		return true
	default:
		return false
	}
}

func validDynamicEnvironment(value string) bool {
	return value == DynamicEnvironmentTestnet || value == DynamicEnvironmentMainnet
}

type DynamicServiceKind int

const (
	DynamicServiceNode DynamicServiceKind = iota
	DynamicServiceIndexer
)

// Literal private addresses still need an explicit deployment override (SSRF).
func ValidateDynamicServiceURL(raw, environment string, allowPrivate bool, kind DynamicServiceKind) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return errors.New("absolute service URL is required")
	}
	if parsed.User != nil || parsed.Fragment != "" || (kind == DynamicServiceIndexer && parsed.RawQuery != "") {
		return errors.New("credentials, fragments, or unsupported query parameters are not allowed")
	}
	scheme := strings.ToLower(parsed.Scheme)
	switch kind {
	case DynamicServiceNode:
		if environment == DynamicEnvironmentMainnet {
			if scheme != "https" {
				return errors.New("mainnet node URL must use HTTPS")
			}
		} else if scheme != "http" && scheme != "https" {
			return errors.New("node URL must use HTTP or HTTPS")
		}
	case DynamicServiceIndexer:
		if environment == DynamicEnvironmentMainnet {
			if scheme != "https" {
				return errors.New("mainnet indexer URL must use HTTPS")
			}
		} else if scheme != "http" && scheme != "https" {
			return errors.New("indexer URL must use HTTP or HTTPS")
		}
	default:
		return errors.New("unknown dynamic EVM service kind")
	}
	if allowPrivate {
		return nil
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return errors.New("local service endpoint requires explicit private-endpoint approval")
	}
	if ip := net.ParseIP(host); ip != nil {
		if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			return errors.New("private or non-global service endpoint requires explicit private-endpoint approval")
		}
	}
	return nil
}

// Never json's text: it quotes the value's characters, and a value pasted here by mistake may be a key.
func catalogRefusal(setting, profiles string, err error) error {
	fault := "is not a JSON array of " + profiles + " profiles with only their known fields"
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		fault = fmt.Sprintf("is not valid JSON (it breaks at byte %d)", syntax.Offset)
	}
	return fmt.Errorf("%s %s: correct it and recreate the api with the new environment", setting, fault)
}

func decodeOptionalStrictJSONArray(raw string, target any) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader([]byte(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values are not allowed")
		}
		return err
	}
	return nil
}
