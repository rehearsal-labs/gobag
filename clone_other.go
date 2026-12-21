//go:build !darwin

package main

import "errors"

// cloneFolder exists on macOS only.
func cloneFolder(source, target, skipped string) error {
	return errors.ErrUnsupported
}
