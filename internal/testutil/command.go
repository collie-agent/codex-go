package testutil

import "runtime"

// SedInPlace returns native arguments so tests exercise literal argv on both platforms.
func SedInPlace(expression, path string) []string {
	if runtime.GOOS == "darwin" {
		return []string{"-i", "", expression, path}
	}
	return []string{"-i", expression, path}
}
