package handler

import (
	"strings"
	"testing"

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
		{"too long", strings.Repeat("a", 256), false},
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
