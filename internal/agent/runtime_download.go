package agent

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

var errArchiveDigest = errors.New("ARTIFACT_DIGEST_INVALID")

func archiveResponse(client *http.Client, req *http.Request, size int64) (io.ReadCloser, error) {
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		code := "ARTIFACT_DOWNLOAD_HTTP"
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
			code = "ARTIFACT_DOWNLOAD_DENIED"
		}
		return nil, apiError{resp.StatusCode, code, "运行包下载服务拒绝了请求"}
	}
	if resp.ContentLength >= 0 && resp.ContentLength != size {
		resp.Body.Close()
		return nil, errArchiveDigest
	}
	return resp.Body, nil
}

func retryArchive(err error) bool {
	var response apiError
	if errors.As(err, &response) {
		return response.Status == 408 || response.Status == 429 || (response.Status >= 500 && response.Status < 600)
	}
	var cert *tls.CertificateVerificationError
	if errors.As(err, &cert) {
		return false
	}
	var network net.Error
	return errors.As(err, &network) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func downloadRuntime(ctx context.Context, file *os.File, pin protocol.RuntimePin, open func(context.Context) (io.ReadCloser, error), boundary func() error, phase func(string) error) error {
	for attempt := 0; ; attempt++ {
		if err := boundary(); err != nil {
			return err
		}
		if err := phase("downloading"); err != nil {
			return err
		}
		h256, h512 := sha256.New(), sha512.New()
		reader, err := open(ctx)
		var n int64
		if err == nil {
			n, err = io.Copy(io.MultiWriter(file, h256, h512), io.LimitReader(reader, pin.Size+1))
			reader.Close()
		}
		if err == nil {
			if err = phase("verifying"); err != nil {
				return err
			}
			if n != pin.Size || hex.EncodeToString(h256.Sum(nil)) != pin.SHA256 ||
				base64.StdEncoding.EncodeToString(h512.Sum(nil)) != pin.Integrity {
				return errArchiveDigest
			}
			_, err = file.Seek(0, io.SeekStart)
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !retryArchive(err) {
			if retrySync(err) {
				return errors.New("ARTIFACT_DOWNLOAD_FAILED: 请检查企业网络和 TLS 配置")
			}
			return err
		}
		if attempt == 2 {
			return errors.New("ARTIFACT_DOWNLOAD_UNAVAILABLE: 请检查网络后重试部署任务")
		}
		if err = file.Truncate(0); err != nil {
			return err
		}
		if _, err = file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err = phase("download_retry_wait"); err != nil {
			return err
		}
		delay := time.Second<<attempt + time.Duration(rand.IntN(250))*time.Millisecond
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
