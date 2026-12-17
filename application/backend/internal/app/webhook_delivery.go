package app

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/webhooks"
	"github.com/devforth/fiatless/application/backend/internal/webhooks/destination"

	"gorm.io/gorm"
)

// A run delivers everything due; one its windows cut runs again at once instead of waiting this.
const webhookDeliveryPollPeriod = time.Second

func buildWebhookDeliveryTask(db *gorm.DB, configuration config.WebhookConfig) (*tasks.Task, error) {
	key, err := configuration.DecodedSigningKey()
	if err != nil {
		return nil, fmt.Errorf("decode webhook signing key: %w", err)
	}
	signer, err := webhooks.NewSigner(key)
	if err != nil {
		return nil, fmt.Errorf("build webhook signer: %w", err)
	}
	store, err := webhooks.NewStore(db)
	if err != nil {
		return nil, fmt.Errorf("build webhook store: %w", err)
	}
	// Endpoints are attacker input: every resolved address goes to the dialer, which applies the private-address setting.
	dialer := destination.NewDialer()
	transport := httpclient.NewRestrictedTransportWithOptions(httpclient.RestrictedTransportOptions{
		AllowPrivate: true, DialContext: dialer.DialContext,
	})
	// An HTTP/1.1 endpoint keeps a connection for each delivery in flight to it, and the pool is per host: every one of
	// the schema's 20 active endpoints may sit on the same host.
	transport.MaxIdleConnsPerHost = webhooks.EndpointConcurrency * 20
	// Without a cap, a dial whose request an idle connection served first joins the pool, past the deliveries in flight.
	transport.MaxConnsPerHost = webhooks.EndpointConcurrency * 20
	transport.MaxResponseHeaderBytes = webhooks.MaxResponseHeaderBytes
	client := &http.Client{
		Transport: transport,
		Timeout:   config.WebhookRequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	worker, err := webhooks.NewWorker(store, signer, client, webhooks.WorkerConfig{
		LeaseDuration:  config.WebhookLeaseDuration,
		RequestTimeout: config.WebhookRequestTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("build webhook worker: %w", err)
	}
	cycle := webhookDeliveryPollPeriod
	return &tasks.Task{
		Name: "webhook-delivery", Timeout: config.WebhookLeaseDuration, CycleDelay: &cycle, Again: worker.Behind,
		// Each pass dials and writes under the setting as it reads at the pass's start.
		Do: func(ctx context.Context) error {
			if err := dialer.Refresh(ctx, db); err != nil {
				return err
			}
			return worker.ProcessNext(ctx)
		},
	}, nil
}
