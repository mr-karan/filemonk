package storage

import (
	"strings"

	"github.com/google/uuid"
)

// NewObjectKey is opaque to callers. Names and paths can change without
// moving objects or affecting keys used by existing files.
func NewObjectKey(projectID uuid.UUID) string {
	return projectID.String() + "/objects/" + uuid.NewString()
}

func NewUploadBlockKey(uploadID uuid.UUID) string {
	return "uploads/" + uploadID.String() + "/" + uuid.NewString()
}

// isObjectKey reports whether key has a form that this file creates. A bucket
// or directory can hold other things too.
func isObjectKey(key string) bool {
	parts := strings.Split(key, "/")
	if len(parts) != 3 || !isUUID(parts[2]) {
		return false
	}
	return parts[0] == "uploads" && isUUID(parts[1]) || parts[1] == "objects" && isUUID(parts[0])
}

func isUUID(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id.String() == s
}
