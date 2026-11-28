package handler_test

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
)

func TestUploadCreationSanitizesFilename(t *testing.T) {
	env := handlerTestEnv(t)
	owner := env.CreateUser("filename-owner@example.com", "Owner", false)
	project := env.CreateProject(owner, "Filenames", "filename-test")
	request := tusRequests(env, project.Slug, env.GetToken(owner))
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
			name:    "filename starting with double dot",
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
			metadata := "filename " + base64.StdEncoding.EncodeToString([]byte(tt.input))
			res := request(http.MethodPost, "", metadata, "1", "")
			if tt.wantErr {
				if res.Code != http.StatusBadRequest {
					t.Errorf("upload creation = %d, want 400: %s", res.Code, res.Body.String())
				}
				return
			}
			if res.Code != http.StatusCreated {
				t.Fatalf("upload creation = %d, want 201: %s", res.Code, res.Body.String())
			}
			name, err := base64.StdEncoding.DecodeString(res.Header().Get("Upload-Filename"))
			if err != nil || string(name) != tt.want {
				t.Errorf("Upload-Filename decoded to %q, %v, want %q", name, err, tt.want)
			}
		})
	}
}

func TestUploadCreationValidatesMetadata(t *testing.T) {
	env := handlerTestEnv(t)
	owner := env.CreateUser("metadata-owner@example.com", "Owner", false)
	project := env.CreateProject(owner, "Metadata", "metadata-test")
	request := tusRequests(env, project.Slug, env.GetToken(owner))

	res := request(http.MethodPost, "", "filename YS50eHQ=,optional", "1", "")
	if res.Code != http.StatusCreated || res.Header().Get("Upload-Filename") != "YS50eHQ=" {
		t.Fatalf("valid metadata rejected: %d %s", res.Code, res.Body.String())
	}
	for _, input := range []string{
		"filename YQ==,filename Yg==",
		"filename not-base64",
		"filename YQ==,bad\tkey YQ==",
		"filename YQ==,",
		"filename YQ==," + strings.Repeat("x", 8193),
	} {
		res := request(http.MethodPost, "", input, "1", "")
		if res.Code != http.StatusBadRequest {
			t.Errorf("invalid metadata %.80q returned %d, want 400", input, res.Code)
		}
	}
}
