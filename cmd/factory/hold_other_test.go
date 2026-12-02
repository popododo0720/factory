//go:build !unix

package main

// probe: the holder tests are unix's.
func probe([]string) int { return 2 }

// defaultSignals: the holder tests are unix's.
func defaultSignals() {}
