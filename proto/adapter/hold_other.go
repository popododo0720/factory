//go:build !unix

package adapter

// Hold: there are no process groups here and no holder; the checker starts
// the adapter itself and ends it alone (launch).
func Hold([]string) int { return 2 }
