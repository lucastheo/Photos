//go:build !race

package sqlite_test

import "time"

const (
	perfSeedCount  = 10_000
	perfP95Budget  = 25 * time.Millisecond
	perfIterations = 40
)
