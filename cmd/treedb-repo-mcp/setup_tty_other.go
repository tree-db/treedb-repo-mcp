//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly

package main

import "os"

func isInteractiveTTY(f *os.File) bool {
	return false
}
