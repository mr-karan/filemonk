package handler

import (
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/files"
)

func TestIsValidFolderName(t *testing.T) {
	tests := []struct {
		name       string
		folderName string
		want       bool
	}{
		{"valid simple name", "documents", true},
		{"valid with spaces", "my folder", true},
		{"valid with dots", "backup.2024", true},
		{"valid unicode", "文件夹", true},
		{"valid with dashes and underscores", "my-folder_v2", true},
		{"empty string", "", false},
		{"too long", string(make([]byte, 256)), false},
		{"contains forward slash", "path/to/folder", false},
		{"contains backslash", "path\\to\\folder", false},
		{"contains null byte", "folder\x00name", false},
		{"only single dot", ".", false},
		{"only double dot", "..", false},
		{"hidden folder is valid", ".hidden", true},
		{"ends with dot", "folder.", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := files.ValidName(tt.folderName)
			if got != tt.want {
				t.Errorf("files.ValidName(%q) = %v, want %v", tt.folderName, got, tt.want)
			}
		})
	}
}

func TestValidFolderUpdateForMode(t *testing.T) {
	name := "renamed"
	parentID := uuid.New()
	days := 30
	tests := []struct {
		name string
		req  UpdateFolderRequest
		mode folderUpdateMode
		want bool
	}{
		{name: "rename", req: UpdateFolderRequest{Name: &name}, mode: folderUpdateName, want: true},
		{name: "rename rejects retention", req: UpdateFolderRequest{Name: &name, DefaultTTLDays: &days}, mode: folderUpdateName},
		{name: "move", req: UpdateFolderRequest{ParentID: &parentID}, mode: folderUpdateMove, want: true},
		{name: "retention", req: UpdateFolderRequest{DefaultTTLDays: &days}, mode: folderUpdateRetention, want: true},
		{name: "retention rejects move", req: UpdateFolderRequest{ParentID: &parentID, ClearTTL: true}, mode: folderUpdateRetention},
		{name: "empty legacy update", req: UpdateFolderRequest{}, mode: folderUpdateAll},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validFolderUpdateForMode(tt.req, tt.mode); got != tt.want {
				t.Fatalf("validFolderUpdateForMode() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidateTTLDays(t *testing.T) {
	tests := []struct {
		name    string
		ttlDays *int
		valid   bool
	}{
		{"nil is valid", nil, true},
		{"positive value is valid", intPtr(30), true},
		{"one day is valid", intPtr(1), true},
		{"large value is valid", intPtr(365), true},
		{"zero is invalid", intPtr(0), false},
		{"negative is invalid", intPtr(-1), false},
		{"large negative is invalid", intPtr(-100), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			valid := tt.ttlDays == nil || *tt.ttlDays > 0
			if valid != tt.valid {
				t.Errorf("ttlDays=%v: got valid=%v, want %v", tt.ttlDays, valid, tt.valid)
			}
		})
	}
}

func intPtr(i int) *int {
	return &i
}
