package signing

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

type TransitConfig struct {
	Address, KeyName, TokenFile string
	KeyVersion                  int
}

type Transit struct {
	endpoint, tokenSource string
	version               int
	key                   ed25519.PublicKey
	client                *http.Client
}

var transitKeyName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)

func OpenTransit(ctx context.Context, cfg TransitConfig, key ed25519.PublicKey, transport http.RoundTripper) (*Transit, error) {
	address, err := url.Parse(cfg.Address)
	if err != nil || address.Scheme != "https" || address.Hostname() == "" || address.User != nil ||
		(address.Path != "" && address.Path != "/") || address.RawQuery != "" || address.ForceQuery || strings.Contains(cfg.Address, "#") ||
		!transitKeyName.MatchString(cfg.KeyName) || cfg.KeyVersion < 1 || cfg.TokenFile == "" || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("configure HTTPS OpenBao Transit, a named Ed25519 key version and a token file")
	}
	t := &Transit{
		endpoint: address.JoinPath("/v1/transit/sign", cfg.KeyName).String(), tokenSource: cfg.TokenFile, version: cfg.KeyVersion, key: key,
		client: &http.Client{Transport: transport, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
	challenge := append([]byte("YUE/transit-key-check/v1\x00"), protocol.Random(32)...)
	if _, err := t.Sign(ctx, challenge); err != nil {
		return nil, fmt.Errorf("verify OpenBao signing key: %w", err)
	}
	return t, nil
}

func (t *Transit) PublicKey() ed25519.PublicKey { return t.key }

func (t *Transit) Sign(ctx context.Context, message []byte) ([]byte, error) {
	token, err := ReadFile(t.tokenSource, 8<<10)
	if err != nil {
		return nil, errors.New("cannot read OpenBao token file")
	}
	credential := strings.TrimSpace(string(token))
	if credential == "" || strings.IndexFunc(credential, func(c rune) bool { return c < '!' || c > '~' }) >= 0 {
		return nil, errors.New("invalid OpenBao token")
	}
	body, err := json.Marshal(struct {
		Input   string `json:"input"`
		Version int    `json:"key_version"`
	}{base64.StdEncoding.EncodeToString(message), t.version})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Vault-Token", credential)
	response, err := t.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OpenBao signing returned HTTP %d", response.StatusCode)
	}
	var answer struct {
		Data struct{ Signature string }
	}
	if err = json.NewDecoder(io.LimitReader(response.Body, 16<<10)).Decode(&answer); err != nil {
		return nil, errors.New("invalid OpenBao signing response")
	}
	prefix := "vault:v" + strconv.Itoa(t.version) + ":"
	encoded, ok := strings.CutPrefix(answer.Data.Signature, prefix)
	sig, err := base64.StdEncoding.DecodeString(encoded)
	if !ok || err != nil || !ed25519.Verify(t.key, message, sig) {
		return nil, errors.New("OpenBao signature does not match the authorized key version")
	}
	return sig, nil
}

func ReadFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > limit {
		return nil, errors.New("invalid signing file")
	}
	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(body)) > limit {
		return nil, errors.New("signing file too large")
	}
	return body, err
}
