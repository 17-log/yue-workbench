package agent

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	syncatomic "sync/atomic"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestBindingRecordMigratesDefaultAndClearsOnlyAfterRevocation(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, userBindingFile)
	stateFile := filepath.Join(root, "device.json")
	device := uuid.NewString()
	if err := writeJSON(stateFile, State{Device: device}); err != nil {
		t.Fatal(err)
	}
	record, err := readUserBinding(file)
	if err != nil || record.Device != device || record.Directory != root {
		t.Fatalf("default binding was not imported: %+v, %v", record, err)
	}
	if err = os.Remove(stateFile); err != nil {
		t.Fatal(err)
	}
	record, err = readUserBinding(file)
	if err != nil || record.Device != device {
		t.Fatalf("missing state released the user binding: %+v, %v", record, err)
	}
	for _, released := range []string{uuid.NewString(), device} {
		if err = writeJSON(stateFile, State{ReleasedDevice: released}); err != nil {
			t.Fatal(err)
		}
		record, err = readUserBinding(file)
		if err != nil || (record.Device == "") != (released == device) {
			t.Fatalf("wrong revocation recovery: %+v, %v", record, err)
		}
	}
}

func TestUserBindingPreservesAllowHTTPThroughRecoveryAndWithdrawal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	oldConfigDir := defaultConfigDir
	defaultConfigDir = func() (string, error) { return filepath.Join(home, "config"), nil }
	t.Cleanup(func() { defaultConfigDir = oldConfigDir })

	const remotePortal = "http://198.51.100.10:8780"
	device := uuid.NewString()
	tenant := uuid.NewString()
	member := uuid.NewString()
	deviceTok := protocol.Token()

	var unlinkCalls syncatomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/devices/"+device+"/unlink" && r.Header.Get("Authorization") == "Bearer "+deviceTok {
			unlinkCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Timeout: 10 * time.Second, Transport: tr}

	// Default AllowHTTP=false must reject withdrawal against non-loopback HTTP portal.
	strictAgent := Agent{
		Dir:    t.TempDir(),
		Client: client,
		State:  State{Portal: remotePortal, Device: device, Tenant: tenant, Member: member, AllowHTTP: false},
	}
	if err := strictAgent.requestWithdrawal(context.Background()); !errors.Is(err, errBindingInvalid) {
		t.Fatalf("expected errBindingInvalid for non-loopback HTTP without AllowHTTP, got %v", err)
	}

	// Persist HTTP binding into default state directory, then remove device.json to test recovery.
	root, _, err := stateDirectory("")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	original := State{
		Portal:     remotePortal,
		Device:     device,
		Tenant:     tenant,
		Member:     member,
		TrustRoot:  "test-trust-root",
		AllowHTTP:  true,
		SelfHosted: true,
	}
	if err := writeJSON(filepath.Join(root, "device.json"), original); err != nil {
		t.Fatal(err)
	}
	bindingPath := filepath.Join(root, userBindingFile)
	record, err := readUserBinding(bindingPath)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Enrollment.AllowHTTP || record.Enrollment.TrustRoot != "test-trust-root" || !record.Enrollment.SelfHosted {
		t.Fatalf("userBinding dropped HTTP/self-hosted enrollment metadata: %+v", record.Enrollment)
	}
	if err := os.Remove(filepath.Join(root, "device.json")); err != nil {
		t.Fatal(err)
	}

	recovered := Agent{Dir: root, Client: client}
	if err := recovered.recoverUserBinding(); err != nil {
		t.Fatal(err)
	}
	if !recovered.State.AllowHTTP || recovered.State.Portal != remotePortal || recovered.State.Device != device {
		t.Fatalf("recovered state lost AllowHTTP or binding identity: %+v", recovered.State)
	}

	if err := storeToken(device, "device", deviceTok); err != nil {
		t.Skipf("keyring unavailable for withdrawal test: %v", err)
	}
	t.Cleanup(func() { _ = deleteToken(device, "device") })

	if err := recovered.requestWithdrawal(context.Background()); err != nil {
		t.Fatalf("expected recovered HTTP IP withdrawal to succeed, got %v", err)
	}
	if unlinkCalls.Load() != 1 {
		t.Fatalf("expected 1 unlink request, got %d", unlinkCalls.Load())
	}
}
