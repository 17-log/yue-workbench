//go:build enterprise

package edition

// DefaultKind returns the compile-time default edition (Enterprise for -tags enterprise builds).
func DefaultKind() Kind {
	return Enterprise
}
