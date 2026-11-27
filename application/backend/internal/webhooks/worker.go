package webhooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/applog"
)

const (
	// Response bodies are drained, never stored or logged.
	maxDrainedResponse = 4 << 10

	// Unset, Go holds a response header whole up to 10 MiB, whatever the body cap; HTTP/2 takes it too.
	MaxResponseHeaderBytes = 64 << 10

	fanOutBatchSize = 100

	// Deliveries in flight at once to one endpoint from one replica. The schema's quota of 50 active endpoints
	// bounds a replica at 200, and one slow endpoint holds only its own.
	EndpointConcurrency = 4

	// Statements the lane runs at once whatever the endpoint count: the pool is the whole api's.
	databaseConcurrency = 4

	// How often an outcome looks again for its payment's detection in flight.
	detectionPoll = 100 * time.Millisecond
)

// A run fans out and then claims for at most these, so a backlog drains in runs that come round again.
var fanOutWindow, claimWindow = 5 * time.Second, 10 * time.Second

var ErrInvalidWorker = errors.New("invalid webhook worker")

type Envelope struct {
	ID            uuid.UUID       `json:"id"`
	Type          string          `json:"type"`
	AggregateType string          `json:"aggregate_type"`
	AggregateID   string          `json:"aggregate_id"`
	SchemaVersion int             `json:"schema_version"`
	OccurredAt    time.Time       `json:"occurred_at"`
	Data          json.RawMessage `json:"data"`
}

type Worker struct {
	store   *Store
	signer  *Signer
	client  *http.Client
	owner   string
	lease   time.Duration
	timeout time.Duration
	turns   chan struct{}
	behind  atomic.Bool
}

type WorkerConfig struct {
	Owner          string
	LeaseDuration  time.Duration
	RequestTimeout time.Duration
}

// The client must dial through destination.Dialer, or an endpoint could reach internal services.
func NewWorker(
	store *Store,
	signer *Signer,
	client *http.Client,
	config WorkerConfig,
) (*Worker, error) {
	if store == nil || signer == nil || client == nil ||
		len(config.Owner) > 255 ||
		config.LeaseDuration <= 0 || config.LeaseDuration > maxLeaseDuration ||
		config.RequestTimeout <= 0 ||
		config.RequestTimeout >= config.LeaseDuration {
		return nil, ErrInvalidWorker
	}
	// Two replicas must never share a lease owner.
	owner := strings.TrimSpace(config.Owner)
	if owner == "" {
		hostname, err := os.Hostname()
		if err != nil || strings.TrimSpace(hostname) == "" {
			hostname = "fiatless"
		}
		owner = hostname + ":" + uuid.NewString()
	}
	if len(owner) > 255 {
		return nil, ErrInvalidWorker
	}
	return &Worker{
		store: store, signer: signer, client: client,
		owner: owner, lease: config.LeaseDuration,
		timeout: config.RequestTimeout, turns: make(chan struct{}, databaseConcurrency),
	}, nil
}

func (w *Worker) ProcessNext(ctx context.Context) error {
	_, err := w.Process(ctx)
	return err
}

// True after a run its windows cut, so the lane runs the next at once instead of after its cycle.
func (w *Worker) Behind() bool { return w.behind.Load() }

// One pass: everything due to every active endpoint, each endpoint drained on its own. more reports a pass its
// windows cut.
func (w *Worker) Process(ctx context.Context) (more bool, err error) {
	if w == nil || ctx == nil {
		return false, ErrInvalidWorker
	}
	defer func() { w.behind.Store(more) }()
	started := time.Now()
	if err := w.store.RecoverExpired(ctx); err != nil {
		return false, err
	}
	for {
		published, err := w.store.FanOut(ctx, fanOutBatchSize)
		if err != nil {
			return false, err
		}
		if published < fanOutBatchSize {
			break
		}
		if time.Since(started) >= fanOutWindow {
			more = true
			break
		}
	}

	endpoints, err := w.store.ActiveEndpoints(ctx)
	if err != nil {
		return more, err
	}
	until := time.Now().Add(claimWindow)
	cut := make([]bool, len(endpoints))
	failures := make([]error, len(endpoints))
	var group sync.WaitGroup
	for index, endpoint := range endpoints {
		group.Go(func() { cut[index], failures[index] = w.drainEndpoint(ctx, endpoint, until) })
	}
	group.Wait()
	// After the sends, so a failing expiry delays no delivery.
	if _, err := w.store.Expire(ctx); err != nil {
		failures = append(failures, err)
	}
	return more || slices.Contains(cut, true), errors.Join(failures...)
}

// A batch at a time, sent together and recorded in turn. True when the window closed on a full batch.
func (w *Worker) drainEndpoint(ctx context.Context, endpoint uuid.UUID, until time.Time) (bool, error) {
	for time.Now().Before(until) {
		var claims []Claim
		if err := w.inTurn(ctx, func() (err error) {
			claims, err = w.store.ClaimDue(ctx, w.owner, w.lease, endpoint, EndpointConcurrency)
			return err
		}); err != nil || len(claims) == 0 {
			return false, err
		}
		records := make([]func() error, len(claims))
		var group sync.WaitGroup
		for index, claim := range claims {
			group.Go(func() { records[index] = w.send(ctx, claim) })
		}
		group.Wait()
		if err := w.inTurn(ctx, func() (failures error) {
			for _, record := range records {
				failures = errors.Join(failures, record())
			}
			return failures
		}); err != nil || len(claims) < EndpointConcurrency {
			return false, err
		}
	}
	return true, nil
}

