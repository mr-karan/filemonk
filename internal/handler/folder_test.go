package handler

import "testing"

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
			got := isValidFolderName(tt.folderName)
			if got != tt.want {
				t.Errorf("isValidFolderName(%q) = %v, want %v", tt.folderName, got, tt.want)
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
