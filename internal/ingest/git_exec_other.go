//go:build !unix

package ingest

import (
	"os/exec"
	"time"
)

const gitCmdWaitDelay = 2 * time.Second

func configureGitCommand(cmd *exec.Cmd) {
	cmd.WaitDelay = gitCmdWaitDelay
}
