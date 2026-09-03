package service

import "strings"

// UploadPolicy is the extension policy enforced for every new file. Its JSON
// shape is also handed to page templates so clients can offer a matching hint.
type UploadPolicy struct {
	AllowedExtensions       []string `json:"allowedExtensions"`
	AllowExtensionlessFiles bool     `json:"allowExtensionlessFiles"`
}

// Allows reports whether filename may enter the instance. An empty list is
// unrestricted by design, including extensionless names and dotfiles.
func (p UploadPolicy) Allows(filename string) bool {
	if len(p.AllowedExtensions) == 0 {
		return true
	}

	name := strings.ToLower(filename)
	for _, ext := range p.AllowedExtensions {
		if strings.HasSuffix(name, ext) {
			return true
		}
	}

	return p.AllowExtensionlessFiles && !strings.Contains(name, ".")
}

// UploadPolicy returns the current policy as a copy so callers cannot mutate
// the settings cache through its extension slice.
func (s *SettingsService) UploadPolicy() UploadPolicy {
	cfg := s.Get()
	allowed := make([]string, len(cfg.AllowedFileExtensions))
	copy(allowed, cfg.AllowedFileExtensions)
	return UploadPolicy{
		AllowedExtensions:       allowed,
		AllowExtensionlessFiles: cfg.AllowExtensionlessFiles,
	}
}
