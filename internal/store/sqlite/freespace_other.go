// SPDX-License-Identifier: Apache-2.0

//go:build !(linux || darwin)

package sqlite

import "errors"

// Without a free-space reading, opening a store that needs the index
// build is refused before migration.
func volumeFreeSpace(string) (uint64, error) {
	return 0, errors.New("free space unknown on this platform")
}
