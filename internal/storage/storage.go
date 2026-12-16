// Package storage confines all manager objects to a validated instance prefix.
package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"freshrss-litestream-pass/internal/config"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

var ErrNotFound = errors.New("object not found")
var ErrAlreadyExists = errors.New("object already exists")
var ErrTooLarge = errors.New("object exceeds limit")

type Store interface {
	List(context.Context, string) ([]string, error)
	Get(context.Context, string, int64) ([]byte, error)
	Create(context.Context, string, []byte) error
	Delete(context.Context, string) error
}
type API interface {
	ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	DeleteObject(context.Context, *s3.DeleteObjectInput, ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
}
type S3 struct {
	Client         API
	Bucket, Prefix string
}

func New(c config.Config) *S3 {
	client := s3.NewFromConfig(aws.Config{Region: c.Region, Credentials: credentials.NewStaticCredentialsProvider(c.AccessKey, c.SecretKey, ""), HTTPClient: &http.Client{Timeout: 60 * time.Second}}, func(o *s3.Options) {
		o.UsePathStyle = c.PathStyle
		if c.Endpoint != "" {
			o.BaseEndpoint = aws.String(c.Endpoint)
		}
	})
	return &S3{client, c.Bucket, c.Prefix}
}
func (s *S3) key(rel string) (string, error) {
	if !config.SafePath(s.Prefix) || !config.SafePath(rel) {
		return "", fmt.Errorf("unsafe object key")
	}
	return s.Prefix + "/" + rel, nil
}
func (s *S3) List(ctx context.Context, prefix string) ([]string, error) {
	if prefix != "" {
		prefix = strings.TrimSuffix(prefix, "/")
		if !config.SafePath(prefix) {
			return nil, fmt.Errorf("unsafe list prefix")
		}
		prefix += "/"
	}
	if !config.SafePath(s.Prefix) {
		return nil, fmt.Errorf("unsafe instance prefix")
	}
	base := s.Prefix + "/"
	p := s3.NewListObjectsV2Paginator(s.Client, &s3.ListObjectsV2Input{Bucket: aws.String(s.Bucket), Prefix: aws.String(base + prefix)})
	var keys []string
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, obj := range page.Contents {
			k := aws.ToString(obj.Key)
			if !strings.HasPrefix(k, base+prefix) {
				return nil, fmt.Errorf("listing escaped prefix")
			}
			keys = append(keys, strings.TrimPrefix(k, base))
		}
	}
	return keys, nil
}
func (s *S3) Get(ctx context.Context, rel string, limit int64) ([]byte, error) {
	key, err := s.key(rel)
	if err != nil {
		return nil, err
	}
	if limit < 1 {
		return nil, ErrTooLarge
	}
	out, err := s.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key)})
	if err != nil {
		var api smithy.APIError
		if errors.As(err, &api) && (api.ErrorCode() == "NoSuchKey" || api.ErrorCode() == "NotFound") {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer out.Body.Close()
	if out.ContentLength != nil && *out.ContentLength > limit {
		return nil, ErrTooLarge
	}
	b, err := io.ReadAll(io.LimitReader(out.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, ErrTooLarge
	}
	return b, nil
}
func (s *S3) Create(ctx context.Context, rel string, b []byte) error {
	if rel != "initialized.json" && !strings.HasPrefix(rel, "backups/") {
		return fmt.Errorf("manager writes only initialization marker and backups")
	}
	key, err := s.key(rel)
	if err != nil {
		return err
	}
	_, err = s.Client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key), Body: bytes.NewReader(b), IfNoneMatch: aws.String("*")})
	if err != nil {
		var api smithy.APIError
		if errors.As(err, &api) && (api.ErrorCode() == "PreconditionFailed" || api.ErrorCode() == "ConditionalRequestConflict") {
			return ErrAlreadyExists
		}
	}
	return err
}
func (s *S3) Delete(ctx context.Context, rel string) error {
	// bootstrap, imports, initialized.json and litestream are NEVER deleted here.
	if !strings.HasPrefix(rel, "backups/") || strings.Count(rel, "/") != 1 || (!strings.HasSuffix(rel, ".json") && !strings.HasSuffix(rel, ".tar.gz")) {
		return fmt.Errorf("refusing deletion outside backup objects")
	}
	key, err := s.key(rel)
	if err != nil {
		return err
	}
	_, err = s.Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key)})
	return err
}
