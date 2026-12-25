package agent

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	syncatomic "sync/atomic"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
)

func TestRuntimeDownloadRetriesSafeTransfers(t *testing.T) {
	const archive = "approved archive contents"
	sum := sha512.Sum512([]byte(archive))
	pin := protocol.RuntimePin{
		Size: int64(len(archive)), SHA256: protocol.SHA([]byte(archive)),
		Integrity: base64.StdEncoding.EncodeToString(sum[:]),
	}
	for _, fixture := range []struct {
		name, first, wantCode string
		calls                 int32
		phases                []string
	}{
		{"partial response", "partial", "", 2, []string{"downloading", "download_retry_wait", "downloading", "verifying"}},
		{"temporary HTTP failure", "temporary", "", 2, []string{"downloading", "download_retry_wait", "downloading", "verifying"}},
		{"repeated HTTP failure", "always", "ARTIFACT_DOWNLOAD_UNAVAILABLE", 3, []string{"downloading", "download_retry_wait", "downloading", "download_retry_wait", "downloading"}},
		{"changed bytes", "corrupt", "ARTIFACT_DIGEST_INVALID", 1, []string{"downloading", "verifying"}},
		{"wrong size", "size", "ARTIFACT_DIGEST_INVALID", 1, []string{"downloading"}},
		{"revoked authorization", "denied", "ARTIFACT_DOWNLOAD_DENIED", 1, []string{"downloading"}},
		{"lease lost before retry", "lease", "TASK_LEASE_LOST", 1, []string{"downloading", "download_retry_wait"}},
		{"canceled during wait", "canceled", "context canceled", 1, []string{"downloading", "download_retry_wait"}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			t.Parallel()
			var requests syncatomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := requests.Add(1)
				if r.Header.Get("Accept-Encoding") != "identity" || r.Header.Get("Range") != "" {
					t.Error("expected a fresh transfer in the original encoding")
				}
				body, size := archive, len(archive)
				if attempt == 1 || fixture.first == "always" {
					switch fixture.first {
					case "partial", "lease", "canceled":
						body = archive[:8]
					case "temporary", "always":
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					case "corrupt":
						body = strings.Repeat("x", size)
					case "size":
						body, size = "unexpected size", len("unexpected size")
					case "denied":
						w.WriteHeader(http.StatusForbidden)
						return
					}
				}
				w.Header().Set("Content-Length", strconv.Itoa(size))
				_, _ = io.WriteString(w, body)
			}))
			defer server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			file, err := os.Create(filepath.Join(t.TempDir(), "archive"))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			var phases []string
			err = downloadRuntime(ctx, file, pin, func(ctx context.Context) (io.ReadCloser, error) {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
				if err != nil {
					return nil, err
				}
				return archiveResponse(server.Client(), req, pin.Size)
			}, func() error {
				if fixture.first == "lease" && requests.Load() > 0 {
					return leaseLost
				}
				return nil
			}, func(stage string) error {
				phases = append(phases, stage)
				if fixture.first == "canceled" && stage == "download_retry_wait" {
					cancel()
				}
				return nil
			})
			if requests.Load() != fixture.calls || !slices.Equal(phases, fixture.phases) {
				t.Fatalf("requests %d and phases %v", requests.Load(), phases)
			}
			if fixture.wantCode != "" {
				if err == nil || !strings.HasPrefix(err.Error(), fixture.wantCode) {
					t.Fatalf("wanted %s, got %v", fixture.wantCode, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(file)
			if err != nil || string(data) != archive {
				t.Fatalf("verified archive: %q, %v", data, err)
			}
		})
	}
}

func TestInterruptedRuntimeArchiveIsDiscardedBeforeRetrying(t *testing.T) {
	a := Agent{Dir: t.TempDir()}
	parent := a.runtimeParent()
	if err := os.MkdirAll(parent, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, ".runtime-download")
	if err := os.WriteFile(path, []byte("partial old archive"), 0600); err != nil {
		t.Fatal(err)
	}
	err := a.installRuntime(context.Background(), protocol.RuntimePin{}, func(context.Context) (io.ReadCloser, error) {
		return nil, errArchiveDigest
	}, func() error { return nil }, func(stage string) error {
		if data, err := os.ReadFile(path); err != nil || len(data) != 0 {
			t.Fatalf("download slot reused stale bytes: %q, %v", data, err)
		}
		return nil
	})
	if !errors.Is(err, errArchiveDigest) {
		t.Fatal(err)
	}
	if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("archive remained after failed validation: %v", err)
	}
}
