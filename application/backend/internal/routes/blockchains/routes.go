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
	"reflect"
	"strings"
	"time"

	"fiatless/internal/apiauth"
	"fiatless/internal/apperr"
	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/pkg/blockchains/ethereum/utils/client"
	"fiatless/pkg/blockchains/evm/chainsource"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

var (
	dynamicEVMConfigConflict = errors.New("dynamic EVM configuration conflicts with the existing immutable resource")
	dynamicEVMLimitReached   = errors.New("dynamic EVM network limit reached")
)

const dynamicEVMStagingLock = "fiatless:dynamic-evm-staging"

// Testnet only: mainnet activation stays an audited provisioning operation.
type Handler struct {
	repos            *repositories.Repositories
	provider         *chainsource.ChainIDNetworkProvider
	profiles         *runtimeconfig.DynamicProfileCatalog
	admissionTimeout time.Duration
}

func NewHandler(repos *repositories.Repositories, profiles *runtimeconfig.DynamicProfileCatalog, admissionTimeout time.Duration) *Handler {
	if admissionTimeout <= 0 {
		admissionTimeout = 15 * time.Second
	}
	return &Handler{
		repos: repos, provider: chainsource.NewChainIDNetworkProvider(),
		profiles: profiles, admissionTimeout: admissionTimeout,
	}
}

func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/blockchains/evm/available", apperr.Wrap(h.GetAvailableEVMChains))
	router.Handle("POST /api/v1/blockchains", apperr.Wrap(h.CreateEVMChain))
	router.Handle("POST /api/v1/blockchains/{id}/confirmation-policy",
		apperr.Wrap(h.SetConfirmationPolicy))
}

