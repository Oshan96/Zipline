//go:build windows

package main

import (
	"os"
	"syscall"
)

// openShared opens a file for a player without holding up the download: a part file that
// finishes is renamed while the player reads it, which Windows refuses unless every handle
// lets it (FILE_SHARE_DELETE, which os.Open leaves out).
func openShared(p string) (*os.File, error) {
	name, err := syscall.UTF16PtrFromString(p)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(name, syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: p, Err: err}
	}
	return os.NewFile(uintptr(h), p), nil
}
