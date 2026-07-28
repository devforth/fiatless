package chains

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	evm_wallet "fiatless/internal/wallets/evm"
	"fiatless/pkg/blockchains/ethereum"
	eth_client "fiatless/pkg/blockchains/ethereum/utils/client"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// legacyDynamicEVMMeta remains readable only in non-canonical testnet mode.
// It is decoded strictly and any malformed active row still fails startup.
type legacyDynamicEVMMeta struct {
	ChainID        int64             `json:"chain_id"`
	RPCURL         string            `json:"rpc_url"`
	Variables      map[string]string `json:"variables"`
	Slip44         uint32            `json:"slip44"`
	NativeDecimals *int              `json:"native_decimals"`
	Indexer        *evmIndexerMeta   `json:"indexer"`
}

type resolvedDynamicSigner struct {
	id         string
	mnemonic   string
	passphrase string
}

type dynamicEVMRuntime struct {
	blockchainID   uuid.UUID
	chainID        int64
	provider       string
	rpcURL         string
	rps            float64
	allowPrivate   bool
	nativeDecimals int
	slip44         uint32
	signer         resolvedDynamicSigner
	indexer        evmIndexerMeta
}

type preparedDynamicEVM struct {
	runtime            dynamicEVMRuntime
	rpc                *eth_client.EthereumClient
	manager            *evm_wallet.WalletManager
	mainAddress        string
	mainDerivationPath string
	sweepResolver      *registryEVMSweepSourceSignerResolver
}

