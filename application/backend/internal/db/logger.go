package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	gormlogger "gorm.io/gorm/logger"

	"github.com/devforth/fiatless/application/backend/internal/applog"
)

// GORM's default logger interpolates bound parameters into the SQL; this one keeps them out of logs.
type slogLogger struct {
	gormlogger.Config
}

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

// GORM calls this before logging a statement; returning no params keeps the placeholders.
func (l slogLogger) ParamsFilter(_ context.Context, sql string, params ...any) (string, []any) {
	if l.ParameterizedQueries {
		return sql, nil
	}
	return sql, params
}
