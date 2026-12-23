//go:build unix

package main

import "golang.org/x/sys/unix"

// ttyForeground reports whether this process is in the foreground process group
// of fd. Calling MakeRaw/tcsetattr or writing to /dev/tty from a background
// process group triggers SIGTTOU and suspends the entire hook process (freezing
// the bridge goroutine too), so openTTYPrompt skips the terminal unless we own it.
func ttyForeground(fd int) bool {
	fg, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil {
		return false
	}
	return fg == unix.Getpgrp()
}
