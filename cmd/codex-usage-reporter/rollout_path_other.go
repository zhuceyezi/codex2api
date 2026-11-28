//go:build !windows

package main

func normalizeRolloutPath(path string) string { return path }
