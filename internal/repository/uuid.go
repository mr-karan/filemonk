package repository

import (
	"github.com/google/uuid"
)

// NewUUID generates an unpredictable v4 identifier for a new row. Resource IDs
// must not be enumerable.
func NewUUID() uuid.UUID {
	return uuid.New()
}
