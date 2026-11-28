//go:build !windows

package main

import "os"

// openShared opens a file for a player (renaming an open file is fine outside Windows).
func openShared(p string) (*os.File, error) { return os.Open(p) }
