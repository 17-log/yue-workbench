//go:build ignore

// Test-only loopback proxy that interrupts one selected task's final receipt.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

type plan struct{ Task, Mode string }
type result struct {
	Generation int    `json:"lease_generation"`
	State      string `json:"state"`
}

type lossKey struct{}

func main() {
	listen := flag.String("listen", "", "fixture public host")
	upstream := flag.String("upstream", "", "fixture backend host")
	dir := flag.String("dir", "", "isolated fixture directory")
	flag.Parse()
	for _, value := range []string{*listen, *upstream} {
		host, _, err := net.SplitHostPort(value)
		if err != nil || host != "127.0.0.1" {
			log.Fatal("fixture only accepts explicit IPv4 loopback")
		}
	}
	target := &url.URL{Scheme: "http", Host: *upstream}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(response *http.Response) error {
		name, drop := response.Request.Context().Value(lossKey{}).(string)
		if !drop || response.StatusCode != http.StatusOK {
			return nil
		}
		if err := os.WriteFile(filepath.Join(*dir, name+".committed"), nil, 0600); err != nil {
			return err
		}
		return errors.New("fixture dropped final response after commit")
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		w.WriteHeader(http.StatusBadGateway)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := os.ReadFile(filepath.Join(*dir, "plan.json"))
		var loss plan
		if err != nil || json.Unmarshal(raw, &loss) != nil || r.Method != http.MethodPost ||
			r.URL.Path != "/api/v1/tasks/"+loss.Task+"/events" {
			proxy.ServeHTTP(w, r)
			return
		}
		const limit = 16 << 10
		raw, err = io.ReadAll(io.LimitReader(r.Body, limit+1))
		r.Body.Close()
		if err != nil || len(raw) > limit {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var event result
		if json.Unmarshal(raw, &event) != nil || event.State != "succeeded" {
			proxy.ServeHTTP(w, r)
			return
		}
		name := fmt.Sprintf("%s-%d", loss.Task, event.Generation)
		if err = os.WriteFile(filepath.Join(*dir, name+".json"), raw, 0600); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if loss.Mode == "before" {
			if err = os.WriteFile(filepath.Join(*dir, name+".dropped"), nil, 0600); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), lossKey{}, name)))
	})
	s := &http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(s.ListenAndServe())
}
