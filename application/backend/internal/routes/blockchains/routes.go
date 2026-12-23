package blockchains

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/apperr"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/client"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/evm/chainsource"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	evmprovisioning "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/jsonresponse"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes"

	"gorm.io/datatypes"
)

type Handler struct {
	repos            *repositories.Repositories
	provider         *chainsource.ChainIDNetworkProvider
	profiles         *runtimeconfig.DynamicProfileCatalog
	admissionTimeout time.Duration
	// The process mode: a console-added network's profiles and stored metadata name it.
	environment string
}

func NewHandler(
	repos *repositories.Repositories, profiles *runtimeconfig.DynamicProfileCatalog, admissionTimeout time.Duration,
	mode config.Mode,
) *Handler {
	if admissionTimeout <= 0 {
		admissionTimeout = 15 * time.Second
	}
	return &Handler{
		repos: repos, provider: chainsource.NewChainIDNetworkProvider(),
		profiles: profiles, admissionTimeout: admissionTimeout, environment: string(mode),
	}
}

func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/networks/evm/available", apperr.Wrap(h.GetAvailableEVMChains))
	router.Handle("POST /api/v1/networks", apperr.Wrap(h.CreateEVMChain))
}

// A network's confirmation count is an operator's to change.
func (h *Handler) RegisterConfirmationPolicy(router *routes.Router) {
	router.Handle("POST /api/v1/networks/{network_id}/confirmation-policy",
		apperr.Wrap(h.SetConfirmationPolicy))
}

func (h *Handler) GetAvailableEVMChains(w http.ResponseWriter, r *http.Request) error {
	chains, err := h.provider.GetAvailableChains(r.Context())
	if err != nil {
		return apperr.E(apperr.Internal, "could not list available chains", err)
	}
	return jsonresponse.RespondWithJSON(w, http.StatusOK, GetAvailableEVMChainsResponse{Chains: chains})
}

// Takes profile references, never secret values; the network loads only at the next restart.
func (h *Handler) CreateEVMChain(w http.ResponseWriter, r *http.Request) error {
	principal, ok := apiauth.PrincipalFromContext(r.Context())
	if !ok {
		return apperr.E(apperr.Unauthorized, "unauthorized", nil)
	}
	var payload *CreateEVMChainRequestBody
	if err := routes.DecodeJSON(r, &payload); err != nil {
		return err
	}
	if payload == nil {
		return apperr.E(apperr.Invalid, "Invalid request body", nil)
	}
	if h == nil || h.repos == nil || h.repos.DB == nil {
		return apperr.E(apperr.Internal, "Dynamic EVM configuration store is unavailable", nil)
	}
	prepared, err := prepareDynamicEVMCreate(*payload, h.profiles, h.environment)
	if err != nil {
		// Public cause on purpose: this path is secret-free, pinned by TestPrepareDynamicEVMCreateRejectsInvalidAndIncompatibleProfiles.
		return apperr.E(apperr.Invalid, "Invalid dynamic EVM configuration: "+err.Error(), err)
	}
	preflightCtx, cancel := context.WithTimeout(r.Context(), h.admissionTimeout)
	defer cancel()
	if err := verifyDynamicEVMNode(preflightCtx, prepared.node, payload.ChainID); err != nil {
		// The RPC cause can carry the endpoint URL, so it stays in the log.
		return apperr.E(apperr.Invalid, fmt.Sprintf(
			"Dynamic EVM node preflight failed: node profile %q did not report chain ID %d within %s",
			prepared.node.ID, payload.ChainID, h.admissionTimeout,
		), err)
	}
	if err := evmprovisioning.StageDynamic(r.Context(), h.repos.DB, prepared.DynamicNetwork,
		"operator:"+principal.KeyID()); err != nil {
		if errors.Is(err, evmprovisioning.ErrDynamicConflict) {
			return apperr.E(apperr.Conflict, "Dynamic EVM configuration conflicts with the existing chain", err)
		}
		if errors.Is(err, evmprovisioning.ErrDynamicLimitReached) {
			return apperr.E(apperr.Conflict, fmt.Sprintf(
				"Dynamic EVM network limit reached: a restart admits at most %d; deactivate one first",
				config.DynamicEVMMaxNetworks), err)
		}
		return apperr.E(apperr.Internal, "Failed to stage dynamic EVM configuration", err)
	}
	return jsonresponse.RespondWithJSON(w, http.StatusAccepted, CreateEVMChainResponse{
		ID: prepared.Blockchain.ID.String(), Status: "pending_restart", ConfigDigest: prepared.Digest,
	})
}

type dynamicEVMCreate struct {
	evmprovisioning.DynamicNetwork
	node runtimeconfig.ResolvedDynamicNodeProfile
}

