//go:build unix

package database

import "golang.org/x/sys/unix"

func sqliteLinkCount(path string) (uint64, error) {
	var stat unix.Stat_t
	if err := unix.Stat(path, &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Nlink), nil
}
