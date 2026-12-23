package cmd_test

import (
	"os/exec"

	"github.com/sachiniyer/agent-factory/cmd"
)

type MockCmdExec struct {
	RunFunc    func(cmd *exec.Cmd) error
	OutputFunc func(cmd *exec.Cmd) ([]byte, error)
}

func (e MockCmdExec) Run(cmd *exec.Cmd) error {
	return e.RunFunc(cmd)
}

func (e MockCmdExec) Output(cmd *exec.Cmd) ([]byte, error) {
	return e.OutputFunc(cmd)
}

// IsMock reports whether e is a MockCmdExec: an executor that scripts its
// answers rather than running tmux.
func IsMock(e cmd.Executor) bool {
	_, ok := e.(MockCmdExec)
	return ok
}