func prepareDynamicEVMCreate(
	req CreateEVMChainRequestBody, profiles *runtimeconfig.DynamicProfileCatalog, environment string,
) (dynamicEVMCreate, error) {
	req.Name = strings.TrimSpace(req.Name)
	req.Symbol = strings.TrimSpace(req.Symbol)
	req.NativeName = strings.TrimSpace(req.NativeName)
	req.NativeSymbol = strings.TrimSpace(req.NativeSymbol)
	req.SignerProfile = strings.TrimSpace(req.SignerProfile)
	req.NodeProfile = strings.TrimSpace(req.NodeProfile)
	if req.ChainID <= 0 || req.Name == "" || req.Symbol == "" ||
		req.NativeName == "" || req.NativeSymbol == "" {
		return dynamicEVMCreate{}, errors.New("positive chain ID and non-blank chain/native names and symbols are required")
	}
	// The coin and network columns' lengths, and the coin door's rule for text a reader is shown.
	for _, text := range []struct {
		field, value string
		maxLength    int
	}{{"name", req.Name, 255}, {"symbol", req.Symbol, 50}, {"native_name", req.NativeName, 255},
		{"native_symbol", req.NativeSymbol, 50}} {
		if routes.PlainValue(text.value, text.maxLength) != nil {
			return dynamicEVMCreate{}, fmt.Errorf("%s must be 1-%d characters, none a control, format, separator "+
				"or replacement character", text.field, text.maxLength)
		}
	}
	if runtimeconfig.IsReservedBuiltinEVMChainID(req.ChainID) {
		return dynamicEVMCreate{}, errors.New("built-in Ethereum and BSC chain IDs cannot be configured as dynamic EVM networks")
	}
	if req.NativeDecimals == nil || *req.NativeDecimals != 18 ||
		req.Slip44 == nil || *req.Slip44 >= 1<<31 {
		return dynamicEVMCreate{}, errors.New("v1 requires explicit native_decimals=18 and an explicit slip44 below 2^31")
	}
	resolved, err := profiles.Resolve(environment, req.ChainID, req.SignerProfile, req.NodeProfile)
	if err != nil {
		return dynamicEVMCreate{}, err
	}
	// Validate custody before committing the immutable aggregate.
	if err := evmprovisioning.CheckDynamicSigner(resolved.Signer, *req.Slip44); err != nil {
		return dynamicEVMCreate{}, fmt.Errorf("derive selected dynamic EVM signer profile: %w", err)
	}
	explorerURL, err := canonicalExplorerURL(req.ExplorerURL)
	if err != nil {
		return dynamicEVMCreate{}, err
	}
	fees, err := ceilingsPolicy(req.MaximumGasLimit, req.MaximumFeePerGasAtomic, req.MaximumTotalFeeAtomic)
	if err != nil {
		return dynamicEVMCreate{}, err
	}

	meta := runtimeconfig.DynamicEVMMetaV1{
		SchemaVersion: runtimeconfig.DynamicEVMSchemaVersion,
		Environment:   environment,
		ChainID:       req.ChainID,
		SignerProfile: req.SignerProfile, Slip44: *req.Slip44, NativeDecimals: *req.NativeDecimals,
		NodeProfile: req.NodeProfile,
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return dynamicEVMCreate{}, fmt.Errorf("marshal canonical dynamic EVM metadata: %w", err)
	}
	metadata := datatypes.JSON(metaBytes)
	digestBytes := sha256.Sum256(metaBytes)
	digest := hex.EncodeToString(digestBytes[:])

	chainCode := fmt.Sprintf("evm-%d", req.ChainID)
	nativeCoinCode := chainCode + "-native"
	nativeCoinID := chainids.DeriveCoinID(nativeCoinCode)
	chainID := chainids.DeriveChainID(chainCode)
	blockchainID := chainids.DeriveBlockchainID(chainCode)
	coin := models.Coin{
		ID: nativeCoinID, Code: nativeCoinCode, Name: req.NativeName,
		Symbol: req.NativeSymbol,
	}
	chain := models.Chain{
		ID: chainID, Code: chainCode, Name: req.Name, Symbol: req.Symbol,
		NativeCoinID: &nativeCoinID, IsActive: true,
	}
	blockchain := models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: req.Name, Symbol: req.Symbol,
		Network: "EVM", ExplorerURL: explorerURL, Meta: &metadata,
	}
	return dynamicEVMCreate{
		Coin: coin, Chain: chain, Blockchain: blockchain, Fees: fees, Digest: digest,
		node: resolved.Node,
	}, nil
}

func canonicalExplorerURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if routes.PlainValue(raw, 2048) != nil {
		return "", errors.New("explorer URL must be at most 2048 characters, none a control, format, separator or " +
			"replacement character")
	}
	if !strings.Contains(raw, "{{tx_id}}") {
		raw = strings.TrimRight(raw, "/") + "/tx/{{tx_id}}"
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return "", errors.New("explorer URL must be empty or an absolute credential-free HTTPS URL")
	}
	// As a webhook URL's: a look-alike letter names another site to whoever reads the link.
	if strings.ContainsFunc(parsed.Hostname(), func(r rune) bool { return r > unicode.MaxASCII }) {
		return "", errors.New("explorer URL host must be ASCII; write an internationalized name in its xn-- form")
	}
	if port := parsed.Port(); port != "" {
		if number, err := strconv.ParseUint(port, 10, 16); err != nil || number == 0 {
			return "", errors.New("explorer URL port must be 1 to 65535")
		}
	}
	return raw, nil
}

func verifyDynamicEVMNode(ctx context.Context, node runtimeconfig.ResolvedDynamicNodeProfile, chainID int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rpc, err := client.NewRestrictedEthereumClient(node.RPCURL, node.RPS, node.AllowPrivate)
	if err != nil {
		return fmt.Errorf("create selected dynamic EVM node client: %w", err)
	}
	defer rpc.Close()
	if err := runtimeconfig.VerifyRPCChainID(ctx, rpc, chainID); err != nil {
		return fmt.Errorf("verify selected dynamic EVM node identity: %w", &dynamicNodePreflightError{cause: err})
	}
	return nil
}

type dynamicNodePreflightError struct{ cause error }

func (e *dynamicNodePreflightError) Error() string {
	return "dynamic EVM RPC preflight failed"
}

func (e *dynamicNodePreflightError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}
