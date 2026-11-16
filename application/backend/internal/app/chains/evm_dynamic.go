package chains

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/dbclock"
	"fiatless/internal/models"
	evm_wallet "fiatless/internal/wallets/evm"
	"fiatless/pkg/blockchains/ethereum"
	eth_client "fiatless/pkg/blockchains/ethereum/utils/client"
	"fiatless/pkg/wallet"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type resolvedDynamicSigner struct {
	id         string
	mnemonic   string
	passphrase string
}

type dynamicEVMRuntime struct {
	blockchainID   uuid.UUID
	chainID        int64
	provider       string
	nodeProfile    string
	rpcURL         string
	rps            float64
	allowPrivate   bool
	nativeDecimals int
	slip44         uint32
	prefetchDepth  int
	signer         resolvedDynamicSigner
	indexer        evmIndexerMeta
}

type preparedDynamicEVM struct {
	runtime            dynamicEVMRuntime
	mainAddress        string
	mainDerivationPath string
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
	if err := requireCanonicalEVM(c.cfg.CanonicalEnabled, true); err != nil {
		return err
	}
	maxNetworks := d.DynamicEVMMaxNetworks
	if maxNetworks <= 0 {
		maxNetworks = 32
	}
	if len(blockchains) > maxNetworks {
		// Which rows to admit would be arbitrary, so none is; the built-in networks still compose.
		err := fmt.Errorf("active dynamic EVM network count %d exceeds configured maximum %d", len(blockchains), maxNetworks)
		for _, blockchain := range blockchains {
			c.leaveOutDynamic(dynamicRowChainID(blockchain), err)
		}
		return nil
	}
	for _, spec := range c.dynamicEVMSpecs(blockchains) {
		if err := c.admitDynamic(ctx, d, spec); err != nil {
			c.leaveOutDynamic(spec.chainID, err)
		}
	}
	return nil
}

// Publishes a network only after it passed every check; a failure leaves out that network alone.
func (c *evmChain) admitDynamic(ctx context.Context, d Deps, spec dynamicEVMRuntime) error {
	rpcClient, err := eth_client.NewRestrictedEthereumClient(spec.rpcURL, spec.rps, spec.allowPrivate)
	if err != nil {
		return fmt.Errorf("create dynamic EVM node client for %s: %w", spec.blockchainID, err)
	}
	published := false
	defer func() {
		if !published {
			rpcClient.Close()
		}
	}()
	admissionTimeout := d.DynamicEVMAdmissionTimeout
	if admissionTimeout <= 0 {
		admissionTimeout = 15 * time.Second
	}
	preflightCtx, cancel := context.WithTimeout(ctx, admissionTimeout)
	err = runtimeconfig.VerifyRPCChainID(preflightCtx, rpcClient, spec.chainID)
	cancel()
	if err != nil {
		// Before any custody write.
		return fmt.Errorf("verify dynamic EVM node identity for %s: %w",
			spec.blockchainID, &dynamicNodeAdmissionError{cause: err})
	}
	generator := wallet.NewBIP44KeyGenerator(spec.signer.mnemonic, spec.signer.passphrase)
	manager := evm_wallet.NewWalletManager(
		generator, ethereum.NewEthereum(rpcClient, spec.chainID), d.Repos, spec.blockchainID, spec.slip44,
	)
	// Derive before Init so a malformed signer fails before wallet metadata is written.
	mainWallet, err := manager.GetMainWallet()
	if err != nil {
		return fmt.Errorf("derive dynamic EVM main wallet for %s: %w", spec.blockchainID, err)
	}
	// Composed here while the secret is in scope: the published runtime keeps no mnemonic.
	sweepResolver, err := newRegistryEVMSweepSourceSignerResolver(manager, generator, spec.chainID, spec.slip44)
	if err != nil {
		return fmt.Errorf("compose dynamic EVM sweep signer for %s: %w", spec.blockchainID, err)
	}
	if err := admitDynamicSignerBindings(ctx, d.DB, c.cfg.Mode, []preparedDynamicEVM{{
		runtime:            spec,
		mainAddress:        mainWallet.GetAddress().String(),
		mainDerivationPath: generator.GetDerivationPath(spec.slip44, 0, 0, 0),
	}}); err != nil {
		return err
	}
	if err := manager.Init(); err != nil {
		return fmt.Errorf("initialize dynamic EVM wallet manager for %s: %w", spec.blockchainID, err)
	}
	if err := c.registry.RegisterEVMManager(spec.chainID, manager); err != nil {
		return fmt.Errorf("register dynamic EVM wallet manager for %s: %w", spec.blockchainID, err)
	}
	published = true
	c.canonicalRPC[spec.chainID] = rpcClient
	c.dynamicIndexer[spec.chainID] = spec.indexer
	// Retain only non-secret provenance: no mnemonics, passphrases or credential-bearing RPC URLs.
	c.dynamicRuntime[spec.chainID] = dynamicEVMRuntime{
		blockchainID:   spec.blockchainID,
		chainID:        spec.chainID,
		provider:       spec.provider,
		nativeDecimals: spec.nativeDecimals,
		slip44:         spec.slip44,
		prefetchDepth:  spec.prefetchDepth,
	}
	c.dynamicSweepResolver[spec.chainID] = sweepResolver
	return nil
}

