package ops

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/terminalsafe"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
)

const Usage = `fiatless <command> [flags]

Operator actions (each records an audit_events row):


  reanchor     Move an EVM live scanner that waits on a block its node no
               longer keeps (evm_node_state_unavailable or
               evm_node_history_unavailable), or answers past the client's
               ceiling (evm_node_response_too_large), to a finalized block,
               skipping the blocks between. Refused unless the archive endpoint
               proves that nothing of this deployment moved in them: every
               tracked address has the same native balance, nonce and token
               balances at both ends, and no listed token's transfer touches
               one. Nothing in the skipped blocks is credited. Prefer a node
               that serves those blocks: the scanner then reads them all.
               -network <uuid>      network id
               -anchor <block>      a block the network's node has finalized;
                                    the newest, so it still keeps the next
               -archive <url>       an archive node of the network, not its
                                    configured node: state at any block,
                                    eth_getLogs over the gap; left out, from
                                    FIATLESS_ARCHIVE_URL or its _FILE, so a
                                    key in it stays out of the process list
               -log-span <blocks>   blocks per eth_getLogs call (1000)
               -operator <name>     who is accountable
               -reason <text>       why the gap may be skipped

Recovery after a point-in-time restore. A restore forgets the payouts sent and
the deposit addresses handed out after its point; the chain does not.

  recovery-begin
               Declare a restore before the api serves: payouts, sweeps and
               new deposit addresses wait until recovery-accept. The api opens
               one by itself when the database's cluster changed. Each restore
               has its own: one found open is closed as superseded.
               -recovery-point <time>
                                    the point restored to, RFC 3339
               -operator <name>     who is accountable
               -reason <text>       which restore, and why

  recovery-status
               Show the open recovery: what recovery-accept will do (the
               treasury transfers it records, the payouts it sends to approval,
               the deposit indexes it sets), and what it still waits for.

  recovery-accept
               Close the recovery: record every treasury transfer the restored
               database did not know as an outflow, send every payout not yet
               sent to approval, and move the deposit indexes past what the old
               database handed out. Refused, changing nothing, until every
               scanner has read the blocks of the first 5 minutes after it
               opened (and on Solana 183 blocks, on XRPL 21 ledgers, made after
               them), every unknown transfer is confirmed, the Bitcoin payout
               lane has read its node's mempool, at a block the scanner holds,
               on each active network with any payout and on each it has read
               before, and the EVM payout lane has checked the treasury nonce
               of each EVM network with a payout not yet sent, and sees no
               treasury transaction pending that has not landed, and each EVM
               treasury's stated nonce is below one this database signed or a
               confirmed block shows taken. Refused too while such a transfer
               pays exactly a payout marked failed: it names the payout.
               -old-evm-nonce <network id>=<n>
                                    the highest nonce of a transaction the
                                    old instance sent from the network's
                                    treasury, as an explorer or the old
                                    database shows it (one only signed does not
                                    count), or none if it never sent; once per
                                    EVM network with a treasury
               -paid-failed-payout <uuid>
                                    a payout marked failed that a transfer
                                    paid, once its merchant knows; repeatable
               -operator <name>     who is accountable
               -reason <text>       what you checked

The schema, as the schema owner: the deploy's migrate job runs this.

  migrate      Apply each migration the database lacks, then each function,
               view and trigger definition whose file changed or whose object
               is gone, and drop a definition no longer shipped. One run at a
               time: a second waits for the first. A migration that fails
               changes nothing. A schema newer than this binary is left as
               it is. After the flags: up (the default), or version.
               -database <url>      the schema owner's PostgreSQL URL, with
                                    sslmode=verify-full or a unix socket;
                                    keep its password in a passfile; left
                                    out, from FIATLESS_MIGRATION_DATABASE_URL
                                    or its _FILE, so it stays out of the
                                    process list
               -path <dir>          a migrations directory to apply in place
                                    of the one this binary was built with

With no command, fiatless runs the server. fiatless version prints the release
and the commit this binary was built from, as fiatless_build_info does.

Credentials come from API_AUTH_KEYS_JSON and nowhere else; changing or
withdrawing one means editing that variable and recreating the api with the
new environment. The API limits no request rate of its own: put any limit in
front of it.
`

// Opens a reader of a network's token contracts over its configured node; release closes the connection.
type TokenReaders func(ctx context.Context, blockchainID uuid.UUID) (reader tokenmeta.Describer, release func(), err error)

// What the commands need from packages that import ops, whose tests import ops in turn: main builds it.
type Dependencies struct {
	TokenReaders  TokenReaders
	ReanchorNodes ReanchorNodeOpener
}

// Returns flag.ErrHelp for a usage request, so main can exit 0.
func Run(ctx context.Context, db *gorm.DB, deps Dependencies, output io.Writer, args []string) error {
	// Node and merchant text reaches the operator's terminal through both: escape what would drive it.
	if err := run(ctx, db, deps, terminalSafeWriter{output}, args); err != nil {
		return terminalSafeError{err}
	}
	return nil
}

type terminalSafeWriter struct{ io.Writer }

func (w terminalSafeWriter) Write(text []byte) (int, error) {
	if _, err := io.WriteString(w.Writer, terminalsafe.Escape(string(text))); err != nil {
		return 0, err
	}
	return len(text), nil
}

type terminalSafeError struct{ error }

func (e terminalSafeError) Error() string { return terminalsafe.Escape(e.error.Error()) }

func (e terminalSafeError) Unwrap() error { return e.error }

func run(ctx context.Context, db *gorm.DB, deps Dependencies, output io.Writer, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(output, Usage)
		return flag.ErrHelp
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Fprint(output, Usage)
		return flag.ErrHelp
	case "recovery-begin":
		return runRecoveryBegin(ctx, db, output, args[1:])
	case "recovery-status":
		if err := noFlags(args[0], output, args[1:]); err != nil {
			return err
		}
		return PrintRecoveryStatus(ctx, db, output)
	case "recovery-accept":
		return runRecoveryAccept(ctx, db, output, args[1:])
	case "reanchor":
		return runReanchor(ctx, db, deps.ReanchorNodes, output, args[1:])
	default:
		fmt.Fprint(output, Usage)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

// Every command takes flags alone: flag parsing stops at a stray word, so an unquoted -reason keeps its first word and
// any flag after it would be dropped.
func parseFlags(set *flag.FlagSet, args []string) error {
	if err := set.Parse(args); err != nil {
		return err
	}
	if set.NArg() > 0 {
		return fmt.Errorf("%s takes flags only, and %q follows them: quote a value of several words, as "+
			"-reason \"what you checked\"; nothing was changed", set.Name(), set.Arg(0))
	}
	return nil
}

func noFlags(name string, output io.Writer, args []string) error {
	set := flag.NewFlagSet(name, flag.ContinueOnError)
	set.SetOutput(output)
	return parseFlags(set, args)
}
