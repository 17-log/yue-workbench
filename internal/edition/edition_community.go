//go:build !enterprise

package edition

// DefaultKind returns the compile-time default edition (Community for standard builds).
func DefaultKind() Kind {
	return Community
}
