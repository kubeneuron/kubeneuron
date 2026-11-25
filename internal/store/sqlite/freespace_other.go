// SPDX-License-Identifier: Apache-2.0

//go:build !(linux || darwin)

package sqlite

import "errors"

// volumeFreeSpace does not read the free space here, so migrations are not
// checked against it.
func volumeFreeSpace(string) (uint64, error) {
	return 0, errors.New("free space unknown on this platform")
}
