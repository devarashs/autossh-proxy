// Package osutil holds the few operations that differ between operating
// systems or that the standard library does not offer directly: atomic
// private files, locks, and process groups.
package osutil

import (
	"os"
	"path/filepath"
)

// WriteFileAtomic replaces path with data. Readers see the old content or the
// new content, never a part of it, and only the owner can read the file.
func WriteFileAtomic(path string, data []byte) error {
	// CreateTemp creates the file with mode 0600. It must be in the same
	// directory, because a rename is atomic only within one filesystem.
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // Fails harmlessly after a successful rename.

	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
