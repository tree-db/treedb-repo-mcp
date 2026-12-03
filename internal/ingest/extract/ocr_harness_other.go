//go:build !unix

package extract

import "os/exec"

func configureHarnessProcAttr(_ *exec.Cmd) {}

func killHarnessProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