// Database work holds one of the lane's turns, never an HTTP wait.
func (w *Worker) inTurn(ctx context.Context, step func() error) error {
	select {
	case w.turns <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-w.turns }()
	return step()
}

// Sends one claimed delivery and returns how to record its outcome.
func (w *Worker) send(ctx context.Context, claim Claim) func() error {
	if claim.Superseded {
		return func() error { return nil }
	}
	if claim.Held {
		w.awaitDetection(ctx, claim)
	}
	body, err := EnvelopeBody(claim)
	if err != nil {
		return func() error { return w.store.MarkAttemptFailed(ctx, claim, 0, "envelope_encode_failed") }
	}

	signedAt := time.Now().UTC()
	signature, err := w.signer.Sign(claim.EndpointID, claim.SecretVersion, claim.EventID, signedAt, body)
	if err != nil {
		return func() error { return w.store.MarkAttemptFailed(ctx, claim, 0, "signature_unavailable") }
	}

	statusCode, deliverErr := w.deliver(ctx, claim, body, signedAt, signature)
	switch {
	case deliverErr != nil:
		applog.L().Warn("a webhook delivery did not reach its endpoint, so this attempt reads endpoint_unreachable; "+
			"the cause names why, such as a certificate the merchant must renew",
			"delivery_id", claim.DeliveryID, "endpoint_id", claim.EndpointID, "attempt", claim.AttemptCount,
			"max_attempts", claim.MaxAttempts, "cause", transportCause(deliverErr))
		return func() error { return w.store.MarkAttemptFailed(ctx, claim, statusCode, "endpoint_unreachable") }
	case statusCode >= 200 && statusCode < 300:
		return func() error { return w.store.MarkDelivered(ctx, claim, statusCode) }
	case statusCode == http.StatusGone:
		return func() error { return w.store.MarkPermanentlyFailed(ctx, claim, statusCode, "endpoint_gone") }
	default:
		return func() error { return w.store.MarkAttemptFailed(ctx, claim, statusCode, "endpoint_rejected") }
	}
}

// Until the payment's older detection another replica sends this endpoint is answered, for at most one request's
// timeout: a replica that stopped mid-send leaves its claim until the lease runs out. The wait and the send fit in the
// lease.
func (w *Worker) awaitDetection(ctx context.Context, claim Claim) {
	for deadline := time.Now().Add(min(w.timeout, w.lease-w.timeout)); time.Now().Before(deadline); {
		var flying bool
		if err := w.inTurn(ctx, func() (err error) {
			flying, err = w.store.DetectionInFlight(ctx, claim)
			return err
		}); err != nil || !flying {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(detectionPoll):
		}
	}
}

func (w *Worker) deliver(
	ctx context.Context,
	claim Claim,
	body []byte,
	signedAt time.Time,
	signature string,
) (int, error) {
	requestContext, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()

	request, err := http.NewRequestWithContext(
		requestContext, http.MethodPost, claim.URL, bytes.NewReader(body),
	)
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", "application/json")
	// Standard Webhooks: the event id is the message id a receiver deduplicates on.
	request.Header.Set("webhook-id", claim.EventID.String())
	request.Header.Set("webhook-timestamp", strconv.FormatInt(signedAt.Unix(), 10))
	request.Header.Set("webhook-signature", signature)
	request.Header.Set("X-Fiatless-Event-Type", claim.EventType)
	request.Header.Set("X-Fiatless-Delivery-Id", claim.DeliveryID.String())
	request.Header.Set("X-Fiatless-Attempt", fmt.Sprint(claim.AttemptCount))
	request.Header.Set("User-Agent", "fiatless-webhooks/1")

	response, err := w.client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	_, _ = io.CopyN(io.Discard, response.Body, maxDrainedResponse)
	return response.StatusCode, nil
}

// The transport's own words: url.Error adds the endpoint's URL, which may carry the merchant's credentials.
func transportCause(err error) string {
	var request *url.Error
	if errors.As(err, &request) && request.Err != nil {
		return request.Err.Error()
	}
	return err.Error()
}

// The exact bytes a delivery sends and signs.
func EnvelopeBody(claim Claim) ([]byte, error) {
	payload := claim.Payload
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	if !json.Valid(payload) {
		return nil, errors.New("stored webhook payload is not valid JSON")
	}
	return json.Marshal(Envelope{
		ID:            claim.EventID,
		Type:          claim.EventType,
		AggregateType: claim.AggregateType,
		AggregateID:   claim.AggregateID,
		SchemaVersion: claim.SchemaVersion,
		OccurredAt:    claim.OccurredAt.UTC(),
		Data:          json.RawMessage(payload),
	})
}
