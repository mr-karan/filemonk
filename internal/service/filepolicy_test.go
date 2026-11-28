package service

import (
	"fmt"
	"reflect"
	"testing"
)

func TestFileExtensionPolicyNormalisesAndMatches(t *testing.T) {
	settings := DefaultSettings()
	settings.AllowedFileExtensions = []string{" PDF ", ".tar.gz", "jpg", ".pdf", ".ENV"}
	settings.AllowExtensionlessFiles = true
	if err := settings.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}

	wantExtensions := []string{".env", ".jpg", ".pdf", ".tar.gz"}
	if !reflect.DeepEqual(settings.AllowedFileExtensions, wantExtensions) {
		t.Fatalf("AllowedFileExtensions = %#v, want %#v", settings.AllowedFileExtensions, wantExtensions)
	}

	policy := UploadPolicy{
		AllowedExtensions:       settings.AllowedFileExtensions,
		AllowExtensionlessFiles: settings.AllowExtensionlessFiles,
	}
	for _, filename := range []string{"REPORT.PDF", "backup.tar.gz", ".env", "README"} {
		if !policy.Allows(filename) {
			t.Errorf("Allows(%q) = false, want true", filename)
		}
	}
	for _, filename := range []string{"script.sh.txt", "file.", ".gitignore"} {
		if policy.Allows(filename) {
			t.Errorf("Allows(%q) = true, want false", filename)
		}
	}
}

func TestFileExtensionPolicyEmptyListIsUnrestricted(t *testing.T) {
	policy := UploadPolicy{}
	for _, filename := range []string{"script.sh", "README", ".env", "archive.tar.gz"} {
		if !policy.Allows(filename) {
			t.Errorf("Allows(%q) = false with no configured extensions", filename)
		}
	}
}

func TestFileExtensionPolicyRejectsInvalidSettings(t *testing.T) {
	tests := []struct {
		name       string
		extensions []string
	}{
		{"empty", []string{""}},
		{"dot only", []string{"..."}},
		{"path", []string{"dir/pdf"}},
		{"whitespace", []string{"portable document"}},
		{"wildcard", []string{"*.pdf"}},
		{"too long", []string{".abcdefghijklmnopqrstuvwxyzabcdef"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			settings := DefaultSettings()
			settings.AllowedFileExtensions = tt.extensions
			if err := settings.Validate(); err == nil {
				t.Fatal("Validate() error = nil, want invalid extension error")
			}
		})
	}

	settings := DefaultSettings()
	for i := 0; i < 101; i++ {
		settings.AllowedFileExtensions = append(settings.AllowedFileExtensions, fmt.Sprintf(".ext%03d", i))
	}
	if err := settings.Validate(); err == nil {
		t.Fatal("Validate() error = nil, want too many extensions error")
	}
}
