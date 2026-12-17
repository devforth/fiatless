package httpclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// ErrStalled is an answer that stopped arriving: nothing came for the transport's idle time.
var ErrStalled = errors.New("the answer stopped arriving")

// StallTransport stops a request that receives nothing for Idle, before its headers or between any two reads of
// its body. One that keeps receiving runs to the caller's own deadline, as a fixed timeout would not let it.
// net/http reports the cancellation's cause, ErrStalled, not context.Canceled, which callers read as a shutdown.
type StallTransport struct {
	// nil uses DefaultTransport.
	Base http.RoundTripper
	Idle time.Duration
}

func (t StallTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	base := t.Base
	if base == nil {
		base = DefaultTransport
	}
	ctx, cancel := context.WithCancelCause(request.Context())
	timer := time.AfterFunc(t.Idle, func() { cancel(fmt.Errorf("%w for %s", ErrStalled, t.Idle)) })
	response, err := base.RoundTrip(request.WithContext(ctx))
	if err != nil {
		timer.Stop()
		cancel(nil)
		return nil, err
	}
	timer.Reset(t.Idle)
	response.Body = &stallBody{ReadCloser: response.Body, cancel: cancel, timer: timer, idle: t.Idle}
	return response, nil
}

type stallBody struct {
	io.ReadCloser
	cancel context.CancelCauseFunc
	timer  *time.Timer
	idle   time.Duration
}

func (b *stallBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.timer.Reset(b.idle)
	}
	return n, err
}

func (b *stallBody) Close() error {
	b.timer.Stop()
	b.cancel(nil)
	return b.ReadCloser.Close()
}
