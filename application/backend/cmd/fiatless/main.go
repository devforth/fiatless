package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"fiatless/internal/app"
	"fiatless/internal/config"
	"fiatless/internal/db"
	"fiatless/internal/ops"
	"fiatless/internal/server"
)

func main() {
	// Usage is answered before configuration is read: an operator asking what
	// commands exist should not first have to satisfy the server's env.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "help", "-h", "--help":
			os.Stdout.WriteString(ops.Usage)
			return
		}
	}

	cfg, err := config.LoadConfig()
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Operator actions run against the same configuration the server uses and
	// then exit. They are deliberately not reachable over HTTP: clearing a halt
	// is a human decision, and this way it cannot be one an API caller makes.
	if len(os.Args) > 1 {
		database, dbErr := db.Connect(ctx, cfg.Database.ConnectionString())
		if dbErr != nil {
			log.Fatalf("Failed to connect to the database: %v", dbErr)
		}
		if err := ops.Run(ctx, database, os.Stdout, os.Args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return
			}
			log.Fatalf("%v", err)
		}
		return
	}

	application, err := app.New(ctx, cfg)
	if err != nil {
		log.Fatalf("Failed to initialize services: %v", err)
	}

	if err := application.StartTasks(); err != nil {
		log.Fatalf("Failed to start background tasks: %v", err)
	}
	defer func() {
		if err := application.Scheduler.Shutdown(); err != nil {
			log.Printf("Failed to stop task scheduler: %v", err)
		}
	}()

	if err := server.New(application).Run(ctx); err != nil {
		log.Fatalf("HTTP server error: %v", err)
	}

	log.Println("Shutdown complete")
}
