package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

func TestServiceHealthSeparatesRolesWithoutUsage(t *testing.T) {
	for _, mode := range []string{"management", "gateway", "all"} {
		t.Run(mode, func(t *testing.T) {
			s := openTestServer(t, Config{Mode: mode, Demo: true, DataDir: t.TempDir()})
			handler := s.Handler()
			for _, endpoint := range []struct {
				path, service string
				present       bool
			}{
				{protocol.PortalHealthPath, protocol.PortalService, mode != "gateway"},
				{"/gateway/v1/health", protocol.GatewayService, mode != "management"},
			} {
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, endpoint.path, nil))
				var reply protocol.EndpointHealth
				err := json.Unmarshal(w.Body.Bytes(), &reply)
				ready := w.Code == 200 && err == nil && reply.Service == endpoint.service && reply.Status == "ready"
				if ready != endpoint.present {
					t.Fatalf("%s received %d %s", endpoint.path, w.Code, w.Body.String())
				}
				if endpoint.present && w.Header().Get("Cache-Control") != "no-store" {
					t.Fatal("readiness response must not be cached")
				}
				if endpoint.present {
					if stamp, ok := protocol.ParseWireTime(reply.Time); !ok || time.Since(stamp).Abs() > time.Minute {
						t.Fatalf("invalid service clock: %q", reply.Time)
					}
				}
			}
			var usages int
			if err := s.DB.QueryRow("SELECT COUNT(*) FROM usage_requests").Scan(&usages); err != nil || usages != 0 {
				t.Fatalf("readiness recorded usage: %d %v", usages, err)
			}
			if mode == "gateway" {
				if err := s.DB.Close(); err != nil {
					t.Fatal(err)
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gateway/v1/health", nil))
				if w.Code != http.StatusServiceUnavailable {
					t.Fatalf("gateway with unavailable storage responded %d", w.Code)
				}
			}
		})
	}
}
