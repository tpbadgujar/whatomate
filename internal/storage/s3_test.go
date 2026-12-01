package storage_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/shridarpatil/whatomate/internal/config"
	"github.com/shridarpatil/whatomate/internal/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// NewS3Client validation: bucket and region required.

func TestNewS3Client_RequiresBucket(t *testing.T) {
	_, err := storage.NewS3Client(&config.StorageConfig{
		S3Region: "us-east-1",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "s3_bucket")
}

func TestNewS3Client_RequiresRegion(t *testing.T) {
	_, err := storage.NewS3Client(&config.StorageConfig{
		S3Bucket: "my-bucket",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "s3_region")
}

func TestNewS3Client_Succeeds_WithBucketAndRegion(t *testing.T) {
	c, err := storage.NewS3Client(&config.StorageConfig{
		S3Bucket: "b",
		S3Region: "us-east-1",
	})
	require.NoError(t, err)
	assert.NotNil(t, c)
}

func TestNewS3Client_AcceptsStaticCredentials(t *testing.T) {
	c, err := storage.NewS3Client(&config.StorageConfig{
		S3Bucket: "b",
		S3Region: "us-east-1",
		S3Key:    "AKIA...",
		S3Secret: "secret",
	})
	require.NoError(t, err)
	assert.NotNil(t, c)
}

// Without s3_key/s3_secret the AWS default credential chain is used, so an
// attached IAM role (or, here, the environment) supplies the credentials.
func TestNewS3Client_UsesDefaultCredentialChain(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAFROMENV")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "envsecret")

	c, err := storage.NewS3Client(&config.StorageConfig{
		S3Bucket: "b",
		S3Region: "us-east-1",
	})
	require.NoError(t, err)

	url, err := c.GetPresignedURL(context.Background(), "recordings/1.wav", 15*time.Minute)
	require.NoError(t, err)
	assert.Contains(t, url, "AKIAFROMENV")
}

func TestS3Client_RejectsTraversalKeys(t *testing.T) {
	c, err := storage.NewS3Client(&config.StorageConfig{
		S3Bucket: "b",
		S3Region: "auto",
		S3Key:    "k",
		S3Secret: "s",
	})
	require.NoError(t, err)

	for _, badKey := range []string{"", " ", "../secret", "images/../secret.png", "images/./a.png", "/"} {
		require.Error(t, c.Upload(context.Background(), badKey, bytes.NewReader([]byte("x")), "text/plain"))
		_, dlErr := c.Download(context.Background(), badKey)
		require.Error(t, dlErr)
	}
}

func TestS3Client_UploadAndDownload(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			objects[r.URL.Path] = body
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			data, ok := objects[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	t.Setenv("AWS_ENDPOINT_URL_S3", srv.URL)

	c, err := storage.NewS3Client(&config.StorageConfig{
		S3Bucket: "whatomate-media",
		S3Region: "auto",
		S3Key:    "r2key",
		S3Secret: "r2secret",
	})
	require.NoError(t, err)

	payload := []byte("hello-cloudflare-r2")
	require.NoError(t, c.Upload(context.Background(), "images/test.png", bytes.NewReader(payload), "image/png"))

	got, err := c.Download(context.Background(), "images/test.png")
	require.NoError(t, err)
	assert.Equal(t, payload, got)

	_, err = c.Download(context.Background(), "images/missing.png")
	require.ErrorIs(t, err, os.ErrNotExist)
}
