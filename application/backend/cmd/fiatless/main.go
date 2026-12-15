package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	schemahead "github.com/devforth/fiatless/application/backend"
	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/buildinfo"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/db"
	"github.com/devforth/fiatless/application/backend/internal/migrate"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/server"

	"gorm.io/gorm"
)

// Chains left out at startup are composed again at these intervals.
var composeRetryFirst, composeRetryCeiling = 15 * time.Second, 5 * time.Minute

// EX_TEMPFAIL: non-zero, so a policy that restarts only failed processes restarts this one too.
const recomposeExitCode = 75

func main() {
	// The api holds the seeds: no core dump, and no process, not even of its own user, reads its memory or environment.
	if len(os.Args) == 1 {
		if err := setNotDumpable(); err != nil {
			log.Fatalf("Failed to make the api not dumpable: %v", err)
		}
	}
	// Usage before configuration: listing commands must not require the server's env.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "help", "-h", "--help":
			os.Stdout.WriteString(ops.Usage)
			return
		case "version":
			release, revision := buildinfo.Get()
			fmt.Printf("fiatless %s %s\n", release, revision)
			return
		case "migrate":
			// Before the configuration: the job connects as the schema owner, a role the api's settings refuse.
			if err := config.ReadSecretFiles(); err != nil {
				log.Fatalf("fiatless migrate: %v", err)
			}
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			err := migrate.Main(ctx, schemahead.Migrations, os.Stdout, os.Args[2:])
			stop()
			if err != nil && !errors.Is(err, flag.ErrHelp) {
				log.Fatalf("fiatless migrate: %v", err)
			}
			return
		}
	}

	cfg, err := config.LoadConfig()
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if len(os.Args) > 1 {
		database, dbErr := db.Connect(ctx, cfg.Database.ConnectionString())
		if dbErr != nil {
			log.Fatalf("Failed to connect to the database: %v", dbErr)
		}
		if err := ops.Run(ctx, database, operatorDependencies(cfg, database), os.Stdout, os.Args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return
			}
			log.Fatalf("%v", err)
		}
		return
	}

	application, err := app.New(ctx, cfg)
	if err != nil {
		fatal("Failed to initialize services", err)
	}

	if err := application.StartTasks(); err != nil {
		fatal("Failed to start background tasks", err)
	}

	// Only startup composes a chain: once one left out composes, the process exits for the restart policy.
	run, recompose := context.WithCancelCause(ctx)
	defer recompose(nil)
	go application.RetryLeftOutChains(run, composeRetryFirst, composeRetryCeiling, recompose)

	serveErr := server.New(application).Run(run)
	if err := application.Scheduler.Shutdown(); err != nil {
		applog.L().Error("Failed to stop task scheduler", "error", err)
	}
	if serveErr != nil {
		fatal("HTTP server error", serveErr)
	}
	if cause := context.Cause(run); errors.Is(cause, app.ErrRecompose) {
		log.Printf("Exiting for a restart: %v", cause)
		os.Exit(recomposeExitCode)
	}

	log.Println("Shutdown complete")
}

// The operator commands' inputs from packages ops cannot import.
func operatorDependencies(cfg *config.Config, database *gorm.DB) ops.Dependencies {
	return ops.Dependencies{TokenReaders: chains.TokenReaders(cfg.Mode), ReanchorNodes: chains.ReanchorNodes(cfg, database)}
}

// Past app.New the log package writes through slog at INFO, so a failed start says ERROR here.
func fatal(message string, err error) {
	applog.L().Error(message, "error", err)
	os.Exit(1)
}
