package artifactstore

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type Store interface {
	Put(context.Context, string, string, *os.File, int64) error
	Open(context.Context, string, string) (io.ReadCloser, error)
	Delete(context.Context, string, string) error
}

const MaxSize = 512 << 20
const MaxMetadata = 256 << 10

var ErrIntegrity = errors.New("artifact size or digest does not match")

type verifiedFile struct {
	*os.File
	Integrity string
}

func Stage(dir string, body io.Reader, size int64, expected string) (*verifiedFile, error) {
	if size < 1 || size > MaxSize || !protocol.IsSHA256(expected) {
		return nil, ErrIntegrity
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return nil, err
	}
	result := &verifiedFile{File: f}
	keep := false
	defer func() {
		if !keep {
			result.Discard()
		}
	}()
	sum256, sum512 := sha256.New(), sha512.New()
	written, err := io.Copy(io.MultiWriter(f, sum256, sum512), io.LimitReader(body, size+1))
	if err != nil {
		return nil, err
	}
	if written != size || hex.EncodeToString(sum256.Sum(nil)) != expected {
		return nil, ErrIntegrity
	}
	if err = f.Sync(); err != nil {
		return nil, err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	result.Integrity = base64.StdEncoding.EncodeToString(sum512.Sum(nil))
	keep = true
	return result, nil
}

func (f *verifiedFile) Discard() {
	f.Close()
	_ = os.Remove(f.Name())
}

func objectKey(tenant, digest string) (string, error) {
	id, err := uuid.Parse(tenant)
	if err != nil || id.String() != tenant || !protocol.IsSHA256(digest) {
		return "", errors.New("invalid artifact storage key")
	}
	return tenant + "/" + digest, nil
}

type Local struct{ Dir string }

func (l Local) Put(ctx context.Context, tenant, digest string, f *os.File, _ int64) error {
	key, err := objectKey(tenant, digest)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	target := filepath.Join(l.Dir, filepath.FromSlash(key))
	if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return err
	}
	// Both locations are inside the same store. A hard link publishes the
	// checked bytes atomically while existing readers retain their file.
	if err = os.Link(f.Name(), target); errors.Is(err, os.ErrExist) {
		return nil
	}
	return err
}

func (l Local) Open(_ context.Context, tenant, digest string) (io.ReadCloser, error) {
	key, err := objectKey(tenant, digest)
	if err != nil {
		return nil, err
	}
	return os.Open(filepath.Join(l.Dir, filepath.FromSlash(key)))
}

func (l Local) Delete(ctx context.Context, scope, digest string) error {
	key, err := objectKey(scope, digest)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	err = os.Remove(filepath.Join(l.Dir, filepath.FromSlash(key)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
