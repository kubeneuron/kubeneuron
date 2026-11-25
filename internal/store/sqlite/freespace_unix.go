// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package sqlite

import "syscall"

// volumeFreeSpace is the space on the file system of dir that a process not
// running as root may still use.
func volumeFreeSpace(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}
