//go:build windows

package storage

// Go's portable directory handles do not support FlushFileBuffers on Windows.
// File contents are flushed; directory-entry power-loss durability requires a
// platform-specific implementation and is not claimed by this backend.
func syncStorageDirectory(string) error {
	return nil
}
