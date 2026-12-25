package agent

import (
	"testing"

	"github.com/mattn/go-ieproxy"
)

func TestWindowsProxySettingsKeepNativeBypass(t *testing.T) {
	result := windowsProxySettings(ieproxy.ProxyConf{
		Static: ieproxy.StaticProxyConf{
			Active:    true,
			Protocols: map[string]string{"": "proxy.example:80", " HTTPS ": "another.example:81"},
			NoProxy:   "*.corp.example, <local> ,localhost",
		},
		Automatic: ieproxy.ProxyScriptConf{Active: true},
	})
	want := systemProxySettings{http: "proxy.example:80", https: "another.example:81",
		bypass: "*.corp.example,localhost", excludeSimple: true}
	if result != want {
		t.Fatalf("Windows system settings = %+v, want %+v", result, want)
	}
	if !windowsProxySettings(ieproxy.ProxyConf{
		Automatic: ieproxy.ProxyScriptConf{Active: true, PreConfiguredURL: "https://fixture.invalid/proxy.pac"},
	}).pac {
		t.Fatal("configured PAC must be recognized independently of the static proxy")
	}
}
