package repository

// TreeStore owns the files, folders, and revisions that share a project's
// mutation lock, including entries in the trash.
type TreeStore struct {
	db *DB
}

func NewTreeStore(db *DB) *TreeStore {
	return &TreeStore{db: db}
}
