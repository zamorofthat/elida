//go:build windows

package cli

import "errors"

// freeBytes is not implemented on Windows, where these commands are not
// supported yet; the disk check is skipped.
func freeBytes(string) (uint64, error) { return 0, errors.New("not supported on windows") }