func (c *evmChain) addDynamic(d Deps) error {
	ctx := d.Context
	if ctx == nil {
		ctx = context.Background()
	}
	blockchains, err := d.Repos.Blockchain.GetActiveBlockchains(ctx, &models.Blockchain{Network: "EVM"})
	if err != nil {
		return fmt.Errorf("load active dynamic EVM blockchains: %w", err)
	}
	if len(blockchains) == 0 {
		return nil
	}
	maxNetworks := d.DynamicEVMMaxNetworks
	if maxNetworks <= 0 {
		maxNetworks = 32
	}
	if len(blockchains) > maxNetworks {
		return fmt.Errorf("active dynamic EVM network count %d exceeds configured maximum %d", len(blockchains), maxNetworks)
	}
	if err := requireCanonicalEVM(c.cfg.Mode, c.cfg.CanonicalEnabled, true); err != nil {
		return err
	}

	specs, err := c.dynamicEVMSpecs(blockchains)
	if err != nil {
		return err
	}
	prepared := make([]preparedDynamicEVM, 0, len(specs))
	closePrepared := func() {
		for _, item := range prepared {
			item.rpc.Close()
		}
	}
	for _, spec := range specs {
		rpcClient, err := eth_client.NewRestrictedEthereumClient(
			spec.rpcURL, spec.rps, spec.allowPrivate,
		)
		if err != nil {
			closePrepared()
			return fmt.Errorf("create dynamic EVM node client for %s: %w", spec.blockchainID, err)
		}
		prepared = append(prepared, preparedDynamicEVM{runtime: spec, rpc: rpcClient})
	}
	for index := range prepared {
		item := &prepared[index]
		admissionTimeout := d.DynamicEVMAdmissionTimeout
		if admissionTimeout <= 0 {
			admissionTimeout = 15 * time.Second
		}
		preflightCtx, cancel := context.WithTimeout(ctx, admissionTimeout)
		err := runtimeconfig.VerifyRPCChainID(preflightCtx, item.rpc, item.runtime.chainID)
		cancel()
		if err != nil {
			closePrepared()
			return fmt.Errorf("verify dynamic EVM node identity for %s: %w", item.runtime.blockchainID, &dynamicNodeAdmissionError{cause: err})
		}
		ethClient := ethereum.NewEthereum(item.rpc, nil, item.runtime.chainID)
		generator := wallet.NewBIP44KeyGenerator(item.runtime.signer.mnemonic, item.runtime.signer.passphrase)
		item.manager = evm_wallet.NewWalletManager(
			generator, ethClient, d.Repos, item.runtime.blockchainID, item.runtime.slip44,
		)
		// Derive before Init so a malformed signer fails before wallet metadata is
		// written. Signer-binding persistence remains a separate custody gate.
		mainWallet, err := item.manager.GetMainWallet()
		if err != nil {
			closePrepared()
			return fmt.Errorf("derive dynamic EVM main wallet for %s: %w", item.runtime.blockchainID, err)
		}
		item.mainAddress = mainWallet.GetAddress().String()
		item.mainDerivationPath = generator.GetDerivationPath(item.runtime.slip44, 0, 0, 0)
		// Compose the sweep signer HERE, while the resolved secret is still in
		// scope. The publish loop below deliberately drops the mnemonic, so a
		// resolver built later could never derive; keeping the resolver instead
		// of the secret preserves both properties.
		sweepResolver, err := newRegistryEVMSweepSourceSignerResolver(
			item.manager, generator, item.runtime.chainID, item.runtime.slip44)
		if err != nil {
			closePrepared()
			return fmt.Errorf(
				"compose dynamic EVM sweep signer for %s: %w", item.runtime.blockchainID, err)
		}
		item.sweepResolver = sweepResolver
	}
	if err := admitDynamicSignerBindings(ctx, d.DB, c.cfg.Mode, prepared); err != nil {
		closePrepared()
		return err
	}
	for index := range prepared {
		if err := prepared[index].manager.Init(); err != nil {
			closePrepared()
			return fmt.Errorf("initialize dynamic EVM wallet manager for %s: %w", prepared[index].runtime.blockchainID, err)
		}
	}
	// Publish only after every active dynamic network has decoded, resolved,
	// passed node identity, derived its signer, and initialized successfully.
	for _, item := range prepared {
		if err := c.registry.RegisterEVMManager(item.runtime.chainID, item.manager); err != nil {
			closePrepared()
			return fmt.Errorf("register dynamic EVM wallet manager for %s: %w", item.runtime.blockchainID, err)
		}
		c.canonicalRPC[item.runtime.chainID] = item.rpc
		c.dynamicIndexer[item.runtime.chainID] = item.runtime.indexer
		// Retain only non-secret provenance needed after initialization. Resolved
		// mnemonics, passphrases and credential-bearing RPC URLs must not become
		// long-lived application state.
		//
		// slip44 is provenance, not a secret, and the composed sweep resolver
		// travels beside it — so the mnemonic and passphrase stay dropped while
		// a dynamic network can still sweep.
		c.dynamicRuntime[item.runtime.chainID] = dynamicEVMRuntime{
			blockchainID:   item.runtime.blockchainID,
			chainID:        item.runtime.chainID,
			provider:       item.runtime.provider,
			nativeDecimals: item.runtime.nativeDecimals,
			slip44:         item.runtime.slip44,
		}
		c.dynamicSweepResolver[item.runtime.chainID] = item.sweepResolver
	}
	return nil
}

type dynamicNodeAdmissionError struct{ cause error }

func (e *dynamicNodeAdmissionError) Error() string {
	return "dynamic EVM node identity preflight failed"
}

