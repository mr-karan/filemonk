package storage

import "github.com/google/uuid"

// NewObjectKey is opaque to callers. Names and paths can change without
// moving objects or affecting keys used by existing files.
func NewObjectKey(projectID uuid.UUID) string {
	return projectID.String() + "/objects/" + uuid.NewString()
}

func NewUploadBlockKey(uploadID uuid.UUID) string {
	return "uploads/" + uploadID.String() + "/" + uuid.NewString()
}
