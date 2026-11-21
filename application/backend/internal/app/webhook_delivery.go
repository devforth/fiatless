package app

import (
	"fmt"
	"net/http"
	"time"

	"fiatless/internal/config"
	"fiatless/internal/tasks"
	"fiatless/internal/webhooks"
	"fiatless/pkg/httpclient"

	"gorm.io/gorm"
)

// A run delivers everything due; one its windows cut runs again at once instead of waiting this.
const webhookDeliveryPollPeriod = time.Second

// nil without a signing key: a replica that cannot sign must not claim and burn delivery attempts.
func buildWebhookDeliveryTask(
	db *gorm.DB,
	configuration config.WebhookConfig,
	workerID string,
) (*tasks.Task, error) {
	if !configuration.Enabled() {
		return nil, nil
	}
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
	// Endpoints are attacker input: the restricted transport and refused redirects keep them off internal hosts.
	transport := httpclient.NewRestrictedTransport(configuration.AllowPrivateEndpoints)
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
		Owner:          workerID,
		LeaseDuration:  config.WebhookLeaseDuration,
		RequestTimeout: config.WebhookRequestTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("build webhook worker: %w", err)
	}
	cycle := webhookDeliveryPollPeriod
	return &tasks.Task{
		Name: "webhook-delivery", Timeout: config.WebhookLeaseDuration,
		CycleDelay: &cycle, Do: worker.ProcessNext, Again: worker.Behind,
	}, nil
}