func (e *dynamicNodeAdmissionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func admitDynamicSignerBindings(
	ctx context.Context,
	db *gorm.DB,
	mode config.Mode,
	prepared []preparedDynamicEVM,
) error {
	if db == nil {
		return errors.New("EVM signer admission requires a database")
	}
	if mode != config.ModeTestnet && mode != config.ModeMainnet {
		return fmt.Errorf("EVM signer admission requires mode %q or %q", config.ModeTestnet, config.ModeMainnet)
	}
	ordered := append([]preparedDynamicEVM(nil), prepared...)
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].runtime.blockchainID.String() < ordered[j].runtime.blockchainID.String()
	})
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Serialize replicas in deterministic order. A second process waits for
		// the first transaction and then observes/replays its exact binding instead
		// of racing a unique insert or deadlocking on a different network order.
		for _, item := range ordered {
			if item.runtime.blockchainID == uuid.Nil {
				return errors.New("EVM signer binding requires a blockchain ID")
			}
			if err := tx.Exec(
				"SELECT pg_advisory_xact_lock(hashtextextended(?, 0))",
				"dynamic-evm-signer:"+item.runtime.blockchainID.String(),
			).Error; err != nil {
				return fmt.Errorf("lock EVM signer binding for %s: %w", item.runtime.blockchainID, err)
			}
		}
		var databaseNow time.Time
		if err := tx.Raw("SELECT CURRENT_TIMESTAMP").Scan(&databaseNow).Error; err != nil {
			return fmt.Errorf("read database time for EVM signer admission: %w", err)
		}
		databaseNow = databaseNow.UTC()

		for _, item := range ordered {
			if err := validateWalletNamespace(
				tx, item.runtime.blockchainID, item.mainAddress, item.mainDerivationPath,
			); err != nil {
				return err
			}
			var binding models.ChainSignerBinding
			err := tx.First(&binding, "blockchain_id = ?", item.runtime.blockchainID).Error
			if err == nil {
				if binding.SignerProfile != item.runtime.signer.id ||
					binding.DerivationScheme != "bip44" ||
					binding.CoinType != int64(item.runtime.slip44) ||
					binding.MainAddress != item.mainAddress ||
					binding.MainDerivationPath != item.mainDerivationPath {
					return fmt.Errorf("EVM blockchain %s signer binding differs from configured custody identity", item.runtime.blockchainID)
				}
				if binding.ActivatedAt.After(databaseNow) {
					return fmt.Errorf("EVM blockchain %s signer binding is not active yet", item.runtime.blockchainID)
				}
				continue
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("load EVM signer binding for %s: %w", item.runtime.blockchainID, err)
			}
			if mode == config.ModeMainnet {
				return fmt.Errorf("EVM blockchain %s requires an explicitly provisioned mainnet signer binding", item.runtime.blockchainID)
			}
			binding = models.ChainSignerBinding{
				BlockchainID:     item.runtime.blockchainID,
				SignerProfile:    item.runtime.signer.id,
				DerivationScheme: "bip44", CoinType: int64(item.runtime.slip44),
				MainAddress: item.mainAddress, MainDerivationPath: item.mainDerivationPath,
				ActivatedAt: databaseNow, CreatedBy: "application:testnet-auto",
				ChangeReason: "initial EVM custody binding", CreatedAt: databaseNow,
			}
			if err := tx.Create(&binding).Error; err != nil {
				return fmt.Errorf("create EVM signer binding for %s: %w", item.runtime.blockchainID, err)
			}
		}
		return nil
	})
}

func validateWalletNamespace(
	tx *gorm.DB,
	blockchainID uuid.UUID,
	mainAddress, mainPath string,
) error {
	var metas []struct {
		ID         uuid.UUID `gorm:"column:id"`
		MainWallet string    `gorm:"column:main_wallet"`
	}
	if err := tx.Raw(
		"SELECT id, main_wallet FROM wallet_meta WHERE blockchain_id = ? ORDER BY id",
		blockchainID,
	).Scan(&metas).Error; err != nil {
		return fmt.Errorf("inspect EVM wallet namespace for %s: %w", blockchainID, err)
	}
	if len(metas) > 1 || (len(metas) == 1 && metas[0].MainWallet != mainAddress) {
		return fmt.Errorf("EVM blockchain %s has a conflicting wallet custody namespace", blockchainID)
	}
	if len(metas) == 0 {
		return nil
	}
	var mainWallets []struct {
		Address        string `gorm:"column:address"`
		Index          int64  `gorm:"column:index"`
		DerivationPath string `gorm:"column:derivation_path"`
	}
	if err := tx.Raw(
		"SELECT address, index, derivation_path FROM wallets WHERE meta_id = ? AND index = 0 ORDER BY id",
		metas[0].ID,
	).Scan(&mainWallets).Error; err != nil {
		return fmt.Errorf("inspect EVM main-wallet record for %s: %w", blockchainID, err)
	}
	if len(mainWallets) > 1 ||
		(len(mainWallets) == 1 && (mainWallets[0].Address != mainAddress ||
			mainWallets[0].Index != 0 || mainWallets[0].DerivationPath != mainPath)) {
		return fmt.Errorf("EVM blockchain %s has a conflicting index-0 wallet", blockchainID)
	}
	return nil
}

