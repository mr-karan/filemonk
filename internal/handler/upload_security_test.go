package handler

import (
	"strings"
	"testing"
)

func TestSanitizeFilename(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{
			name:    "simple filename",
			input:   "document.pdf",
			want:    "document.pdf",
			wantErr: false,
		},
		{
			name:    "filename with spaces",
			input:   "my document.pdf",
			want:    "my document.pdf",
			wantErr: false,
		},
		{
			name:    "path traversal with ../",
			input:   "../../../etc/passwd",
			want:    "passwd",
			wantErr: false,
		},
		{
			name:    "path traversal with absolute path",
			input:   "/etc/passwd",
			want:    "passwd",
			wantErr: false,
		},
		{
			name:    "windows path traversal rejected",
			input:   `..\..\windows\system32\config`,
			want:    "",
			wantErr: true,
		},
		{
			name:    "mixed separators",
			input:   `../foo\bar/baz`,
			want:    "baz",
			wantErr: false,
		},
		{
			name:    "double dot only",
			input:   "..",
			want:    "",
			wantErr: true,
		},
		{
			name:    "single dot only",
			input:   ".",
			want:    "",
			wantErr: true,
		},
		{
			name:    "empty string",
			input:   "",
			want:    "",
			wantErr: true,
		},
		{
			name:    "hidden file is valid",
			input:   ".gitignore",
			want:    ".gitignore",
			wantErr: false,
		},
		{
			name:    "unicode filename",
			input:   "文档.pdf",
			want:    "文档.pdf",
			wantErr: false,
		},
		{
			name:    "filename starting with double dot but valid",
			input:   "..myfile.txt",
			want:    "",
			wantErr: true,
		},
		{
			name:    "nested path gets base only",
			input:   "foo/bar/baz.txt",
			want:    "baz.txt",
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sanitizeFilename(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("sanitizeFilename() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("sanitizeFilename() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUploadMetadataValidation(t *testing.T) {
	metadata, err := parseUploadMetadata("filename YS50eHQ=,optional")
	if err != nil || metadata["filename"] != "a.txt" || metadata["optional"] != "" {
		t.Fatalf("valid metadata rejected: %v, %v", metadata, err)
	}
	for _, input := range []string{
		"filename YQ==,filename Yg==",
		"filename not-base64",
		"bad\tkey YQ==",
		"filename YQ==,",
		strings.Repeat("x", 8193),
	} {
		if _, err := parseUploadMetadata(input); err == nil {
			t.Errorf("invalid metadata accepted: %.80q", input)
		}
	}
}
