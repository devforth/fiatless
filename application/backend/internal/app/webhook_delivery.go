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

// One delivery per cycle, so a backlog drains at this rate per replica.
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
	client := &http.Client{
		Transport: httpclient.NewRestrictedTransport(configuration.AllowPrivateEndpoints),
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
		CycleDelay: &cycle, Do: worker.ProcessNext,
	}, nil
}
