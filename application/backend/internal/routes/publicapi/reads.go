package publicapi

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

// What the merchant API's reads take of the api's 25 database connections, which its lanes share. The cap is what
// protects the lanes: a deadline alone frees a connection for the next slow read that waits for it.
const (
	readsAtOnce  = 10
	readDeadline = 15 * time.Second
)

// A read waits its turn and answers inside one deadline, or is cut and answers 503.
func (h *Handler) read(handler apiHandler) http.HandlerFunc {
	return adaptError(func(w http.ResponseWriter, r *http.Request) error {
		ctx, cancel := context.WithTimeout(r.Context(), readDeadline)
		defer cancel()
		var err error
		select {
		case h.reads <- struct{}{}:
			done := sync.OnceFunc(func() { <-h.reads })
			defer done()
			err = handler(&readWriter{ResponseWriter: w, done: done}, r.WithContext(ctx))
		case <-ctx.Done():
			err = ctx.Err()
		}
		if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return apiError(http.StatusServiceUnavailable, errorCodeServiceUnavailable,
				"the read took too long; ask for fewer rows or a narrower filter, or retry later", err)
		}
		return err
	})
}

// Gives the read's turn back as its answer starts: a client that takes the answer slowly holds none.
type readWriter struct {
	http.ResponseWriter
	done func()
}

func (w *readWriter) WriteHeader(status int) {
	w.done()
	w.ResponseWriter.WriteHeader(status)
}
