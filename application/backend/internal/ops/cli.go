package ops

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/models"
)

// Usage is printed for an unknown or absent subcommand. Keeping it in one
// place means an operator reading `fiatless help` sees every action that
// exists, and nothing that does not.
const Usage = `fiatless <command> [flags]

Operator actions (each records an audit_events row):

  clear-halt   Return a halted canonical scanner to service.
               -checkpoint <uuid>   the halted chain_sync_checkpoints row
               -operator <name>     who is accountable for this change
               -reason <text>       why the halt is safe to clear

  resolve-case Close an outbound reconciliation case that automation escalated
               to a human. Only a case in operator_attention can be closed, and
               only with an audit row — the database refuses otherwise.
               -case <uuid>         the outbound_reconciliation_cases row
               -outcome <name>      resolved | cancelled
               -code <text>         the conclusion, e.g. confirmed_on_chain
               -operator <name>     who is accountable
               -reason <text>       what was checked, and what it showed

  admit-asset  Publish an allowlist revision containing a token. The token is
               admitted INERT: decodable, but nothing may move it yet.
               -chain <uuid>        blockchain id
               -standard <name>     evm_erc20 | tron_trc20 | solana_spl
               -contract <address>  contract address, or Solana mint
               -token-program <id>  Solana token program id
               -decimals <n>        the token's own decimals
               -coin <code|uuid>    the ledger coin it settles as
               -operator <name>     who is accountable
               -reason <text>       why this token is being listed

  history      Show wallet history synchronization state per network, and the
               wallets whose history failed. A wallet that never reaches
               'completed' is silently skipped by every consolidation query.

  history-resume
               Return a failed wallet to the history queue. The running chain
               module re-enqueues it at a fresh boundary and a new generation.
               -wallet <uuid>       the deposit wallet id printed by history
               -operator <name>     who is accountable
               -reason <text>       why the failure is safe to retry

  approve-xrpl-issuer
               State that this deployment will hold an XRPL issuer's paper.
               Required before any of that issuer's currencies can be admitted.
               -chain <uuid>        blockchain id
               -issuer <address>    the issuer's exact classic address
               -requires-authorization
                                    the issuer sets the RequireAuth flag
               -operator <name>     who is accountable
               -reason <text>       why this issuer's paper may be held

  enable-asset Activate an admitted token and grant its capabilities.
               -chain <uuid>        blockchain id
               -asset <uuid>        chain asset id (printed by admit-asset)
               -deposit -withdraw -sweep   capabilities to grant
               -verified-by <text>  how the token was verified
               -operator <name>     who is accountable
               -reason <text>       why it is safe to activate

  create-api-key
               Issue a durable API credential, or adopt an existing digest from
               API_AUTH_KEYS_JSON so that it becomes revocable. The plaintext
               secret is printed once and never stored.
               -project <uuid>      tenant the credential is bound to
               -project-name <text> create the tenant if it does not exist yet
               -name <text>         what this credential is for
               -scopes <a,b,c>      granted scopes, comma separated
               -expires-in <dur>    optional lifetime, e.g. 720h
               -rate-limit <n>      requests per minute (default 600)
               -sha256 <digest>     adopt this digest instead of issuing a secret
               -operator <name>     who is accountable
               -reason <text>       why this credential exists

  list-api-keys
               Show every durable credential with its id, status and ceiling.
               -project <uuid>      optional: only this tenant's credentials

  revoke-api-key
               Stop a credential. It stops working on the very next request,
               without a restart, even if its digest is still in the
               environment variable.
               -key <uuid>          the credential id printed by list-api-keys
               -operator <name>     who is accountable
               -reason <text>       why it is being withdrawn

  rotate-api-key
               Issue a replacement and revoke the original in one transaction.
               The replacement inherits project, scopes, ceiling and remaining
               lifetime. The new secret is printed once.
               -key <uuid>          the credential being replaced
               -operator <name>     who is accountable
               -reason <text>       why it is being rotated

  set-rate-limit
               Change a durable inbound ceiling. Takes effect on the next
               request, including inside the minute already in progress.
               -key <uuid>          per-credential ceiling, or
               -project <uuid>      per-tenant ceiling shared by its credentials
               -per-minute <n>      requests per minute
               -operator <name>     who is accountable
               -reason <text>       why the ceiling is changing

With no command, fiatless runs the server.

A deployment that upgrades with only API_AUTH_KEYS_JSON set keeps working
unchanged: those keys still authenticate, they cannot be revoked until their
digest is adopted with create-api-key -sha256, and they are rate limited at
600 requests/minute per key and 1200 per project.
`

