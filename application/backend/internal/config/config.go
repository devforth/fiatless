package config

import (
	"context"
	"fmt"

	"github.com/sethvargo/go-envconfig"
)

type Mode string

const (
	ModeTestnet Mode = "testnet"
	ModeMainnet Mode = "mainnet"
)

type Config struct {
	Port     string         `env:"PORT, default=8080"`
	Database DatabaseConfig `env:", prefix=DATABASE_"`
	Mode     Mode           `env:"MODE, default=testnet"`
}

type DatabaseConfig struct {
	DSN      string `env:"DSN"`
	Host     string `env:"HOST, default=localhost"`
	User     string `env:"USER, default=fiatless"`
	Password string `env:"PASSWORD, default=fiatless"`
	Name     string `env:"NAME, default=fiatless"`
	Port     string `env:"PORT, default=5432"`
	SSLMode  string `env:"SSLMODE, default=disable"`
	TimeZone string `env:"TIMEZONE, default=UTC"`
}

func (c DatabaseConfig) ConnectionString() string {
	if c.DSN != "" {
		return c.DSN
	}
	return fmt.Sprintf("host=%s user=%s password=%s dbname=%s port=%s sslmode=%s TimeZone=%s",
		c.Host,
		c.User,
		c.Password,
		c.Name,
		c.Port,
		c.SSLMode,
		c.TimeZone,
	)
}

func LoadConfig() (*Config, error) {
	var c Config
	if err := envconfig.Process(context.Background(), &c); err != nil {
		return nil, err
	}
	return &c, nil
}
