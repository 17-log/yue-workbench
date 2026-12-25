//go:build !darwin && !windows

package agent

func readSystemProxy() systemProxySettings { return systemProxySettings{} }
