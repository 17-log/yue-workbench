package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

const maxLocalStateBytes = 2 << 20

func atomRead(file string) ([]byte, error) {
	f, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxLocalStateBytes+1))
	if len(b) > maxLocalStateBytes {
		return nil, errors.New("LOCAL_STATE_TOO_LARGE")
	}
	return b, err
}
func readJSON(file string, value any) error {
	b, err := atomRead(file)
	if err != nil {
		return err
	}
	if b == nil {
		return fs.ErrNotExist
	}
	return json.Unmarshal(b, value)
}
func writeJSON(file string, value any) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	old, err := atomRead(file)
	if err != nil {
		return err
	}
	return atomic(file, old, b)
}
func atomic(file string, old, next []byte) error {
	return atomicWithPermissions(file, old, next, nil)
}

func atomicWithPermissions(file string, old, next []byte, copyPermissions func(string, string) error) error {
	dir := filepath.Dir(file)
	f, err := os.CreateTemp(dir, ".yue-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if old != nil && copyPermissions != nil {
		original, openErr := os.OpenFile(file, os.O_WRONLY, 0)
		if openErr != nil {
			f.Close()
			if errors.Is(openErr, os.ErrNotExist) {
				return errors.New("CFG_CONFLICT")
			}
			return openErr
		}
		original.Close()
		if err = copyPermissions(file, f.Name()); err != nil {
			f.Close()
			return err
		}
	}
	if _, err = f.Write(next); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	current, err := atomRead(file)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, old) || (current == nil) != (old == nil) {
		return errors.New("CFG_CONFLICT")
	}
	if err = replace(f.Name(), file); err != nil {
		return err
	}
	syncDirectory(dir)
	return nil
}

func syncDirectory(dir string) {
	if folder, err := os.Open(dir); err == nil {
		_ = folder.Sync()
		folder.Close()
	}
}
