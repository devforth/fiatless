package ops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"fiatless/internal/testutil"
)

// Every arm of purge_network_data refuses as the database names it, and its error reaches gorm's logger, where the
// refusal-arm record is written: the door reaches two arms, and the third only a caller naming no network.
func TestEveryStartOverRefusalReachesTheRefusalRecord(t *testing.T) {
	t.Run("no such network", func(t *testing.T) {
		f := newRebindFixture(t)
		var traced []error
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			var removed string
			err := tracing(runtime, &traced).Raw(`SELECT public.purge_network_data(?, true)::text`, uuid.New()).
				Scan(&removed).Error
			testutil.RequireRefusal(t, err, "55000", "start_over_no_network", "start over a network that does not exist")
		})
		requireTraced(t, traced, "start_over_no_network")
	})

	t.Run("a payout in flight", func(t *testing.T) {
		f := newRebindFixture(t)
		seedQueuedPayout(t, f.db, f.network, f.asset, 0)
		var traced []error
		_, err := f.rebindTraced(t, &traced)
		requireRebindRefusal(t, err, RebindPayoutInFlight)
		requireTraced(t, traced, "start_over_refused_payout_in_flight")
	})

	t.Run("rows still referenced", func(t *testing.T) {
		f := newRebindFixture(t)
		// A block of the network that a table outside the schema names: no purge may remove it.
		block := uuid.New()
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
			VALUES (?, ?, 40, ?, ?, now(), 'canonical', 'finalized')`, block, f.network, strings.Repeat("ab", 32),
			strings.Repeat("cd", 32))
		testutil.MustExec(t, f.db, `CREATE SCHEMA elsewhere`)
		testutil.MustExec(t, f.db, `CREATE TABLE elsewhere.kept (block_id uuid REFERENCES public.chain_blocks (id))`)
		testutil.MustExec(t, f.db, `INSERT INTO elsewhere.kept VALUES (?)`, block)
		var traced []error
		_, err := f.rebindTraced(t, &traced)
		var refused *pgconn.PgError
		if !errors.As(err, &refused) || refused.ConstraintName != "start_over_rows_still_referenced" ||
			!strings.Contains(refused.Message, "chain_blocks") {
			t.Fatalf("err = %v, want the purge refused naming chain_blocks", err)
		}
		requireTraced(t, traced, "start_over_rows_still_referenced")
		if got := f.state(t); got != unboundState {
			t.Fatalf("a refused start changed %s", got)
		}
	})
}

// The door as the console calls it, on a runtime connection whose statement errors are collected as gorm traces them.
func (f rebindFixture) rebindTraced(t *testing.T, traced *[]error) (ReboundTreasury, error) {
	t.Helper()
	var (
		rebound ReboundTreasury
		err     error
	)
	event := f.consoleRow(t, rebindConsoleAction, f.network, startOverName, rebindReason, 0)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		rebound, err = StartNetworkOver(context.Background(), tracing(runtime, traced), RebindRequest{
			NetworkID: f.network, TypedName: startOverName, Reason: rebindReason, ConsoleAuditEventID: event,
			Operator: "operator:console",
		}, f.halt())
	})
	return rebound, err
}

func tracing(db *gorm.DB, traced *[]error) *gorm.DB {
	return db.Session(&gorm.Session{Logger: errorTrace{Interface: db.Logger, traced: traced}})
}

type errorTrace struct {
	gormlogger.Interface
	traced *[]error
}

func (l errorTrace) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	return errorTrace{Interface: l.Interface.LogMode(level), traced: l.traced}
}

func (l errorTrace) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	if err != nil {
		*l.traced = append(*l.traced, err)
	}
	l.Interface.Trace(ctx, begin, fc, err)
}

func requireTraced(t *testing.T, traced []error, constraint string) {
	t.Helper()
	for _, err := range traced {
		var refused *pgconn.PgError
		if errors.As(err, &refused) && refused.ConstraintName == constraint &&
			strings.Contains(refused.Where, "purge_network_data") {
			return
		}
	}
	t.Fatalf("gorm's logger saw %v, not the purge's %s refusal: the refusal-arm record cannot see it", traced, constraint)
}
