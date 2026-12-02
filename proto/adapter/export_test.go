package adapter

// SetStartHook sets the hook start runs once a process is prepared, just
// before it checks Stop; restore puts the old one back. Not for parallel
// tests.
func SetStartHook(f func(stop <-chan struct{})) (restore func()) {
	old := startHook
	startHook = f
	return func() { startHook = old }
}
