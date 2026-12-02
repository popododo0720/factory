//go:build !unix

package adapter

import (
	"io"
	"os"
)

// Hold: there are no process groups here and no holder; the checker starts
// the adapter itself and ends it alone (launch).
func Hold([]string) int { return 2 }

// readNow is not reached here: stdout's pipe takes no deadline (p.cut
// false), so its reading ends at its end or exitGrace after the exit.
func readNow(f *os.File, b []byte) (int, error) { return 0, io.EOF }