func (h *Handler) GetAvailableEVMChains(w http.ResponseWriter, r *http.Request) error {
	chains, err := h.provider.GetAvailableChains(r.Context())
	if err != nil {
		return apperr.E(apperr.Internal, "could not list available chains", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, GetAvailableEVMChainsResponse{Chains: chains})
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
	prepared, err := prepareDynamicEVMCreate(*payload, h.profiles)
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
	if err := provisionDynamicEVM(r.Context(), h.repos.DB, prepared, "operator:"+principal.KeyID()); err != nil {
		if errors.Is(err, dynamicEVMConfigConflict) {
			return apperr.E(apperr.Conflict, "Dynamic EVM configuration conflicts with the existing chain", err)
		}
		if errors.Is(err, dynamicEVMLimitReached) {
			return apperr.E(apperr.Conflict, fmt.Sprintf(
				"Dynamic EVM network limit reached: a restart admits at most %d; deactivate one first",
				config.DynamicEVMMaxNetworks), err)
		}
		return apperr.E(apperr.Internal, "Failed to stage dynamic EVM configuration", err)
	}
	return utils.RespondWithJSON(w, http.StatusAccepted, CreateEVMChainResponse{
		ID: prepared.blockchain.ID.String(), Status: "pending_restart", ConfigDigest: prepared.digest,
	})
}

type dynamicEVMCreate struct {
	coin       models.Coin
	chain      models.Chain
	blockchain models.Blockchain
	token      models.Token
	fees       evmoutbound.NetworkPolicy
	digest     string
	node       runtimeconfig.ResolvedDynamicNodeProfile
}

func prepareDynamicEVMCreate(req CreateEVMChainRequestBody, profiles *runtimeconfig.DynamicProfileCatalog) (dynamicEVMCreate, error) {
	req.Name = strings.TrimSpace(req.Name)
	req.Symbol = strings.TrimSpace(req.Symbol)
	req.NativeName = strings.TrimSpace(req.NativeName)
	req.NativeSymbol = strings.TrimSpace(req.NativeSymbol)
	req.SignerProfile = strings.TrimSpace(req.SignerProfile)
	req.NodeProfile = strings.TrimSpace(req.NodeProfile)
	req.IndexerProfile = strings.TrimSpace(req.IndexerProfile)
	if req.ChainID <= 0 || req.Name == "" || req.Symbol == "" ||
		req.NativeName == "" || req.NativeSymbol == "" {
		return dynamicEVMCreate{}, errors.New("positive chain ID and non-blank chain/native names and symbols are required")
	}
	if runtimeconfig.IsReservedBuiltinEVMChainID(req.ChainID) {
		return dynamicEVMCreate{}, errors.New("built-in Ethereum and BSC chain IDs cannot be configured as dynamic EVM networks")
	}
	if req.NativeDecimals == nil || *req.NativeDecimals != 18 ||
		req.Slip44 == nil || *req.Slip44 >= 1<<31 {
		return dynamicEVMCreate{}, errors.New("v1 requires explicit native_decimals=18 and an explicit slip44 below 2^31")
	}
	resolved, err := profiles.Resolve(
		runtimeconfig.DynamicEnvironmentTestnet, req.ChainID,
		req.SignerProfile, req.NodeProfile, req.IndexerProfile,
	)
	if err != nil {
		return dynamicEVMCreate{}, err
	}
	// Validate custody before committing the immutable aggregate; the key never leaves this frame.
	if _, err := wallet.NewBIP44KeyGenerator(
		resolved.Signer.Mnemonic, resolved.Signer.Passphrase,
	).CreatePrivateKey(*req.Slip44, 0, 0, 0); err != nil {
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
		Environment:   runtimeconfig.DynamicEnvironmentTestnet,
		ChainID:       req.ChainID,
		SignerProfile: req.SignerProfile, Slip44: *req.Slip44, NativeDecimals: *req.NativeDecimals,
		NodeProfile: req.NodeProfile, IndexerProfile: req.IndexerProfile,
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
	nativeCoinID := constants.DeriveCoinID(nativeCoinCode)
	chainID := constants.DeriveChainID(chainCode)
	blockchainID := constants.DeriveBlockchainID(chainCode)
	coin := models.Coin{
		ID: nativeCoinID, Code: nativeCoinCode, Name: req.NativeName,
		Symbol: req.NativeSymbol, IsActive: true,
	}
	chain := models.Chain{
		ID: chainID, Code: chainCode, Name: req.Name, Symbol: req.Symbol,
		NativeCoinID: &nativeCoinID, IsActive: true,
	}
	blockchain := models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: req.Name, Symbol: req.Symbol,
		Network: "EVM", ExplorerURL: explorerURL, Meta: &metadata,
	}
	token := models.Token{
		ID: constants.DeriveTokenID(blockchainID, ""), CoinID: nativeCoinID,
		Name: req.NativeName, Symbol: req.NativeSymbol, Type: models.TokenTypeNative,
		Decimals: *req.NativeDecimals, BlockchainID: blockchainID,
	}
	return dynamicEVMCreate{
		coin: coin, chain: chain, blockchain: blockchain, token: token, fees: fees,
		digest: digest, node: resolved.Node,
	}, nil
}

func canonicalExplorerURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if !strings.Contains(raw, "{{tx_id}}") {
		raw = strings.TrimRight(raw, "/") + "/tx/{{tx_id}}"
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return "", errors.New("explorer URL must be empty or an absolute credential-free HTTPS URL")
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

func provisionDynamicEVM(ctx context.Context, db *gorm.DB, prepared dynamicEVMCreate, operator string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// One staging at a time, or two could each see room under the cap.
		if err := tx.Exec(
			"SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", dynamicEVMStagingLock,
		).Error; err != nil {
			return fmt.Errorf("lock dynamic EVM staging: %w", err)
		}
		if err := tx.Exec(
			"SELECT pg_advisory_xact_lock(hashtextextended(?, 0))",
			prepared.chain.Code,
		).Error; err != nil {
			return fmt.Errorf("lock dynamic EVM chain identity: %w", err)
		}
		// A restart admits no dynamic network past the cap, so one more would leave them all out.
		var staged int64
		if err := tx.Raw(`
			SELECT count(*) FROM blockchains
			  JOIN chains ON chains.id = blockchains.chain_id
			 WHERE blockchains.network = 'EVM' AND chains.is_active AND blockchains.id <> ?
		`, prepared.blockchain.ID).Scan(&staged).Error; err != nil {
			return fmt.Errorf("count staged dynamic EVM networks: %w", err)
		}
		if staged >= config.DynamicEVMMaxNetworks {
			return fmt.Errorf("%w: %d are staged", dynamicEVMLimitReached, staged)
		}
		repos := repositories.NewRepositories(tx)
		if err := ensureExactCoin(ctx, repos, prepared.coin); err != nil {
			return err
		}
		if err := ensureExactChain(ctx, repos, prepared.chain); err != nil {
			return err
		}
		if err := ensureExactBlockchain(ctx, repos, prepared.blockchain); err != nil {
			return err
		}
		if err := ensureExactToken(ctx, repos, prepared.token); err != nil {
			return err
		}
		if err := ensureFirstFeePolicy(tx, prepared.blockchain.ID, prepared.fees, operator); err != nil {
			return err
		}
		return repositories.RecordOperatorAudit(tx, operator, "blockchain.stage", "blockchain",
			prepared.blockchain.ID.String(), nil, map[string]any{
				"code": prepared.chain.Code, "name": prepared.blockchain.Name, "symbol": prepared.blockchain.Symbol,
				"config_digest": prepared.digest, "fee_policy": feePolicyAudit(1, prepared.fees),
			})
	})
}

