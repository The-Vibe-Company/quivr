//go:build !unix

package devhost

import (
	"os"
	"os/exec"
)

// SupportsListenerHandoff reports whether the host can pass a listener to a child.
const SupportsListenerHandoff = false

func setProcessGroup(*exec.Cmd) {}

func terminate(p *os.Process) error { return p.Kill() }

func kill(p *os.Process) error { return p.Kill() }
