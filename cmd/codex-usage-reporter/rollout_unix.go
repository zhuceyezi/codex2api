//go:build unix

package main

import (
	"os"
	"syscall"
)

func openRolloutFile(root *os.Root, name string) (*os.File, error) {
	// Even a local file being replaced concurrently with a named pipe
	// must not stall the synchronous PostModelRequest hook.
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
