package web

import (
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/listing"
)

// uiSource is ui/ in the working tree. It is read from disk rather than
// through ui.FS, which leaves out src/ and tools/.
var uiSource = os.DirFS("../../ui")

func readUI(t *testing.T, name string) string {
	t.Helper()
	data, err := fs.ReadFile(uiSource, name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// templates returns every view and partial by path.
func templates(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, pattern := range []string{"views/*.html", "partials/*.html"} {
		names, err := fs.Glob(uiSource, pattern)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			out[name] = readUI(t, name)
		}
	}
	if len(out) == 0 {
		t.Fatal("no templates found under ui/")
	}
	return out
}

// A view is found by the name of its page, and a page that leaves out the
// shell renders without the stylesheet, the scripts or the sidebar.
func TestEveryViewDefinesItsPageInsideAShell(t *testing.T) {
	views, err := fs.Glob(uiSource, "views/*.html")
	if err != nil {
		t.Fatal(err)
	}
	defined := map[string]bool{}
	for _, name := range views {
		if name == "views/base.html" {
			continue
		}
		page := "page-" + strings.TrimSuffix(path.Base(name), ".html")
		defined[page] = true
		source := readUI(t, name)
		if !regexp.MustCompile(`\{\{-?\s*define "` + page + `"`).MatchString(source) {
			t.Errorf(`%s: must wrap its body in {{ define %q }}`, name, page)
		}
		shell := func(prefix string) bool {
			return strings.Contains(source, `{{ template "`+prefix+`header" . }}`) &&
				strings.Contains(source, `{{ template "`+prefix+`footer" . }}`)
		}
		if !shell("") && !shell("bare-") {
			t.Errorf(`%s: must open with {{ template "header" . }} and close with {{ template "footer" . }}, or the bare- pair for a page without a sidebar`, name)
		}
	}

	rendered := map[string]bool{}
	sources, err := fs.Glob(os.DirFS("."), "*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range sources {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range regexp.MustCompile(`"(page-[a-z-]+)"`).FindAllStringSubmatch(string(data), -1) {
			rendered[match[1]] = true
		}
	}
	for page := range rendered {
		if !defined[page] {
			t.Errorf("internal/web renders %q, which no file in ui/views defines", page)
		}
	}
	for page := range defined {
		if !rendered[page] {
			t.Errorf("ui/views defines %q, which internal/web never renders", page)
		}
	}
}

// A script or stylesheet URL that matches nothing in the build is a 404 the
// browser reports and the server does not.
func TestStaticReferencesResolve(t *testing.T) {
	vendored := map[string]bool{}
	for _, match := range regexp.MustCompile(`'(vendor/[^']+)'`).FindAllStringSubmatch(readUI(t, "build.mjs"), -1) {
		vendored[match[1]] = true
	}
	entryPoint := regexp.MustCompile(`^js/(main|preview-worker|views/[a-z-]+)\.js$`)

	for name, source := range templates(t) {
		for _, match := range regexp.MustCompile(`/static/([A-Za-z0-9_./-]+)`).FindAllStringSubmatch(source, -1) {
			asset := match[1]
			var origin string
			switch {
			case vendored[asset]:
				continue
			case asset == "style.css":
				origin = "src/css/style.css"
			case entryPoint.MatchString(asset):
				origin = "src/" + asset
			default:
				// build.mjs bundles only its entry points, so any other
				// script is not served under its own name.
				origin = "src/static/" + asset
			}
			if _, err := fs.Stat(uiSource, origin); err != nil {
				t.Errorf("%s: /static/%s has no source at ui/%s", name, asset, origin)
			}
		}
	}
}

// An icon missing from the sprite renders as an empty box with no error
// anywhere. The sprite is committed, so it must also match the list
// tools/gen-icons.mjs builds it from.
func TestIconsAreInTheSprite(t *testing.T) {
	var sprite []string
	for _, match := range regexp.MustCompile(`<symbol id="icon-([^"]+)"`).FindAllStringSubmatch(readUI(t, "src/static/icons.svg"), -1) {
		sprite = append(sprite, match[1])
	}

	generator := readUI(t, "tools/gen-icons.mjs")
	list := regexp.MustCompile(`(?s)const ICONS = \[(.*?)\];`).FindStringSubmatch(generator)
	if list == nil {
		t.Fatal("ui/tools/gen-icons.mjs: no ICONS list found")
	}
	var listed []string
	for _, match := range regexp.MustCompile(`'([^']+)'`).FindAllStringSubmatch(list[1], -1) {
		listed = append(listed, match[1])
	}
	if !slices.Equal(sprite, listed) {
		t.Errorf("ui/src/static/icons.svg does not match ICONS in ui/tools/gen-icons.mjs; regenerate it as that file describes\n sprite: %v\n ICONS:  %v", sprite, listed)
	}

	for name, source := range templates(t) {
		for _, match := range regexp.MustCompile(`\bIcon "([^"]+)"`).FindAllStringSubmatch(source, -1) {
			if !slices.Contains(sprite, match[1]) {
				t.Errorf("%s: icon %q is not in the sprite; add it to ICONS in ui/tools/gen-icons.mjs and regenerate", name, match[1])
			}
		}
	}
	for _, kind := range []string{"image", "video", "audio", "document", "archive", "code", "folder", "generic"} {
		if icon := listing.FileKindIcon(kind); !slices.Contains(sprite, icon) {
			t.Errorf("listing.FileKindIcon(%q) = %q, which is not in the sprite", kind, icon)
		}
	}
}

// A literal colour is right in one scheme and wrong in the other. Colours are
// defined once, as custom properties with a light and a dark value, and used
// through var().
func TestColoursComeFromTokens(t *testing.T) {
	literal := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b|\b(rgb|hsl)a?\(`)

	css := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(readUI(t, "src/css/style.css"), "")
	for _, match := range regexp.MustCompile(`([\w-]+)\s*:([^;{}]+)`).FindAllStringSubmatch(css, -1) {
		property, value := match[1], match[2]
		if literal.MatchString(value) && !strings.HasPrefix(property, "--") {
			t.Errorf("ui/src/css/style.css: `%s:%s` hardcodes a colour; use a token such as var(--primary), or define one in :root", property, value)
		}
	}

	for name, source := range templates(t) {
		for _, style := range regexp.MustCompile(`style="[^"]*"`).FindAllString(source, -1) {
			if literal.MatchString(style) {
				t.Errorf("%s: %s hardcodes a colour; use a token such as var(--primary)", name, style)
			}
		}
	}
}

// Custom and combined roles carry permissions a role name does not reveal, so
// a control gated on the name disagrees with what the API then authorizes.
// Templates gate on .Perms, the authorization.Capabilities for the request.
func TestTemplatesDoNotBranchOnRoleNames(t *testing.T) {
	comparison := regexp.MustCompile(`\{\{[^}]*\b(eq|ne)\s[^}]*\bRole\b[^}]*\}\}`)
	for name, source := range templates(t) {
		for _, action := range comparison.FindAllString(source, -1) {
			t.Errorf("%s: %s compares a role name; gate the control on .Perms instead", name, action)
		}
	}
}
