//go:build !unix

package main

import "os"

func openRolloutFile(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}
