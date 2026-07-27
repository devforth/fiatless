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

// webhookDeliveryPollPeriod paces the delivery loop. Each cycle publishes any
// pending outbox events and delivers one webhook, so a backlog drains at this
// rate per replica rather than in one unbounded burst.
const webhookDeliveryPollPeriod = time.Second

// buildWebhookDeliveryTask returns nil when the deployment configures no
// signing key: a replica that cannot sign must not claim deliveries, because a
// claim it cannot complete would burn attempts against the integrator's budget.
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
	// A registered endpoint is attacker-influenced input: the restricted
	// transport is what keeps a callback URL from reaching internal address
	// space. Redirects are refused for the same reason — a 302 would otherwise
	// move the request to a host that never passed registration.
	client := &http.Client{
		Transport: httpclient.NewRestrictedTransport(configuration.AllowPrivateEndpoints),
		Timeout:   configuration.RequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	worker, err := webhooks.NewWorker(store, signer, client, webhooks.WorkerConfig{
		Owner:          workerID,
		LeaseDuration:  configuration.LeaseDuration,
		RequestTimeout: configuration.RequestTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("build webhook worker: %w", err)
	}
	cycle := webhookDeliveryPollPeriod
	return &tasks.Task{
		Name: "webhook-delivery", Timeout: configuration.LeaseDuration,
		CycleDelay: &cycle, Do: worker.ProcessNext,
	}, nil
}