func ensureExactCoin(ctx context.Context, repos *repositories.Repositories, want models.Coin) error {
	got, err := repos.Coin.GetCoin(ctx, &models.Coin{ID: want.ID})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return repos.Coin.AddCoin(ctx, &want)
	}
	if err != nil {
		return err
	}
	if got.Code != want.Code || got.Name != want.Name || got.Symbol != want.Symbol || !got.IsActive {
		return fmt.Errorf("%w: native coin", dynamicEVMConfigConflict)
	}
	return nil
}

func ensureExactChain(ctx context.Context, repos *repositories.Repositories, want models.Chain) error {
	got, err := repos.Chain.GetChain(ctx, &models.Chain{ID: want.ID})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return repos.Chain.AddChain(ctx, &want)
	}
	if err != nil {
		return err
	}
	if got.Code != want.Code || got.Name != want.Name || got.Symbol != want.Symbol ||
		!got.IsActive || got.NativeCoinID == nil || *got.NativeCoinID != *want.NativeCoinID {
		return fmt.Errorf("%w: logical chain", dynamicEVMConfigConflict)
	}
	return nil
}

func ensureExactBlockchain(ctx context.Context, repos *repositories.Repositories, want models.Blockchain) error {
	got, err := repos.Blockchain.GetBlockchainByID(ctx, want.ID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return repos.Blockchain.AddBlockchain(ctx, &want)
	}
	if err != nil {
		return err
	}
	if got.ChainID != want.ChainID || got.Name != want.Name || got.Symbol != want.Symbol ||
		got.Network != want.Network || got.ExplorerURL != want.ExplorerURL ||
		got.Meta == nil || !equalJSON([]byte(*got.Meta), []byte(*want.Meta)) {
		return fmt.Errorf("%w: concrete blockchain", dynamicEVMConfigConflict)
	}
	return nil
}

func equalJSON(left, right []byte) bool {
	var leftValue, rightValue any
	if json.Unmarshal(left, &leftValue) != nil || json.Unmarshal(right, &rightValue) != nil {
		return false
	}
	return reflect.DeepEqual(leftValue, rightValue)
}

// Staging again keeps the network's newest limits only when they are these: its page changes them.
func ensureFirstFeePolicy(tx *gorm.DB, networkID uuid.UUID, policy evmoutbound.NetworkPolicy, operator string) error {
	newest, invalid, err := evmoutbound.NewestPolicies(tx.Statement.Context, tx, []uuid.UUID{networkID})
	if err != nil {
		return err
	}
	if current, ok := newest[networkID]; ok && samePolicy(current.Policy, policy) {
		return nil
	} else if ok || invalid[networkID] != nil {
		return fmt.Errorf("%w: fee policy", dynamicEVMConfigConflict)
	}
	_, err = evmoutbound.WritePolicyRevision(tx, networkID, 0, policy, operator, "staged with the network")
	if errors.Is(err, evmoutbound.ErrPolicyRevisionTaken) {
		return fmt.Errorf("%w: fee policy", dynamicEVMConfigConflict)
	}
	return err
}

func ensureExactToken(ctx context.Context, repos *repositories.Repositories, want models.Token) error {
	got, err := repos.Token.GetToken(ctx, &models.Token{ID: want.ID})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return repos.Token.AddToken(ctx, &want)
	}
	if err != nil {
		return err
	}
	if got.CoinID != want.CoinID || got.BlockchainID != want.BlockchainID ||
		got.Name != want.Name || got.Symbol != want.Symbol || got.Type != want.Type ||
		got.Decimals != want.Decimals || got.ContractAddress != nil {
		return fmt.Errorf("%w: native token", dynamicEVMConfigConflict)
	}
	return nil
}
