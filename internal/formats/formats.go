// Package formats has the numbers that decide about a new format (ADR 0022). They are in
// a file of their own, because the tests build the next version by replacing it.
package formats

import "time"

const (
	// Newest is the newest format that this version reads. A version that adds something
	// which the one before cannot read raises it by one, writes that only while the
	// cluster uses the new format, and adds data in it to test/testdata.
	Newest = 1
	// Settle is how long every node has to work with a version that reads a new format
	// before that starts. Until then a node can go back.
	Settle = 10 * time.Minute
	// Poll is how often the leader looks.
	Poll = 5 * time.Second
)
