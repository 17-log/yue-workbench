package agent

import (
	"net"
	"net/url"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestNetworkWinsockTimeoutClassification(t *testing.T) {
	err := &url.Error{Op: "Get", Err: &net.OpError{
		Op: "dial", Net: "tcp", Err: os.NewSyscallError("connectex", windows.WSAETIMEDOUT),
	}}
	if code := networkTransportCode(err, "direct"); code != "NETWORK_TIMEOUT" {
		t.Fatalf("connectex WSAETIMEDOUT was reported as %s", code)
	}
}
