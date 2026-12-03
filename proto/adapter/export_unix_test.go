//go:build unix

package adapter

import "time"

// SetHoldStep puts f in the place of holdStep: f gets each step's name. It
// is for a holder process (or the one that becomes the adapter) that a test
// binary starts, set before Hold.
func SetHoldStep(f func(step string)) { holdStep = f }

// The steps of a start, by name (holdStep).
const (
	StepJoin   = stepJoin
	StepGone   = stepGone
	StepExec   = stepExec
	StepExited = stepExited
)

// SetHoldWait sets holdWait; restore puts the old one back. Not for
// parallel tests.
func SetHoldWait(d time.Duration) (restore func()) {
	old := holdWait
	holdWait = d
	return func() { holdWait = old }
}

// SetStartDeadline puts f in the place of startDeadline: f gets the start's
// deadline after go. restore puts the old one back. Not for parallel tests.
func SetStartDeadline(f func(until time.Time)) (restore func()) {
	old := startDeadline
	startDeadline = f
	return func() { startDeadline = old }
}
