//go:build unix

package adapter

import "os"

// SetWake puts f in the place of wake: f gets the holder and the real
// wake. restore puts the old one back. Not for parallel tests.
func SetWake(f func(holder *os.Process, wake func(*os.Process))) (restore func()) {
	old := wake
	wake = func(h *os.Process) { f(h, old) }
	return func() { wake = old }
}
