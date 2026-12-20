//go:build !unix

package mcpserver

import "os"

func tryFlockExclusive(_ *os.File) (acquired bool, retryable bool, err error) {
	return false, false, nil
}

func unlockFlock(_ *os.File) {}
