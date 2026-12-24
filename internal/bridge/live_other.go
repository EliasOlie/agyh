//go:build !unix

package bridge

import "os"

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	_, err := os.FindProcess(pid)
	return err == nil
}

func listProcesses() []procInfo { return nil }
