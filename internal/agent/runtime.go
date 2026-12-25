package agent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

func binaryName() string {
	if runtime.GOOS == "windows" {
		return "codex.exe"
	}
	return "codex"
}
func (a *Agent) executable() string {
	return filepath.Join(a.Dir, "runtime", protocol.Codex, "bin", binaryName())
}
func (a *Agent) version(ctx context.Context) string {
	if a.checkRuntime(ctx) == nil {
		return protocol.Codex
	}
	return ""
}
func codexVersion(ctx context.Context, exe string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, exe, "--version").Output()
	if err != nil {
		return "", err
	}
	parts := strings.Fields(string(b))
	if len(parts) != 2 || parts[0] != "codex-cli" || parts[1] != protocol.Codex {
		return "", errors.New("unexpected codex version")
	}
	return parts[1], nil
}

func (a *Agent) install(ctx context.Context, resourceBoundary func() error, phase func(string) error) error {
	artifact, ok := protocol.RuntimeFor(runtime.GOOS, runtime.GOARCH)
	if !ok {
		return errors.New("OS_UNSUPPORTED")
	}
	if a.version(ctx) == protocol.Codex {
		return phase("reusing_runtime")
	}
	source := fmt.Sprintf("https://registry.npmjs.org/@openai/codex/-/codex-%s-%s.tgz", protocol.Codex, artifact.Platform)
	client := newAgentHTTPClient()
	client.Timeout = 12 * time.Minute
	client.CheckRedirect = func(r *http.Request, previous []*http.Request) error {
		if r.URL.Scheme != "https" || r.URL.Host != "registry.npmjs.org" || len(previous) > 2 {
			return http.ErrUseLastResponse
		}
		return nil
	}
	defer client.CloseIdleConnections()
	return a.installRuntime(ctx, artifact, func(ctx context.Context) (io.ReadCloser, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
		if err != nil {
			return nil, err
		}
		return archiveResponse(client, req, artifact.Size)
	}, resourceBoundary, phase)
}

func (a *Agent) installRuntime(ctx context.Context, artifact protocol.RuntimePin, open func(context.Context) (io.ReadCloser, error), resourceBoundary func() error, phase func(string) error) error {
	parent := a.runtimeParent()
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	if err := recoverRuntimeSwitch(ctx, parent, artifact); err != nil {
		return err
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	// This private slot belongs to the deployment process lock. A process
	// interrupted during a transfer can leave exactly one partial archive.
	const archiveName = ".runtime-download"
	previous, err := root.Lstat(archiveName)
	if err == nil {
		if !previous.Mode().IsRegular() {
			return errRuntimeRecovery
		}
		err = root.Remove(archiveName)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return err
	}
	file, err := root.OpenFile(archiveName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(archiveName)
	defer file.Close()
	if err := downloadRuntime(ctx, file, artifact, open, resourceBoundary, phase); err != nil {
		return err
	}
	if err = resourceBoundary(); err != nil {
		return err
	}
	if err = phase("staging"); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, runtimeStagePrefix)
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err = unpackRuntime(file, stage, artifact.Target); err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = root.Remove(archiveName); err != nil {
		return err
	}
	if err = verifyRuntimeTree(ctx, stage, artifact); err != nil {
		return err
	}
	if err = resourceBoundary(); err != nil {
		return err
	}
	if err = phase("installing"); err != nil {
		return err
	}
	if _, err = codexVersion(ctx, filepath.Join(stage, "bin", binaryName())); err != nil {
		return fmt.Errorf("RUNTIME_PROBE: %w", err)
	}
	if err = resourceBoundary(); err != nil {
		return err
	}
	return activateRuntime(ctx, parent, artifact, filepath.Base(stage))
}

func unpackRuntime(input io.Reader, dir, target string) error {
	z, err := gzip.NewReader(input)
	if err != nil {
		return err
	}
	defer z.Close()
	t := tar.NewReader(z)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	prefix := "package/vendor/" + target + "/"
	var total int64
	for {
		item, err := t.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name, match := strings.CutPrefix(item.Name, prefix)
		if !match || name == "" {
			continue
		}
		name = strings.TrimSuffix(name, "/")
		local, err := filepath.Localize(name)
		if err != nil {
			return err
		}
		if item.Typeflag == tar.TypeDir {
			if err = root.MkdirAll(local, 0700); err != nil {
				return err
			}
			continue
		}
		if item.Typeflag != tar.TypeReg || item.Size < 0 || item.Size > maxRuntimeBytes-total {
			return errors.New("RUNTIME_ARCHIVE_UNSUPPORTED")
		}
		total += item.Size
		if err = root.MkdirAll(filepath.Dir(local), 0700); err != nil {
			return err
		}
		f, err := root.OpenFile(local, os.O_CREATE|os.O_EXCL|os.O_WRONLY, os.FileMode(item.Mode)&0700)
		if err != nil {
			return err
		}
		_, writeErr := io.CopyN(f, t, item.Size)
		if writeErr == nil {
			writeErr = f.Sync()
		}
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return err
		}
	}
	return nil
}
