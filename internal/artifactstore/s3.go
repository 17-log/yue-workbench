package artifactstore

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type S3Config struct {
	Endpoint, Bucket, AccessKey, SecretKey, Region string
}

type S3 struct {
	client *minio.Client
	bucket string
}

func OpenS3(cfg S3Config) (*S3, error) {
	address, err := url.Parse(cfg.Endpoint)
	if err != nil || address.Hostname() == "" || address.User != nil || address.RawQuery != "" ||
		address.Fragment != "" || strings.Trim(address.Path, "/") != "" {
		return nil, errors.New("invalid S3 endpoint")
	}
	loopback := address.Hostname() == "localhost" || net.ParseIP(address.Hostname()).IsLoopback()
	if address.Scheme != "https" && !(address.Scheme == "http" && loopback) {
		return nil, errors.New("S3 requires a TLS endpoint")
	}
	if cfg.Bucket == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("S3 bucket and service credentials are required")
	}
	client, err := minio.New(address.Host, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: address.Scheme == "https", Region: cfg.Region, BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		return nil, errors.New("cannot initialize S3 client")
	}
	return &S3{client, cfg.Bucket}, nil
}

func (s *S3) Put(ctx context.Context, tenant, digest string, file *os.File, size int64) error {
	key, err := objectKey(tenant, digest)
	if err != nil {
		return err
	}
	_, err = s.client.PutObject(ctx, s.bucket, key, file, size, minio.PutObjectOptions{ContentType: "application/octet-stream"})
	return err
}

func (s *S3) Open(ctx context.Context, tenant, digest string) (io.ReadCloser, error) {
	key, err := objectKey(tenant, digest)
	if err != nil {
		return nil, err
	}
	object, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	if _, err = object.Stat(); err != nil {
		object.Close()
		return nil, err
	}
	return object, nil
}

func (s *S3) Delete(ctx context.Context, scope, digest string) error {
	key, err := objectKey(scope, digest)
	if err != nil {
		return err
	}
	return s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
}
