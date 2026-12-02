package adapter

// SetExitSeen puts f in the place of exitSeen: f runs each time the
// checker has seen an adapter's exit. restore puts the old one back. Not
// for parallel tests.
func SetExitSeen(f func()) (restore func()) {
	old := exitSeen
	exitSeen = f
	return func() { exitSeen = old }
}