func (c *evmChain) dynamicEVMSpecs(blockchains []*models.Blockchain) ([]dynamicEVMRuntime, error) {
	strict := c.cfg.Mode == config.ModeMainnet || c.cfg.CanonicalEnabled
	profiles := c.deps.DynamicEVMProfiles
	existing := c.registry.GetEVMManagers()
	seenChainIDs := make(map[int64]struct{}, len(existing)+len(blockchains))
	seenBlockchainIDs := make(map[uuid.UUID]struct{}, len(existing)+len(blockchains))
	for chainID, manager := range existing {
		seenChainIDs[chainID] = struct{}{}
		seenBlockchainIDs[manager.GetBlockchainID()] = struct{}{}
	}

	sorted := append([]*models.Blockchain(nil), blockchains...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i] == nil {
			return false
		}
		if sorted[j] == nil {
			return true
		}
		return sorted[i].ID.String() < sorted[j].ID.String()
	})
	out := make([]dynamicEVMRuntime, 0, len(sorted))
	for _, blockchain := range sorted {
		spec, err := c.decodeDynamicEVMSpec(blockchain, profiles, strict)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seenChainIDs[spec.chainID]; duplicate {
			return nil, fmt.Errorf("dynamic EVM chain ID %d collides with another enabled EVM network", spec.chainID)
		}
		if _, duplicate := seenBlockchainIDs[spec.blockchainID]; duplicate {
			return nil, fmt.Errorf("dynamic EVM blockchain %s is duplicated", spec.blockchainID)
		}
		seenChainIDs[spec.chainID] = struct{}{}
		seenBlockchainIDs[spec.blockchainID] = struct{}{}
		out = append(out, spec)
	}
	return out, nil
}

func (c *evmChain) decodeDynamicEVMSpec(
	blockchain *models.Blockchain,
	profiles *runtimeconfig.DynamicProfileCatalog,
	strict bool,
) (dynamicEVMRuntime, error) {
	if blockchain == nil || blockchain.ID == uuid.Nil || blockchain.Meta == nil {
		return dynamicEVMRuntime{}, errors.New("active dynamic EVM blockchain requires identity and metadata")
	}
	raw := []byte(*blockchain.Meta)
	versioned, err := hasDynamicEVMSchemaVersion(raw)
	if err != nil {
		return dynamicEVMRuntime{}, fmt.Errorf("inspect dynamic EVM metadata for %s: %w", blockchain.ID, err)
	}
	if strict || versioned {
		var meta runtimeconfig.DynamicEVMMetaV1
		if err := decodeStrictJSON(raw, &meta); err != nil {
			return dynamicEVMRuntime{}, fmt.Errorf("decode dynamic EVM metadata v1 for %s: %w", blockchain.ID, err)
		}
		if err := requireDynamicEVMFields(
			raw, "schema_version", "environment", "chain_id", "signer_profile",
			"node_profile", "indexer_profile", "slip44", "native_decimals",
		); err != nil {
			return dynamicEVMRuntime{}, fmt.Errorf("decode dynamic EVM metadata v1 for %s: %w", blockchain.ID, err)
		}
		return c.validateDynamicEVMMetaV1(blockchain, meta, profiles)
	}
	var legacy legacyDynamicEVMMeta
	if err := decodeStrictJSON(raw, &legacy); err != nil {
		return dynamicEVMRuntime{}, fmt.Errorf("decode legacy dynamic EVM metadata for %s: %w", blockchain.ID, err)
	}
	return c.validateLegacyDynamicEVMMeta(blockchain, legacy)
}

