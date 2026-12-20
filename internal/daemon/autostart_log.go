package daemon

import (
	"io"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
)

// AutoStartStartupLogEnv is set on auto-started daemon processes so their
// inherited stdout/stderr startup log is detached once listeners are ready.
const AutoStartStartupLogEnv = "TREEDB_MCP_AUTOSTART_STARTUP_LOG"

// AutoStartLockFDEnv names an inherited file descriptor carrying the
// per-socket startup flock. DetachAutoStartStartupLog releases and closes it
// once serving listeners are bound.
const AutoStartLockFDEnv = "TREEDB_MCP_AUTOSTART_LOCK_FD"

var (
	detachAutoStartStartupLogOnce sync.Once
	autoStartLockMu               sync.Mutex
	adoptedLockFD                 = -1
)

// AdoptAutoStartLockFD marks any inherited AutoStartLockFDEnv descriptor
// close-on-exec immediately at daemon entry so subprocesses launched before
// readiness (e.g. git) cannot inherit the startup flock. The descriptor itself
// remains open until DetachAutoStartStartupLog releases and closes it.
func AdoptAutoStartLockFD() {
	lockFDStr := strings.TrimSpace(os.Getenv(AutoStartLockFDEnv))
	if lockFDStr == "" {
		return
	}
	fd, err := strconv.Atoi(lockFDStr)
	if err != nil || fd < 3 {
		return
	}
	autoStartLockMu.Lock()
	adoptedLockFD = fd
	autoStartLockMu.Unlock()
	setCloseOnExec(fd)
}

// DetachAutoStartStartupLog stops runtime output from growing an auto-started
// daemon's startup log file and releases any inherited startup lock fd once
// serving listeners are bound. It is a no-op unless AutoStartStartupLogEnv is
// "1" or AutoStartLockFDEnv is set (or previously adopted via AdoptAutoStartLockFD).
func DetachAutoStartStartupLog() {
	detachLog := os.Getenv(AutoStartStartupLogEnv) == "1"
	lockFDStr := strings.TrimSpace(os.Getenv(AutoStartLockFDEnv))
	autoStartLockMu.Lock()
	hasAdopted := adoptedLockFD >= 3
	autoStartLockMu.Unlock()
	if !detachLog && lockFDStr == "" && !hasAdopted {
		return
	}
	detachAutoStartStartupLogOnce.Do(func() {
		if detachLog {
			_ = os.Unsetenv(AutoStartStartupLogEnv)
			log.SetOutput(io.Discard)
			detachStartupLogOutput()
		}
		autoStartLockMu.Lock()
		fd := adoptedLockFD
		adoptedLockFD = -1
		autoStartLockMu.Unlock()
		if lockFDStr != "" {
			_ = os.Unsetenv(AutoStartLockFDEnv)
			if fd < 3 {
				if parsed, err := strconv.Atoi(lockFDStr); err == nil && parsed >= 3 {
					fd = parsed
				}
			}
		}
		if fd >= 3 {
			releaseInheritedLockFD(fd)
		}
	})
}
