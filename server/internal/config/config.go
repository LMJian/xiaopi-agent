package config

import (
	"encoding/base64"
	"errors"
	"net"
	"net/url"
	"os"
)

type Config struct {
	HTTPAddr, DatabaseURL string
	DataKey               []byte
}

func Load() (Config, error) {
	c := Config{HTTPAddr: os.Getenv("HTTP_ADDR"), DatabaseURL: os.Getenv("DATABASE_URL")}
	if c.HTTPAddr == "" {
		c.HTTPAddr = "127.0.0.1:8080"
	}
	if _, _, err := net.SplitHostPort(c.HTTPAddr); err != nil {
		return c, errors.New("HTTP_ADDR must be host:port")
	}
	u, err := url.Parse(c.DatabaseURL)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		return c, errors.New("DATABASE_URL must be a PostgreSQL URL")
	}
	c.DataKey, err = base64.StdEncoding.DecodeString(os.Getenv("APP_DATA_KEY"))
	if err != nil || len(c.DataKey) != 32 {
		return c, errors.New("APP_DATA_KEY must be a base64 encoded 32-byte key")
	}
	return c, nil
}
