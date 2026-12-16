package storage

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type fake struct{}

func (fake) ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	return &s3.ListObjectsV2Output{}, nil
}
func (fake) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return nil, nil
}
func (fake) PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	return nil, nil
}
func (fake) DeleteObject(context.Context, *s3.DeleteObjectInput, ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	return nil, nil
}
func TestManagerScope(t *testing.T) {
	s := S3{Client: fake{}, Bucket: "b", Prefix: "rss"}
	for _, k := range []string{"bootstrap/x", "imports/extensions/x", "initialized.json", "litestream/a", "../backups/x.json"} {
		if e := s.Delete(context.Background(), k); e == nil {
			t.Errorf("allowed delete %q", k)
		}
	}
	for _, k := range []string{"bootstrap/x", "imports/x", "litestream/x"} {
		if e := s.Create(context.Background(), k, nil); e == nil {
			t.Errorf("allowed create %q", k)
		}
	}
}
