package agent

import (
	"cmp"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

type pendingPair struct {
	code, portal, origin string
	allowHTTP            bool
	expires              time.Time
	failures             int
}

type pairState struct {
	mu      sync.Mutex
	now     func() time.Time
	random  io.Reader
	pending *pendingPair
}

func (s *pairState) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// Caller holds mu. Expired codes cannot be revived by a clock adjustment.
func (s *pairState) current() *pendingPair {
	if s.pending != nil && !s.clock().Before(s.pending.expires) {
		s.pending = nil
	}
	return s.pending
}

func (s *pairState) origin() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.current(); p != nil {
		return p.origin
	}
	return ""
}

func (a *Agent) openLocal(url string) bool {
	if a.NoBrowser || os.Getenv("YUE_AGENT_NO_BROWSER") == "1" {
		return false
	}
	if a.opener != nil {
		return a.opener(url) == nil
	}
	return openBrowser(url) == nil
}

func (g *LocalGUI) handlePairStart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Portal    string `json:"portal_url"`
		AllowHTTP *bool  `json:"allow_http"`
	}
	if !readGUIRequest(w, r, &in) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	a := g.agent
	allow := a.AllowHTTPDefault
	if strings.TrimSpace(in.Portal) == "" {
		if _, disc := a.DiscoverOnboarding(); disc != nil {
			in.Portal = disc.PortalURL
			allow = allow || disc.AllowHTTP
		} else if s, err := a.LoadDirectSession(); err == nil {
			in.Portal = s.PortalURL
			allow = allow || s.AllowHTTP
		} else {
			in.Portal = a.State.Portal
			allow = allow || a.State.AllowHTTP
		}
	}
	if in.AllowHTTP != nil {
		allow = *in.AllowHTTP
	}
	portal, err := allowedURLWithHTTP(in.Portal, false, allow)
	if err != nil {
		writeGUIError(w, 400, "SERVER_URL_INVALID: 请检查公司工作台地址和连接方式")
		return
	}
	u, err := parseStrictOrigin(portal)
	if err != nil {
		writeGUIError(w, 400, "SERVER_URL_INVALID: 请检查公司工作台地址")
		return
	}
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	var code [8]byte
	random := a.pairing.random
	if random == nil {
		random = rand.Reader
	}
	if _, err := io.ReadFull(random, code[:]); err != nil {
		writeGUIError(w, http.StatusInternalServerError, "无法生成配对码")
		return
	}
	for i, v := range code {
		code[i] = alphabet[int(v)%len(alphabet)]
	}
	s := &a.pairing
	s.mu.Lock()
	p := &pendingPair{code: string(code[:]), origin: normalizeOriginURL(u), portal: portal, allowHTTP: allow, expires: s.clock().Add(10 * time.Minute)}
	s.pending = p
	s.mu.Unlock()
	pairURL := portal + "/#pair-helper?code=" + url.QueryEscape(p.code)
	a.openLocal(pairURL)
	writeGUIJSON(w, 200, map[string]any{"pair_url": pairURL, "expires_at": p.expires.UTC()})
}

func bridgeError(w http.ResponseWriter, status int, code string) {
	writeGUIJSON(w, status, map[string]any{"ok": false, "code": code})
}

func (b *LocalBridge) handlePair(w http.ResponseWriter, r *http.Request) {
	s := &b.agent.pairing
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.current()
	if p == nil || p.origin != r.Header.Get("Origin") {
		bridgeError(w, 403, "PAIR_INVALID")
		return
	}
	p.failures++
	defer func() {
		if p.failures >= 5 {
			s.pending = nil
		}
	}()
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(r.Header.Values("Content-Type")) != 1 {
		bridgeError(w, 415, "BRIDGE_CONTENT_TYPE_INVALID")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		bridgeError(w, 413, "PAIR_BODY_TOO_LARGE")
		return
	}
	var in struct {
		Code string `json:"code"`
		Key  string `json:"api_key"`
	}
	if err != nil || json.Unmarshal(data, &in) != nil {
		bridgeError(w, 400, "INVALID_REQUEST")
		return
	}
	if subtle.ConstantTimeCompare([]byte(in.Code), []byte(p.code)) != 1 || s.current() == nil {
		bridgeError(w, 403, "PAIR_INVALID")
		return
	}
	session, err := b.agent.DirectConnectWithKey(r.Context(), p.portal, p.allowHTTP, in.Key)
	if err != nil {
		bridgeError(w, statusForDirectErr(err), "PAIR_CONNECT_FAILED")
		return
	}
	s.pending = nil
	writeGUIJSON(w, 200, map[string]any{"ok": true, "user_name": cmp.Or(session.User.DisplayName, session.User.Username), "tenant_name": session.Tenant.Name})
}
