// Package disk makes changes to files that a power cut neither undoes nor leaves
// half done. Each of its syncs also puts on disk every change of names made
// before it: XFS writes those in order.
package disk

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// Write replaces what the file at path holds, in one step.
func Write(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return Rename(tmp, path)
}

// Rename renames a file or folder once all of it is on disk.
func Rename(from, to string) error {
	if err := Sync(from); err != nil {
		return err
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return SyncOne(filepath.Dir(to))
}

// Remove removes a file that may not be there.
func Remove(path string) error {
	if err := os.Remove(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return SyncOne(filepath.Dir(path))
}

// Sync puts a file, or a folder and all in it, on disk.
func Sync(path string) error {
	return filepath.WalkDir(path, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.IsDir() && !e.Type().IsRegular() {
			return err
		}
		return SyncOne(p)
	})
}

// SyncOne puts a file on disk, or the names in a folder.
func SyncOne(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
