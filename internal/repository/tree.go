package repository

// TreeStore owns the files, folders, and revisions that share a project's
// mutation lock, including entries in the trash.
type TreeStore struct {
	db           *DB
	recordEvents bool
}

// NewTreeStore writes no file events when recordEvents is false, which also
// saves each change the check whether anything needs one.
func NewTreeStore(db *DB, recordEvents bool) *TreeStore {
	return &TreeStore{db: db, recordEvents: recordEvents}
}
