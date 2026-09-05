package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	gormlogger "gorm.io/gorm/logger"

	"fiatless/internal/applog"
)

// slogLogger routes GORM's logging through the process logger. GORM's default
// logger gets three things wrong for a payment gateway, each pinned by
// TestConnectLoggerNeverPrintsBoundParameters:
//
//   - it prints to stdout, outside the configured sink and without a level;
//   - it treats a First()/Take() miss as an error, which the seed's
//     get-then-insert turns into ~30 ERROR lines on every boot;
//   - it interpolates bound parameters into the logged SQL, so a failing
//     outbound statement writes tx hashes and addresses into log aggregation.
//
// The knobs are GORM's own logger.Config so each means what its documentation
// says; ParameterizedQueries takes effect through ParamsFilter, which GORM
// consults before rendering a statement for the log.
type slogLogger struct {
	gormlogger.Config
}

// Logger is the GORM logger every connection in this process installs: Connect
// for the runtime, testutil for test handles (at Error, so nothing but a
// refused statement prints there).
func Logger() gormlogger.Interface {
	return slogLogger{Config: gormlogger.Config{
		SlowThreshold:             200 * time.Millisecond,
		LogLevel:                  gormlogger.Warn,
		IgnoreRecordNotFoundError: true,
		ParameterizedQueries:      true,
	}}
}

func (l slogLogger) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	l.LogLevel = level
	return l
}

func (l slogLogger) Info(ctx context.Context, msg string, args ...any) {
	if l.LogLevel >= gormlogger.Info {
		applog.L().InfoContext(ctx, fmt.Sprintf(msg, args...), slog.String("source", "gorm"))
	}
}

func (l slogLogger) Warn(ctx context.Context, msg string, args ...any) {
	if l.LogLevel >= gormlogger.Warn {
		applog.L().WarnContext(ctx, fmt.Sprintf(msg, args...), slog.String("source", "gorm"))
	}
}

func (l slogLogger) Error(ctx context.Context, msg string, args ...any) {
	if l.LogLevel >= gormlogger.Error {
		applog.L().ErrorContext(ctx, fmt.Sprintf(msg, args...), slog.String("source", "gorm"))
	}
}

func (l slogLogger) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	if l.LogLevel <= gormlogger.Silent {
		return
	}
	elapsed := time.Since(begin)
	switch {
	case err != nil && l.LogLevel >= gormlogger.Error &&
		(!errors.Is(err, gormlogger.ErrRecordNotFound) || !l.IgnoreRecordNotFoundError):
		sql, rows := fc()
		applog.L().ErrorContext(ctx, "database statement failed",
			slog.Any("err", err), slog.String("sql", sql), slog.Int64("rows", rows),
			slog.Duration("elapsed", elapsed))
	case l.SlowThreshold != 0 && elapsed > l.SlowThreshold && l.LogLevel >= gormlogger.Warn:
		sql, rows := fc()
		applog.L().WarnContext(ctx, "slow database statement",
			slog.String("sql", sql), slog.Int64("rows", rows),
			slog.Duration("elapsed", elapsed), slog.Duration("threshold", l.SlowThreshold))
	case l.LogLevel == gormlogger.Info:
		sql, rows := fc()
		applog.L().InfoContext(ctx, "database statement",
			slog.String("sql", sql), slog.Int64("rows", rows), slog.Duration("elapsed", elapsed))
	}
}

// ParamsFilter is what GORM calls before rendering a statement for a log
// line. Returning no parameters leaves the placeholders in place.
func (l slogLogger) ParamsFilter(_ context.Context, sql string, params ...any) (string, []any) {
	if l.ParameterizedQueries {
		return sql, nil
	}
	return sql, params
}
