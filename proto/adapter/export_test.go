package adapter

// ExitGrace is exitGrace, the wait for lines after an adapter's exit when
// stdout's pipe takes no deadline.
const ExitGrace = exitGrace

// SetExitSeen puts f in the place of exitSeen: f runs each time the
// checker has seen an adapter's exit. restore puts the old one back. Not
// for parallel tests.
func SetExitSeen(f func()) (restore func()) {
	old := exitSeen
	exitSeen = f
	return func() { exitSeen = old }
}
