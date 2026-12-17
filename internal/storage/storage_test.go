package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

// 用实际 SDK 验证条件头和请求体, 首次 PUT 失败前先完整读取内容.
func TestCreateConditionalPut(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		code        string
		head, retry int
		wantErr     bool
		conflict    bool
	}{
		{"supported", 200, "", 0, 0, false, false},
		{"B2", 501, "NotImplemented", 404, 200, false, false},
		{"bare 501", 501, "", 404, 200, false, false},
		{"existing object", 501, "NotImplemented", 200, 0, true, true},
		{"no head permission", 501, "NotImplemented", 403, 0, true, false},
		{"head failure", 501, "NotImplemented", 500, 0, true, false},
		{"retry denied", 501, "NotImplemented", 404, 403, true, false},
		{"denied", 403, "AccessDenied", 0, 0, true, false},
		{"invalid", 400, "InvalidRequest", 0, 0, true, false},
		{"precondition", 412, "PreconditionFailed", 0, 0, true, true},
		{"conflict", 409, "ConditionalRequestConflict", 0, 0, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const payload = "backup\x00data"
			var mu sync.Mutex
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				requests = append(requests, req.Method)
				if req.URL.Path != "/bucket/rss/initialized.json" {
					t.Errorf("wrong path %q", req.URL.Path)
				}
				if req.Method == http.MethodHead && tc.head != 0 {
					w.WriteHeader(tc.head)
					return
				}
				if req.Method != http.MethodPut {
					t.Errorf("unexpected %s", req.Method)
					w.WriteHeader(400)
					return
				}
				body, err := io.ReadAll(req.Body)
				if err != nil || string(body) != payload {
					t.Errorf("body %q, %v", body, err)
				}
				if len(requests) == 1 {
					if req.Header.Get("If-None-Match") != "*" {
						t.Error("missing condition")
					}
					w.WriteHeader(tc.status)
					if tc.code != "" {
						fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", tc.code)
					}
					return
				}
				if req.Header.Values("If-None-Match") != nil || tc.retry == 0 {
					t.Error("unexpected retry")
					w.WriteHeader(400)
					return
				}
				w.WriteHeader(tc.retry)
			}))
			defer server.Close()
			// 固定每次 API 调用只发一次请求, 避免 SDK 对 500 的退避重试干扰调用顺序断言.
			sdk := s3.NewFromConfig(aws.Config{
				Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
			}, func(o *s3.Options) {
				o.UsePathStyle = true
				o.BaseEndpoint = aws.String(server.URL)
				o.Retryer = aws.NopRetryer{}
			})
			client := S3{Client: sdk, Bucket: "bucket", Prefix: "rss"}
			err := client.Create(context.Background(), "initialized.json", []byte(payload))
			if (err != nil) != tc.wantErr || errors.Is(err, ErrAlreadyExists) != tc.conflict {
				t.Fatalf("unexpected result: %v", err)
			}
			want := []string{"PUT"}
			if tc.head != 0 {
				want = append(want, "HEAD")
			}
			if tc.retry != 0 {
				want = append(want, "PUT")
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(requests, want) {
				t.Errorf("requests %v, want %v", requests, want)
			}
		})
	}
}

// 部分兼容服务在 SDK 错误中只返回错误码.
func TestMissingObjectCodes(t *testing.T) {
	for _, code := range []string{"NoSuchKey", "NotFound", "NoSuchBucket", "AccessDenied"} {
		err := &smithy.GenericAPIError{Code: code}
		if isMissingObject(err) != (code == "NoSuchKey" || code == "NotFound") {
			t.Errorf("unexpected missing result for %s", code)
		}
	}
}

func TestManagerScope(t *testing.T) {
	s := S3{Client: nil, Bucket: "b", Prefix: "rss"}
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
