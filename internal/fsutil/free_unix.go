//go:build !windows

package fsutil

import "golang.org/x/sys/unix"

// FreeSpace is how many bytes this user can still write to dir's volume.
func FreeSpace(dir string) (int64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		return 0, err
	}
	return int64(stat.Bavail) * int64(stat.Bsize), nil
}
