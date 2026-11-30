//go:build windows

package desktop

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// removeAll is os.RemoveAll, with a fallback for the directories a packaged
// (MSIX) host redirects: there %APPDATA%\<name> and %LOCALAPPDATA%\<name> are
// served from the package's LocalCache by a filter that answers with a
// reparse, and os.RemoveAll, which opens what it removes relative to the
// parent without following any reparse, fails on them with « too many levels
// of symbolic links ». The fallback walks the tree by path, which the filter
// redirects, and descends only into plain directories: a symbolic link, a
// junction or any other reparse point is removed itself, never followed.
func removeAll(path string) error {
	err := os.RemoveAll(path)
	if err == nil {
		return nil
	}
	if werr := removeNoFollow(path); werr != nil {
		return errors.Join(err, werr)
	}
	return nil
}

// removeNoFollow deletes path and what it holds, reparse points removed as
// links. A file marked read-only is removed too (os.Remove clears the flag).
func removeNoFollow(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if isPlainDir(info) {
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		var errs []error
		for _, e := range entries {
			errs = append(errs, removeNoFollow(filepath.Join(path, e.Name())))
		}
		if err := errors.Join(errs...); err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// isPlainDir is true for a directory that is not a reparse point. The
// attribute is read rather than the mode bits, whose rendering of junctions
// and other reparse points has changed between Go releases.
func isPlainDir(info os.FileInfo) bool {
	if !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return false
	}
	if d, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		return d.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT == 0
	}
	return false
}
