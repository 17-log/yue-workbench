package signing

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestTransitRereadsRotatedTokenAndNeverFollowsRedirect(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	var calls, redirected atomic.Int32
	service := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sink" {
			redirected.Add(1)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path != "/v1/transit/sign/workbench" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		n := calls.Add(1)
		expectedToken := "original"
		if n > 1 {
			expectedToken = "replacement"
		}
		if r.Header.Get("X-Vault-Token") != expectedToken {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if n > 2 {
			http.Redirect(w, r, "/sink", http.StatusTemporaryRedirect)
			return
		}
		var q struct {
			Input   []byte `json:"input"`
			Version int    `json:"key_version"`
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.Version != 2 || len(q.Input) == 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		encoded := base64.StdEncoding.EncodeToString(ed25519.Sign(key, q.Input))
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"signature": "vault:v2:" + encoded}})
	}))
	defer service.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	signer, err := OpenTransit(ctx, TransitConfig{Address: service.URL, KeyName: "workbench", KeyVersion: 2, TokenFile: tokenFile}, pub, service.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(tokenFile, []byte("replacement\n"), 0600); err != nil {
		t.Fatal(err)
	}
	content := []byte("lease content")
	signature, err := signer.Sign(ctx, content)
	if err != nil || !ed25519.Verify(pub, content, signature) {
		t.Fatalf("rotated token did not sign the original content: %v", err)
	}
	if _, err = signer.Sign(ctx, content); err == nil || redirected.Load() != 0 {
		t.Fatalf("signer accepted redirect or forwarded credentials: %v", err)
	}
}
