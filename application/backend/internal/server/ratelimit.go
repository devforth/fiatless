package server

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"gorm.io/gorm"

	"fiatless/internal/apiauth"
)

// The 429 contract, in one place.
//
// Every authenticated response carries the three RateLimit-* headers for the
// binding ceiling — the one closest to being exceeded, which may be the key's
// or the whole project's. A client that reads them never has to be refused to
// discover its budget.
//
// A refusal adds Retry-After, in seconds, which is the only header a client is
// required to honour: wait that long, then retry. Retrying sooner is counted
// and refused again, because the counter is incremented before the verdict —
// a client cannot spend its way out by hammering.
const (
	headerRateLimit          = "RateLimit-Limit"
	headerRateLimitRemaining = "RateLimit-Remaining"
	headerRateLimitReset     = "RateLimit-Reset"
	headerRetryAfter         = "Retry-After"
)

// rateVerdict is the outcome for one request, already reduced to the binding
// subject.
type rateVerdict struct {
	limit      int
	remaining  int
	resetAfter int
	allowed    bool
}

func (v rateVerdict) apply(header http.Header) {
	header.Set(headerRateLimit, strconv.Itoa(v.limit))
	header.Set(headerRateLimitRemaining, strconv.Itoa(v.remaining))
	header.Set(headerRateLimitReset, strconv.Itoa(v.resetAfter))
	if !v.allowed {
		header.Set(headerRetryAfter, strconv.Itoa(v.resetAfter))
	}
}

type rateCounterRow struct {
	SubjectType  string `gorm:"column:subject_type"`
	RequestCount int64  `gorm:"column:request_count"`
	LimitPerMin  int    `gorm:"column:limit_per_minute"`
	ResetAfter   int    `gorm:"column:reset_after"`
}

// consumeRateLimit counts one request against both the key's and the project's
// fixed one-minute window and returns the binding verdict.
//
// The counters live in PostgreSQL, not in this process. An in-process counter
// is per-replica: behind N replicas a single client observes N x the limit an
// operator set, and no replica can see that the client is over budget. Since
// every authenticated request already resolved its credential from this
// database, the counter costs one more statement on a connection that is
// already open.
//
// ponytail: fixed minute window. A client that spends its allowance at :59 and
// again at :00 briefly sees 2x inside one rolling minute. Upgrade path is a
// sliding window, which needs per-request timestamps and something to bound
// them; nothing yet justifies that.
func consumeRateLimit(ctx context.Context, db *gorm.DB, principal apiauth.Principal) (rateVerdict, error) {
	keyLimit, projectLimit := principal.RateLimits()
	if keyLimit <= 0 || projectLimit <= 0 {
		return rateVerdict{}, fmt.Errorf("principal %q carries no rate limits", principal.KeyID())
	}

	var rows []rateCounterRow
	// Both subjects move in one statement, ordered by subject_type, so every
	// replica takes the two rows in the same order and concurrent requests
	// queue instead of deadlocking.
	//
	// window_start is the database's own clock_timestamp(), never this
	// process's: replicas whose clocks disagree would otherwise disagree about
	// which minute a request belongs to and each grant a fresh allowance.
	err := db.WithContext(ctx).Raw(`
		WITH subject (subject_type, subject_id, limit_per_minute) AS (
			VALUES ('api_key', ?::text, ?::int), ('project', ?::text, ?::int)
		), counted AS (
			INSERT INTO api_rate_limit_counters AS counter
				(subject_type, subject_id, window_start, request_count)
			SELECT subject.subject_type, subject.subject_id,
			       date_trunc('minute', clock_timestamp()), 1
			  FROM subject
			 ORDER BY subject.subject_type
			ON CONFLICT (subject_type, subject_id) DO UPDATE
			   SET request_count = CASE
			           WHEN counter.window_start = EXCLUDED.window_start
			           THEN counter.request_count + 1
			           ELSE 1
			       END,
			       window_start = EXCLUDED.window_start
			RETURNING counter.subject_type, counter.request_count, counter.window_start
		)
		SELECT counted.subject_type,
		       counted.request_count,
		       subject.limit_per_minute,
		       GREATEST(1, ceil(extract(epoch FROM
		           counted.window_start + interval '1 minute' - clock_timestamp()))::int
		       ) AS reset_after
		  FROM counted
		  JOIN subject ON subject.subject_type = counted.subject_type
	`, principal.KeyID(), keyLimit, principal.ProjectID().String(), projectLimit).
		Scan(&rows).Error
	if err != nil {
		return rateVerdict{}, fmt.Errorf("consume API rate limit: %w", err)
	}
	if len(rows) != 2 {
		// Both subjects must be counted. One row means the statement stopped
		// counting a subject, and a limiter that silently stops counting looks
		// exactly like a client that stopped calling.
		return rateVerdict{}, fmt.Errorf("consume API rate limit: counted %d subjects, want 2", len(rows))
	}

	verdict := rateVerdict{allowed: true}
	for index, row := range rows {
		remaining := row.LimitPerMin - int(row.RequestCount)
		if remaining < 0 {
			remaining = 0
		}
		if int(row.RequestCount) > row.LimitPerMin {
			verdict.allowed = false
		}
		// The binding subject is the scarcest one; ties keep the first, which is
		// stable because the rows are ordered by subject_type.
		if index == 0 || remaining < verdict.remaining {
			verdict.limit = row.LimitPerMin
			verdict.remaining = remaining
			verdict.resetAfter = row.ResetAfter
		}
	}
	return verdict, nil
}
