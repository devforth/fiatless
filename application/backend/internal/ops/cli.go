package ops

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/google/uuid"
	"gorm.io/gorm"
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

With no command, fiatless runs the server.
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
