//go:build !linux

package archive

// allocatedBytes is a no-op on platforms without st_blocks; the sparse-file
// assertion in TestApplySparseFile only runs on linux.
func allocatedBytes(string) (int64, bool) {
	return 0, false
}
