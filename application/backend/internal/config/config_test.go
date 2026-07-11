package config

import (
	"context"
	"testing"

	"github.com/sethvargo/go-envconfig"
)

func TestDatabaseConfigConnectionStringDefaults(t *testing.T) {
	cfg := loadConfigFromMap(t, nil)

	want := "host=localhost user=fiatless password=fiatless dbname=fiatless port=5432 sslmode=disable TimeZone=UTC"
	if got := cfg.Database.ConnectionString(); got != want {
		t.Fatalf("ConnectionString() = %q, want %q", got, want)
	}
}

func TestDatabaseConfigConnectionStringUsesDSNOverride(t *testing.T) {
	cfg := loadConfigFromMap(t, map[string]string{
		"DATABASE_DSN": "host=db user=custom password=secret dbname=payments port=5433 sslmode=require TimeZone=Europe/Kyiv",
	})

	want := "host=db user=custom password=secret dbname=payments port=5433 sslmode=require TimeZone=Europe/Kyiv"
	if got := cfg.Database.ConnectionString(); got != want {
		t.Fatalf("ConnectionString() = %q, want %q", got, want)
	}
}

func TestDatabaseConfigConnectionStringUsesGranularEnv(t *testing.T) {
	cfg := loadConfigFromMap(t, map[string]string{
		"DATABASE_HOST":     "db",
		"DATABASE_USER":     "app",
		"DATABASE_PASSWORD": "secret",
		"DATABASE_NAME":     "payments",
		"DATABASE_PORT":     "5433",
		"DATABASE_SSLMODE":  "require",
		"DATABASE_TIMEZONE": "Europe/Kyiv",
	})

	want := "host=db user=app password=secret dbname=payments port=5433 sslmode=require TimeZone=Europe/Kyiv"
	if got := cfg.Database.ConnectionString(); got != want {
		t.Fatalf("ConnectionString() = %q, want %q", got, want)
	}
}

func loadConfigFromMap(t *testing.T, env map[string]string) Config {
	t.Helper()

	var cfg Config
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target:   &cfg,
		Lookuper: envconfig.MapLookuper(env),
	}); err != nil {
		t.Fatalf("process config: %v", err)
	}
	return cfg
}
