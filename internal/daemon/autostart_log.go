package daemon

import (
	"io"
	"log"
	"os"
	"sync"
)

// AutoStartStartupLogEnv is set on auto-started daemon processes so their
// inherited stdout/stderr startup log is detached once listeners are ready.
const AutoStartStartupLogEnv = "TREEDB_MCP_AUTOSTART_STARTUP_LOG"

var detachAutoStartStartupLogOnce sync.Once

// DetachAutoStartStartupLog stops runtime output from growing an auto-started
// daemon's startup log file once serving listeners are bound. It is a no-op
// unless AutoStartStartupLogEnv is "1".
func DetachAutoStartStartupLog() {
	if os.Getenv(AutoStartStartupLogEnv) != "1" {
		return
	}
	detachAutoStartStartupLogOnce.Do(func() {
		_ = os.Unsetenv(AutoStartStartupLogEnv)
		log.SetOutput(io.Discard)
		detachStartupLogOutput()
	})
}
