//go:build !darwin

package main

import "errors"

// cloneFolder exists on macOS only.
func cloneFolder(source, target string) error {
	return errors.ErrUnsupported
}
