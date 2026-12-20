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

var detachAutoStartStartupLogOnce sync.Once

// DetachAutoStartStartupLog stops runtime output from growing an auto-started
// daemon's startup log file and releases any inherited startup lock fd once
// serving listeners are bound. It is a no-op unless AutoStartStartupLogEnv is
// "1" or AutoStartLockFDEnv is set.
func DetachAutoStartStartupLog() {
	detachLog := os.Getenv(AutoStartStartupLogEnv) == "1"
	lockFDStr := strings.TrimSpace(os.Getenv(AutoStartLockFDEnv))
	if !detachLog && lockFDStr == "" {
		return
	}
	detachAutoStartStartupLogOnce.Do(func() {
		if detachLog {
			_ = os.Unsetenv(AutoStartStartupLogEnv)
			log.SetOutput(io.Discard)
			detachStartupLogOutput()
		}
		if lockFDStr != "" {
			_ = os.Unsetenv(AutoStartLockFDEnv)
			if fd, err := strconv.Atoi(lockFDStr); err == nil && fd >= 3 {
				releaseInheritedLockFD(fd)
			}
		}
	})
}
