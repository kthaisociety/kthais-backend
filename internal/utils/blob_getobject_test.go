package utils

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// newTestStore points a BlobStore at a local fake S3 server. httpClient may be
// nil to use the SDK's default.
func newTestStore(t *testing.T, endpoint string, httpClient s3.HTTPClient) BlobStore {
	t.Helper()
	client := s3.New(s3.Options{
		Region:       "us-east-1",
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
		BaseEndpoint: aws.String(endpoint),
		UsePathStyle: true,
		HTTPClient:   httpClient,
		// One attempt: a retry would hide what the first response did.
		RetryMaxAttempts: 1,
	})
	return BlobStore{client: client, BucketName: "test-bucket"}
}

// A body that breaks off mid-read must come back as an error, not as an
// empty object with a nil error.
func TestGetObjectReturnsBodyReadError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Promise 100 bytes, send 5, then drop the connection.
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("response writer cannot hijack")
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\nContent-Length: 100\r\n\r\nhello")
		buf.Flush()
	}))
	defer srv.Close()

	store := newTestStore(t, srv.URL, nil)
	data, err := store.GetObject("some-key")
	if err == nil {
		t.Fatalf("GetObject err = nil, want a read error (data %q)", data)
	}
	if len(data) != 0 {
		t.Errorf("GetObject data = %q, want empty on error", data)
	}
}

// closeTracker records whether the response body handed to the SDK was closed.
type closeTracker struct {
	io.ReadCloser
	closed *atomic.Bool
}

func (c closeTracker) Close() error {
	c.closed.Store(true)
	return c.ReadCloser.Close()
}

type trackingTransport struct {
	base   http.RoundTripper
	closed *atomic.Bool
}

func (tt trackingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := tt.base.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	resp.Body = closeTracker{ReadCloser: resp.Body, closed: tt.closed}
	return resp, nil
}

// GetObject must close the response body, on success and after a read error,
// so the connection is released.
func TestGetObjectClosesBody(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		wantErr bool
	}{
		{
			name: "success",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				io.WriteString(w, "hello world")
			},
		},
		{
			name: "read error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				conn, buf, err := w.(http.Hijacker).Hijack()
				if err != nil {
					return
				}
				defer conn.Close()
				buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nhello")
				buf.Flush()
			},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			var closed atomic.Bool
			httpClient := &http.Client{Transport: trackingTransport{base: http.DefaultTransport, closed: &closed}}
			store := newTestStore(t, srv.URL, httpClient)

			data, err := store.GetObject("some-key")
			if (err != nil) != tc.wantErr {
				t.Fatalf("GetObject err = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && string(data) != "hello world" {
				t.Errorf("GetObject data = %q, want %q", data, "hello world")
			}
			if !closed.Load() {
				t.Error("GetObject did not close the response body")
			}
		})
	}
}
