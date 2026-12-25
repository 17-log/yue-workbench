//go:build !windows

package agent

import "os"

func copyConfigPermissions(original, staged string) error {
	info, err := os.Stat(original)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0600 != 0600 {
		return os.ErrPermission
	}
	return os.Chmod(staged, info.Mode().Perm()&0600)
}
