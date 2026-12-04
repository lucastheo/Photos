//go:build race

package sqlite_test

import "time"

const (
	perfSeedCount  = 2_000
	perfP95Budget  = time.Duration(0)
	perfIterations = 3
)