// Never registered, so the registry is untouched: a row naming a built-in's chain ID must not remove it.
func (c *evmChain) leaveOutDynamic(chainID int64, err error) {
	if chainID <= 0 {
		err = fmt.Errorf("dynamic EVM network: %w", err)
		c.networkFailures = append(c.networkFailures, err)
		applog.L().Error("EVM network left out; the others continue", "error", err)
		return
	}
	c.reportLeftOut(chainID, err)
}

// The console stages every dynamic row as code evm-<chain id>, so a row with unreadable metadata is still named.
func dynamicRowChainID(blockchain *models.Blockchain) int64 {
	if blockchain == nil {
		return 0
	}
	digits, found := strings.CutPrefix(blockchain.Chain.Code, "evm-")
	if !found {
		return 0
	}
	chainID, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || chainID <= 0 {
		return 0
	}
	return chainID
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
		// Deterministic order, so replicas wait on each other instead of deadlocking or racing the insert.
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
		databaseNow, err := dbclock.Transaction(tx)
		if err != nil {
			return fmt.Errorf("read database time for EVM signer admission: %w", err)
		}

		for _, item := range ordered {
			var binding models.ChainSignerBinding
			err := tx.First(&binding, "blockchain_id = ?", item.runtime.blockchainID).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("load EVM signer binding for %s: %w", item.runtime.blockchainID, err)
			}
			bound := err == nil
			if bound {
				if drift := evmSignerDrift(binding, item); len(drift) > 0 {
					if err := provisioning.CheckEVMAddress(binding.MainAddress); err != nil {
						return provisioning.MistypedBinding(item.runtime.blockchainID, err)
					}
					return fmt.Errorf("EVM blockchain %s signer binding differs from configured custody identity (%s): "+
						"the stored binding is where this network's funds are and is never edited, so recreate the api "+
						"with the seed and passphrase that derive it; see docs/runbooks/mainnet-launch-checklist.md section 4 "+
						"(a dynamic network: canonical-evm-runtime-provisioning.md section 2A)",
						item.runtime.blockchainID, strings.Join(drift, "; "))
				}
				if binding.ActivatedAt.After(databaseNow) {
					return fmt.Errorf("EVM blockchain %s signer binding is not active yet", item.runtime.blockchainID)
				}
			}
			// After the binding, which names each field that differs.
			if err := validateWalletNamespace(tx, item); err != nil {
				return err
			}
			if bound {
				continue
			}
			if mode == config.ModeMainnet {
				return fmt.Errorf("EVM blockchain %s requires an explicitly provisioned mainnet signer binding: this "+
					"process derives main address %q at %q under signer profile %q; verify that address with two "+
					"independent tools, then bind it as docs/runbooks/mainnet-launch-checklist.md section 4 describes "+
					"(a dynamic network: canonical-evm-runtime-provisioning.md section 2A)",
					item.runtime.blockchainID, item.mainAddress, item.mainDerivationPath, item.runtime.signer.id)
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

// Each field that differs, stored against what this process derives; all public, as Tron names them.
func evmSignerDrift(stored models.ChainSignerBinding, item preparedDynamicEVM) []string {
	var drift []string
	if stored.SignerProfile != item.runtime.signer.id {
		drift = append(drift, fmt.Sprintf("profile %q != configured %q", stored.SignerProfile, item.runtime.signer.id))
	}
	if stored.DerivationScheme != "bip44" {
		drift = append(drift, fmt.Sprintf("scheme %q != configured %q", stored.DerivationScheme, "bip44"))
	}
	if stored.CoinType != int64(item.runtime.slip44) {
		drift = append(drift, fmt.Sprintf("coin type %d != configured %d", stored.CoinType, item.runtime.slip44))
	}
	if stored.MainAddress != item.mainAddress {
		drift = append(drift, fmt.Sprintf("main address %q != derived %q", stored.MainAddress, item.mainAddress))
	}
	if stored.MainDerivationPath != item.mainDerivationPath {
		drift = append(drift, fmt.Sprintf("derivation path %q != derived %q",
			stored.MainDerivationPath, item.mainDerivationPath))
	}
	return drift
}

func validateWalletNamespace(tx *gorm.DB, item preparedDynamicEVM) error {
	blockchainID, mainAddress, mainPath := item.runtime.blockchainID, item.mainAddress, item.mainDerivationPath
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
		return fmt.Errorf("EVM blockchain %s has a conflicting wallet custody namespace: its wallets were derived "+
			"under main address %q, and signer profile %q derives %q; recreate the api with the seed and passphrase "+
			"that derive the stored one; see docs/runbooks/mainnet-launch-checklist.md section 4 (a dynamic network: "+
			"canonical-evm-runtime-provisioning.md section 2A)",
			blockchainID, metas[0].MainWallet, item.runtime.signer.id, mainAddress)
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

// A row that fails its metadata or profile admission is left out; the rest are returned.
func (c *evmChain) dynamicEVMSpecs(blockchains []*models.Blockchain) []dynamicEVMRuntime {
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
		spec, err := c.decodeDynamicEVMSpec(blockchain, profiles)
		if err == nil {
			if _, duplicate := seenChainIDs[spec.chainID]; duplicate {
				err = fmt.Errorf("dynamic EVM chain ID %d collides with another enabled EVM network", spec.chainID)
			} else if _, duplicate := seenBlockchainIDs[spec.blockchainID]; duplicate {
				err = fmt.Errorf("dynamic EVM blockchain %s is duplicated", spec.blockchainID)
			}
		}
		if err != nil {
			c.leaveOutDynamic(dynamicRowChainID(blockchain), err)
			continue
		}
		seenChainIDs[spec.chainID] = struct{}{}
		seenBlockchainIDs[spec.blockchainID] = struct{}{}
		out = append(out, spec)
	}
	return out
}

// The row names profile IDs only; node URLs, secrets and API-key envs come from the profile JSON.
func (c *evmChain) decodeDynamicEVMSpec(
	blockchain *models.Blockchain,
	profiles *runtimeconfig.DynamicProfileCatalog,
) (dynamicEVMRuntime, error) {
	if blockchain == nil || blockchain.ID == uuid.Nil || blockchain.Meta == nil {
		return dynamicEVMRuntime{}, errors.New("active dynamic EVM blockchain requires identity and metadata")
	}
	raw := []byte(*blockchain.Meta)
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
	if err := (seedSetting{
		setting: resolved.Signer.MnemonicEnv, passphraseSetting: resolved.Signer.PassphraseEnv,
		mnemonic: resolved.Signer.Mnemonic, passphrase: resolved.Signer.Passphrase,
	}).refusal(c.cfg.Mode); err != nil {
		return dynamicEVMRuntime{}, err
	}
	// Every EVM lane assumes 18 native decimals; any other value would split money interpretation.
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
		prefetchDepth: resolved.Node.ScannerPrefetchDepth, nodeProfile: resolved.Node.ID,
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