// Run dispatches an operator subcommand. It returns flag.ErrHelp when the
// caller asked for usage, so main can exit 0 for help and non-zero for a real
// failure.
func Run(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(output, Usage)
		return flag.ErrHelp
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Fprint(output, Usage)
		return flag.ErrHelp
	case "clear-halt":
		return runClearHalt(ctx, db, output, args[1:])
	case "resolve-case":
		return runResolveCase(ctx, db, output, args[1:])
	case "admit-asset":
		return runAdmitAsset(ctx, db, output, args[1:])
	case "enable-asset":
		return runEnableAsset(ctx, db, output, args[1:])
	case "approve-xrpl-issuer":
		return runApproveXRPLIssuer(ctx, db, output, args[1:])
	case "history":
		return runHistoryStatus(ctx, db, output)
	case "history-resume":
		return runHistoryResume(ctx, db, output, args[1:])
	case "create-api-key":
		return runCreateAPIKey(ctx, db, output, args[1:])
	case "list-api-keys":
		return runListAPIKeys(ctx, db, output, args[1:])
	case "revoke-api-key":
		return runRevokeAPIKey(ctx, db, output, args[1:])
	case "rotate-api-key":
		return runRotateAPIKey(ctx, db, output, args[1:])
	case "set-rate-limit":
		return runSetRateLimit(ctx, db, output, args[1:])
	default:
		fmt.Fprint(output, Usage)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func runClearHalt(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("clear-halt", flag.ContinueOnError)
	set.SetOutput(output)
	checkpoint := set.String("checkpoint", "", "halted chain_sync_checkpoints id")
	operator := set.String("operator", "", "who is accountable for this change")
	reason := set.String("reason", "", "why the halt is safe to clear")
	if err := set.Parse(args); err != nil {
		return err
	}
	id, err := uuid.Parse(*checkpoint)
	if err != nil {
		return fmt.Errorf("-checkpoint must be a checkpoint uuid: %w", err)
	}

	result, err := ClearHalt(ctx, db, ClearHaltRequest{
		CheckpointID: id, Operator: *operator, Reason: *reason,
	})
	if err != nil {
		// The two refusals an operator is most likely to hit deserve to read as
		// diagnoses rather than stack traces.
		switch {
		case errors.Is(err, ErrNotHalted):
			return fmt.Errorf("%w — nothing was changed; confirm you have the right checkpoint", err)
		case errors.Is(err, ErrLeaseHeld):
			return fmt.Errorf("%w — wait for the lease to expire, then retry", err)
		}
		return err
	}

	fmt.Fprintf(output, `cleared halt on checkpoint %s (chain %s)
  halted at:   %s
  halt reason: %s
  last error:  %s
  audit event: %s

The scanner will pick this chain up on its next claim. Money admission stays
closed until it has proven a fresh canonical head — clearing the halt alone
never reopens spending.
`, result.CheckpointID, result.BlockchainID, result.HaltedAt.UTC().Format("2006-01-02T15:04:05Z"),
		result.HaltReason, result.LastError, result.AuditEventID)
	return nil
}

func runResolveCase(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("resolve-case", flag.ContinueOnError)
	set.SetOutput(output)
	caseID := set.String("case", "", "outbound_reconciliation_cases id")
	outcome := set.String("outcome", "", "resolved | cancelled")
	code := set.String("code", "", "the conclusion, e.g. confirmed_on_chain")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "what was checked, and what it showed")
	if err := set.Parse(args); err != nil {
		return err
	}
	id, err := uuid.Parse(*caseID)
	if err != nil {
		return fmt.Errorf("-case must be a reconciliation case uuid: %w", err)
	}

	result, err := ResolveCase(ctx, db, ResolveCaseRequest{
		CaseID: id, Outcome: *outcome, Code: *code,
		Operator: *operator, Reason: *reason,
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrCaseNotAwaitingOperator):
			return fmt.Errorf("%w — nothing was changed; only a case in operator_attention can be closed", err)
		case errors.Is(err, ErrCaseResolvedDifferently):
			return fmt.Errorf("%w — the first resolution stands; audit_events records who made it", err)
		}
		return err
	}
	if result.AlreadyResolved {
		fmt.Fprintf(output, "case %s was already %s as %q; nothing changed (audit event %s)\n",
			result.CaseID, result.Status, result.ResolutionCode, result.AuditEventID)
		return nil
	}

	fmt.Fprintf(output, `%s reconciliation case %s (chain %s)
  withdrawal:       %s
  attention reason: %s
  attention since:  %s
  resolution:       %s
  audit event:      %s

The withdrawal itself is untouched. Its status, reservation and postings stay
owned by the outbound lane, which settles them from canonical evidence.
`, result.Status, result.CaseID, result.BlockchainID, result.WithdrawalID,
		result.AttentionReason, result.AttentionSince.UTC().Format("2006-01-02T15:04:05Z"),
		result.ResolutionCode, result.AuditEventID)
	return nil
}

