//go:build !unix

package daemon

func detachStartupLogOutput() {}

func setCloseOnExec(_ int) {}

func releaseInheritedLockFD(_ int) {}
