//go:build !unix

package daemon

func detachStartupLogOutput() {}

func releaseInheritedLockFD(_ int) {}
