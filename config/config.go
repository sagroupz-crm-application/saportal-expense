// Package config loads service configuration from environment variables.
package config

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// loadDotEnv populates environment variables from a .env file in the working
// directory when present. Real environment variables always win.
func loadDotEnv() {
	f, err := os.Open(".env")
	if err != nil {
		return // no .env — use process environment only
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if k == "" {
			continue
		}
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
}

// Config is the configuration for this service.
type Config struct {
	Env              string // dev | staging | prod
	ServiceName      string
	HTTPPort         int
	DataServiceURL   string // logic services never touch the DB directly
	InternalToken    string // shared secret for the dataservice API
	RedisURL         string
	JWTSecret        string
	JWTAccessTTL     time.Duration
	JWTRefreshTTL    time.Duration
	BlobEndpoint     string // S3 / MinIO endpoint
	BlobBucket       string
	BlobRegion       string
	BlobAccessKey    string
	BlobSecretKey    string
	SMTPHost         string
	SMTPPort         int
	SMTPUser         string
	SMTPPass         string
	SMTPFrom         string
	GoogleMapsAPIKey string
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func getint(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func getdur(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// Load reads configuration for the given service name.
func Load(serviceName string) Config {
	loadDotEnv()
	return Config{
		Env:              getenv("APP_ENV", "dev"),
		ServiceName:      serviceName,
		HTTPPort:         getint("HTTP_PORT", 8080),
		DataServiceURL:   getenv("DATASERVICE_URL", "http://localhost:8000"),
		InternalToken:    getenv("INTERNAL_TOKEN", "dev-internal-token"),
		RedisURL:         getenv("REDIS_URL", "redis://localhost:6379/0"),
		JWTSecret:        getenv("JWT_SECRET", "dev-secret-change-me"),
		JWTAccessTTL:     getdur("JWT_ACCESS_TTL", 15*time.Minute),
		JWTRefreshTTL:    getdur("JWT_REFRESH_TTL", 7*24*time.Hour),
		BlobEndpoint:     getenv("BLOB_ENDPOINT", ""),
		BlobBucket:       getenv("BLOB_BUCKET", "saportal-docs"),
		BlobRegion:       getenv("BLOB_REGION", "us-east-1"),
		BlobAccessKey:    getenv("BLOB_ACCESS_KEY", ""),
		BlobSecretKey:    getenv("BLOB_SECRET_KEY", ""),
		SMTPHost:         getenv("SMTP_HOST", "localhost"),
		SMTPPort:         getint("SMTP_PORT", 1025),
		SMTPUser:         getenv("SMTP_USER", ""),
		SMTPPass:         getenv("SMTP_PASS", ""),
		SMTPFrom:         getenv("SMTP_FROM", "no-reply@saportal.local"),
		GoogleMapsAPIKey: getenv("GOOGLE_MAPS_API_KEY", ""),
	}
}

// Addr returns the listen address for the HTTP server.
func (c Config) Addr() string { return fmt.Sprintf(":%d", c.HTTPPort) }
