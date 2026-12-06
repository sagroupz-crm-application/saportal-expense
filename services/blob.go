// Package services — blob.go: S3-compatible storage (AWS S3 / MinIO / GCS).
package services

import (
	"context"
	"fmt"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// BlobConfig carries the S3-compatible connection settings.
type BlobConfig struct {
	Endpoint  string
	Bucket    string
	Region    string
	AccessKey string
	SecretKey string
}

// Blob wraps an S3-compatible client with presign capability.
type Blob struct {
	presign *s3.PresignClient
	bucket  string
}

// NewBlob builds a presign-capable S3 client.
func NewBlob(ctx context.Context, cfg BlobConfig) (*Blob, error) {
	options := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(cfg.Region)}
	// Empty credentials use the AWS default chain (including the ECS task role).
	// Static credentials remain supported for local S3-compatible stores.
	if cfg.AccessKey != "" && cfg.SecretKey != "" {
		options = append(options, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, "")))
	}
	awscfg, err := awsconfig.LoadDefaultConfig(ctx, options...)
	if err != nil {
		return nil, fmt.Errorf("aws config: %w", err)
	}
	client := s3.NewFromConfig(awscfg, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = &cfg.Endpoint // MinIO / custom S3 endpoint
			o.UsePathStyle = true
		}
	})
	return &Blob{presign: s3.NewPresignClient(client), bucket: cfg.Bucket}, nil
}

// UploadURL returns a pre-signed PUT URL valid for 15 minutes.
func (b *Blob) UploadURL(ctx context.Context, key, contentType string) (string, error) {
	out, err := b.presign.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket:      &b.bucket,
		Key:         &key,
		ContentType: &contentType,
	}, s3.WithPresignExpires(15*time.Minute))
	if err != nil {
		return "", err
	}
	return out.URL, nil
}

// DownloadURL returns a pre-signed GET URL valid for 15 minutes.
func (b *Blob) DownloadURL(ctx context.Context, key string) (string, error) {
	out, err := b.presign.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: &b.bucket,
		Key:    &key,
	}, s3.WithPresignExpires(15*time.Minute))
	if err != nil {
		return "", err
	}
	return out.URL, nil
}
