package repository

import (
	"github.com/google/uuid"
)

// NewUUID returns a random v4 identifier for a new row.
//
// This must stay random. A previous implementation derived IDs from a
// process-local counter, which made every identifier both predictable and
// repeated after a restart — the same sequence replayed from zero, colliding
// with rows the last run had already inserted. Resource IDs are also the only
// thing standing between an outsider and a direct-object reference, so they
// must not be enumerable.
func NewUUID() uuid.UUID {
	return uuid.New()
}
