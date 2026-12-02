//go:build !linux

package adapter

// leaderExited: the exit cannot be seen before the reap here.
func leaderExited(int) bool { return false }