func requireDynamicEVMFields(raw []byte, fields ...string) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return err
	}
	for _, field := range fields {
		if _, present := object[field]; !present {
			return fmt.Errorf("required field %q is missing", field)
		}
	}
	return nil
}

func hasDynamicEVMSchemaVersion(raw []byte) (bool, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return false, err
	}
	_, versioned := envelope["schema_version"]
	return versioned, nil
}

func (c *evmChain) validateDynamicEVMMetaV1(
	blockchain *models.Blockchain,
	meta runtimeconfig.DynamicEVMMetaV1,
	profiles *runtimeconfig.DynamicProfileCatalog,
) (dynamicEVMRuntime, error) {
	if meta.SchemaVersion != runtimeconfig.DynamicEVMSchemaVersion {
		return dynamicEVMRuntime{}, fmt.Errorf("dynamic EVM blockchain %s requires schema_version %d", blockchain.ID, runtimeconfig.DynamicEVMSchemaVersion)
	}
	if meta.Environment != string(c.cfg.Mode) {
		return dynamicEVMRuntime{}, fmt.Errorf(
			"dynamic EVM blockchain %s environment %q differs from process mode %q",
			blockchain.ID, meta.Environment, c.cfg.Mode,
		)
	}
	if err := validateDynamicIdentity(blockchain, meta.ChainID); err != nil {
		return dynamicEVMRuntime{}, err
	}
	resolved, err := profiles.Resolve(
		meta.Environment, meta.ChainID, meta.SignerProfile, meta.NodeProfile, meta.IndexerProfile,
	)
	if err != nil {
		return dynamicEVMRuntime{}, fmt.Errorf("dynamic EVM blockchain %s profile admission failed: %w", blockchain.ID, err)
	}
	// The legacy EVM manager/parser/outbound surface still represents native
	// units with 18 decimals. Until that surface is removed or parameterized,
	// admitting any other value would split money interpretation between lanes.
	if meta.NativeDecimals != 18 {
		return dynamicEVMRuntime{}, fmt.Errorf("dynamic EVM blockchain %s requires native_decimals=18 in v1", blockchain.ID)
	}
	if meta.Slip44 >= 1<<31 {
		return dynamicEVMRuntime{}, fmt.Errorf("dynamic EVM blockchain %s slip44 must be below 2^31", blockchain.ID)
	}
	return dynamicEVMRuntime{
		blockchainID: blockchain.ID, chainID: meta.ChainID, provider: resolved.Node.Provider,
		rpcURL: resolved.Node.RPCURL, rps: resolved.Node.RPS, nativeDecimals: meta.NativeDecimals,
		allowPrivate: resolved.Node.AllowPrivate, slip44: meta.Slip44,
		signer: resolvedDynamicSigner{
			id: resolved.Signer.ID, mnemonic: resolved.Signer.Mnemonic, passphrase: resolved.Signer.Passphrase,
		},
		indexer: evmIndexerMeta{
			Enabled: true, Provider: resolved.Indexer.Provider, BaseURL: resolved.Indexer.BaseURL,
			APIKeyEnv: resolved.Indexer.APIKeyEnv, RPS: resolved.Indexer.RPS,
			AllowPrivate: resolved.Indexer.AllowPrivate,
		},
	}, nil
}

