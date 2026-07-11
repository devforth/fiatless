package main

import (
	"context"
	"log"
	"os/signal"
	"syscall"

	"fiatless/internal/app"
	"fiatless/internal/config"
	"fiatless/internal/server"
)

func main() {
	cfg, err := config.LoadConfig()
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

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
