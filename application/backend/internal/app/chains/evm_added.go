package chains

import (
	"cmp"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/ops"
)

const (
	defaultAddedRPS = 10
	maximumAddedRPS = 100_000
)

// One setting adds a network that is not built in; its others start with the same EVM_<chain id>_.
var addedNodeSetting = regexp.MustCompile(`^EVM_(.*)_NODE_URL$`)

// The networks the environment adds, by chain id, a misconfigured one with its reason; and each setting that names none.
func (c *evmChain) addedNetworks() ([]evmSpec, []error) {
	var specs []evmSpec
	var misnamed []error
	for _, entry := range os.Environ() {
		setting, _, _ := strings.Cut(entry, "=")
		match := addedNodeSetting.FindStringSubmatch(setting)
		if match == nil {
			continue
		}
		chainID, err := strconv.ParseInt(match[1], 10, 64)
		switch {
		// Plain digits alone, so two settings never name one network.
		case err != nil || chainID <= 0 || strconv.FormatInt(chainID, 10) != match[1]:
			misnamed = append(misnamed, fmt.Errorf("%s names no network: a chain id in plain digits goes between EVM_ "+
				"and _NODE_URL, as in EVM_8453_NODE_URL; rename it and recreate the api with the new environment", setting))
		case isBuiltinEVM(chainID):
			misnamed = append(misnamed, fmt.Errorf("%s: chain %d is built in; set %s instead and recreate the api with "+
				"the new environment", setting, chainID, builtinNodeSetting(chainID)))
		default:
			specs = append(specs, c.addedSpec(chainID, setting))
		}
	}
	slices.SortFunc(specs, func(a, b evmSpec) int { return cmp.Compare(a.chainID, b.chainID) })
	slices.SortFunc(misnamed, func(a, b error) int { return cmp.Compare(a.Error(), b.Error()) })
	return specs, misnamed
}

func (c *evmChain) addedSpec(chainID int64, nodeSetting string) evmSpec {
	code := fmt.Sprintf("evm-%d", chainID)
	prefix := fmt.Sprintf("EVM_%d_", chainID)
	spec := evmSpec{
		name: code, chainID: chainID, blockchainID: chainids.DeriveBlockchainID(code),
		nodeSetting: nodeSetting, nodeURL: os.Getenv(nodeSetting), rps: defaultAddedRPS,
		seed: c.ethereumSeed(), signerProfile: ethereumEnvSignerProfile,
		title:       strings.TrimSpace(os.Getenv(prefix + "NAME")),
		symbol:      strings.TrimSpace(os.Getenv(prefix + "SYMBOL")),
		explorerURL: strings.TrimSpace(os.Getenv(prefix + "EXPLORER_URL")),
	}
	spec.fees, spec.err = addedFees(prefix)
	// An unset one is judged as the code, which passes.
	if !ops.PrintableText(cmp.Or(spec.title, code)) || !ops.PrintableText(cmp.Or(spec.symbol, code)) || len(spec.symbol) > 50 {
		spec.err = fmt.Errorf("%sNAME takes up to 200 printable characters and %sSYMBOL up to 50", prefix, prefix)
	}
	if spec.explorerURL != "" && !isExplorerURL(spec.explorerURL) {
		spec.err = fmt.Errorf("%sEXPLORER_URL must be an https:// URL with {{tx_id}} once, where a transaction's hash "+
			"goes, as in https://basescan.org/tx/{{tx_id}}", prefix)
	}
	if rps := os.Getenv(prefix + "RPS"); rps != "" {
		var err error
		if spec.rps, err = strconv.ParseFloat(rps, 64); err != nil || !(spec.rps > 0 && spec.rps <= maximumAddedRPS) {
			spec.err = fmt.Errorf("%sRPS must be a number above 0 and at most %d", prefix, maximumAddedRPS)
		}
	}
	if spec.err != nil {
		spec.err = fmt.Errorf("%w; correct it and recreate the api with the new environment", spec.err)
	}
	return spec
}

// What the console makes a link of; https alone, so mainnet's rule for URLs (nodeTransportGate) holds too.
func isExplorerURL(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && parsed.Scheme == "https" && parsed.Hostname() != "" && parsed.User == nil &&
		ops.PrintableText(raw) && strings.Count(raw, "{{tx_id}}") == 1
}

// The first fee policy's three ceilings; nil when none is set, and the network then only receives.
func addedFees(prefix string) (*evmoutbound.NetworkPolicy, error) {
	gas, perGas, total := os.Getenv(prefix+"MAXIMUM_GAS_LIMIT"), os.Getenv(prefix+"MAXIMUM_FEE_PER_GAS_ATOMIC"),
		os.Getenv(prefix+"MAXIMUM_TOTAL_FEE_ATOMIC")
	if gas == "" && perGas == "" && total == "" {
		return nil, nil
	}
	// Zero, which is refused, for what is no number.
	gasLimit, _ := strconv.ParseUint(gas, 10, 64)
	policy, err := evmoutbound.CeilingsPolicy(gasLimit, perGas, total)
	if err != nil {
		return nil, fmt.Errorf("%sMAXIMUM_*: %w; set all three fee limits or none", prefix, err)
	}
	return &policy, nil
}

func builtinNodeSetting(chainID int64) string {
	if isBSC(chainID) {
		return bscNodeSetting
	}
	return ethereumNodeSetting
}
