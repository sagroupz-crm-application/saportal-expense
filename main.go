// Expense service: km-based travel expenses, claims, two-tier approvals.
// Standalone microservice — build & host independently.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"time"

	"expense/config"
	"expense/handler"
	"expense/routes"
	"expense/services"
)

func main() {
	cfg := config.Load("expense")
	ctx := context.Background()

	pool, err := services.Connect(ctx, cfg.DataServiceURL, cfg.InternalToken)
	if err != nil {
		slog.Error("dataservice connect failed", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	jwtm := services.NewManager(cfg.JWTSecret, cfg.JWTAccessTTL, cfg.JWTRefreshTTL)

	// Receipt storage is optional in dev: without BLOB_BUCKET the upload-sign
	// endpoint returns a clear error while everything else keeps working.
	// Native S3 uses an empty endpoint and ECS task-role credentials.
	var blob *services.Blob
	if cfg.BlobBucket != "" {
		b, err := services.NewBlob(ctx, services.BlobConfig{
			Endpoint:  cfg.BlobEndpoint,
			Bucket:    cfg.BlobBucket,
			Region:    cfg.BlobRegion,
			AccessKey: cfg.BlobAccessKey,
			SecretKey: cfg.BlobSecretKey,
		})
		if err != nil {
			slog.Error("blob client failed", "err", err)
			os.Exit(1)
		}
		blob = b
	}
	h := &handler.Handler{DB: pool, Blob: blob}

	srv := &http.Server{
		Addr:              cfg.Addr(),
		Handler:           routes.New(h, jwtm),
		ReadHeaderTimeout: 5 * time.Second,
	}
	slog.Info("expense listening", "addr", cfg.Addr())
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("serve failed", "err", err)
		os.Exit(1)
	}
}