func runAdmitAsset(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("admit-asset", flag.ContinueOnError)
	set.SetOutput(output)
	chain := set.String("chain", "", "blockchain id")
	standard := set.String("standard", "", "evm_erc20 | tron_trc20 | solana_spl")
	contract := set.String("contract", "", "contract address, or Solana mint")
	tokenProgram := set.String("token-program", "", "Solana token program id")
	decimals := set.Int("decimals", -1, "the token's own decimals")
	coin := set.String("coin", "", "ledger coin code or uuid")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "why this token is being listed")
	if err := set.Parse(args); err != nil {
		return err
	}
	blockchainID, err := uuid.Parse(*chain)
	if err != nil {
		return fmt.Errorf("-chain must be a blockchain uuid: %w", err)
	}
	if *decimals < 0 {
		return errors.New("-decimals is required and must not be negative")
	}

	result, err := AdmitAsset(ctx, db, AdmitAssetRequest{
		BlockchainID: blockchainID, Standard: models.AssetStandard(*standard),
		Contract: *contract, TokenProgram: *tokenProgram, Decimals: *decimals,
		Coin: *coin, Operator: *operator, Reason: *reason,
	})
	if err != nil {
		return err
	}
	if result.AlreadyAdmitted {
		fmt.Fprintf(output, "asset %s was already admitted at revision %d; nothing published\n",
			result.ChainAssetID, result.Revision)
		return nil
	}
	fmt.Fprintf(output, `admitted asset %s at allowlist revision %d (%d assets in the manifest)

It is INERT until activated. Grant capabilities with:

  fiatless enable-asset -chain %s -asset %s \
    -deposit -operator <name> -verified-by <how> -reason <why>
`, result.ChainAssetID, result.Revision, result.AssetCount, blockchainID, result.ChainAssetID)
	return nil
}

// runApproveXRPLIssuer is the terminal surface for the policy decision that
// precedes listing any of an issuer's currencies: whether this deployment will
// hold that company's paper at all. Without it the approval exists only as
// callable Go, and an operator cannot state the policy the withdrawal path
// refuses against.
func runApproveXRPLIssuer(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("approve-xrpl-issuer", flag.ContinueOnError)
	set.SetOutput(output)
	chain := set.String("chain", "", "blockchain id")
	issuer := set.String("issuer", "", "the issuer's exact classic address")
	requiresAuth := set.Bool("requires-authorization", false,
		"the issuer sets the RequireAuth account flag")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "why this issuer's paper may be held")
	if err := set.Parse(args); err != nil {
		return err
	}
	blockchainID, err := uuid.Parse(*chain)
	if err != nil {
		return fmt.Errorf("-chain must be a blockchain uuid: %w", err)
	}
	if err := ApproveXRPLIssuer(ctx, db, ApproveXRPLIssuerRequest{
		BlockchainID:          blockchainID,
		Issuer:                *issuer,
		RequiresAuthorization: *requiresAuth,
		Operator:              *operator,
		Reason:                *reason,
	}); err != nil {
		return err
	}
	fmt.Fprintf(output, "approved XRPL issuer %s on %s\n", *issuer, blockchainID)
	return nil
}

func runEnableAsset(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("enable-asset", flag.ContinueOnError)
	set.SetOutput(output)
	chain := set.String("chain", "", "blockchain id")
	asset := set.String("asset", "", "chain asset id")
	deposit := set.Bool("deposit", false, "allow deposits of this asset")
	withdraw := set.Bool("withdraw", false, "allow withdrawals of this asset")
	sweep := set.Bool("sweep", false, "allow consolidation of this asset")
	verifiedBy := set.String("verified-by", "", "how the token was verified")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "why it is safe to activate")
	if err := set.Parse(args); err != nil {
		return err
	}
	blockchainID, err := uuid.Parse(*chain)
	if err != nil {
		return fmt.Errorf("-chain must be a blockchain uuid: %w", err)
	}
	assetID, err := uuid.Parse(*asset)
	if err != nil {
		return fmt.Errorf("-asset must be a chain asset uuid: %w", err)
	}

	result, err := EnableAsset(ctx, db, EnableAssetRequest{
		BlockchainID: blockchainID, ChainAssetID: assetID,
		Deposit: *deposit, Withdraw: *withdraw, Sweep: *sweep,
		Operator: *operator, Reason: *reason, VerificationSource: *verifiedBy,
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrAssetNotAdmitted):
			return fmt.Errorf("%w — run admit-asset first", err)
		case errors.Is(err, ErrCheckpointUnusable):
			return fmt.Errorf("%w — an asset is verified against a chain this deployment has actually read", err)
		}
		return err
	}
	fmt.Fprintf(output, `activated asset %s
  verified at position: %d
  verified block hash:  %s
  audit event:          %s
`, result.ChainAssetID, result.VerifiedPosition, result.VerifiedHash, result.AuditEventID)
	return nil
}