func (c *evmChain) validateLegacyDynamicEVMMeta(
	blockchain *models.Blockchain,
	meta legacyDynamicEVMMeta,
) (dynamicEVMRuntime, error) {
	if err := validateDynamicIdentity(blockchain, meta.ChainID); err != nil {
		return dynamicEVMRuntime{}, err
	}
	if strings.TrimSpace(c.cfg.EthereumMnemonic) == "" {
		return dynamicEVMRuntime{}, fmt.Errorf("legacy dynamic EVM blockchain %s requires the testnet Ethereum signer", blockchain.ID)
	}
	if err := runtimeconfig.ValidateDynamicServiceURL(
		meta.RPCURL, runtimeconfig.DynamicEnvironmentTestnet,
		c.deps.DynamicEVMAllowPrivateRPC, runtimeconfig.DynamicServiceNode,
	); err != nil {
		return dynamicEVMRuntime{}, fmt.Errorf("legacy dynamic EVM blockchain %s node RPC endpoint is unsafe: %w", blockchain.ID, err)
	}
	decimals := 18
	if meta.NativeDecimals != nil {
		decimals = *meta.NativeDecimals
	}
	if decimals != dynamicEVMV1NativeDecimals {
		return dynamicEVMRuntime{}, fmt.Errorf("legacy dynamic EVM blockchain %s requires native_decimals=18 in v1", blockchain.ID)
	}
	slip44 := meta.Slip44
	if slip44 == 0 {
		slip44 = utils.EthereumCoinType
	}
	indexer := evmIndexerMeta{}
	if meta.Indexer != nil {
		return dynamicEVMRuntime{}, fmt.Errorf("legacy dynamic EVM blockchain %s cannot select an indexer or environment secret; migrate to metadata v1 profiles", blockchain.ID)
	}
	if !runtimeconfig.ValidDynamicRPS(c.cfg.DynamicEVMRPS) {
		return dynamicEVMRuntime{}, errors.New("DYNAMIC_EVM_RPS must be finite and between 0 and 100000")
	}
	indexer.AllowPrivate = c.deps.DynamicEVMAllowPrivateRPC
	return dynamicEVMRuntime{
		blockchainID: blockchain.ID, chainID: meta.ChainID,
		provider: "legacy-" + fmt.Sprint(meta.ChainID), rpcURL: meta.RPCURL,
		rps: c.cfg.DynamicEVMRPS, allowPrivate: c.deps.DynamicEVMAllowPrivateRPC,
		nativeDecimals: decimals, slip44: slip44,
		signer: resolvedDynamicSigner{
			id: "legacy-ethereum", mnemonic: c.cfg.EthereumMnemonic, passphrase: c.cfg.EthereumPassphrase,
		},
		indexer: indexer,
	}, nil
}

func validateDynamicIdentity(blockchain *models.Blockchain, chainID int64) error {
	if chainID <= 0 {
		return fmt.Errorf("dynamic EVM blockchain %s requires a positive integral chain_id", blockchain.ID)
	}
	if runtimeconfig.IsReservedBuiltinEVMChainID(chainID) {
		return fmt.Errorf("dynamic EVM chain ID %d is reserved for a built-in Ethereum or BSC network", chainID)
	}
	code := fmt.Sprintf("evm-%d", chainID)
	if blockchain.ID != constants.DeriveBlockchainID(code) {
		return fmt.Errorf("dynamic EVM blockchain %s does not match chain_id %d", blockchain.ID, chainID)
	}
	wantChainID := constants.DeriveChainID(code)
	if blockchain.ChainID != wantChainID || blockchain.Chain.ID != wantChainID ||
		blockchain.Chain.Code != code || !blockchain.Chain.IsActive {
		return fmt.Errorf("dynamic EVM blockchain %s has an inconsistent active chain parent", blockchain.ID)
	}
	wantCoinID := constants.DeriveCoinID(code + "-native")
	if blockchain.Chain.NativeCoinID == nil || *blockchain.Chain.NativeCoinID != wantCoinID {
		return fmt.Errorf("dynamic EVM blockchain %s has an inconsistent native coin binding", blockchain.ID)
	}
	return nil
}

func decodeStrictJSON(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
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
