package web

import (
	"reflect"
	"strings"
	"testing"
	"unicode"
)

// TestNewServerCopiesEveryDependency guards a constructor that assigns twenty
// fields by hand.
//
// It exists because one of them was missed: LoginAttempts was threaded through
// main, added to Deps, read by the login form — and never copied, so the field
// was nil and every password login through the HTML UI panicked on a nil
// limiter and returned 500. Nothing failed, because no Go test builds this
// server; the defect was only reachable through a browser.
//
// A test for that one field would have caught that one field. This asserts the
// general property instead: every Deps field arrives somewhere in Server, so
// the next one added cannot be silently dropped.
func TestNewServerCopiesEveryDependency(t *testing.T) {
	depsType := reflect.TypeOf(Deps{})
	deps := reflect.New(depsType).Elem()

	// AssetVersion is consumed by the renderer rather than stored, so it has no
	// counterpart to check. Everything else must land on the struct.
	consumedByRenderer := map[string]bool{"AssetVersion": true}

	for i := range depsType.NumField() {
		field := deps.Field(i)
		switch field.Kind() {
		case reflect.Pointer:
			field.Set(reflect.New(field.Type().Elem()))
		case reflect.String:
			field.SetString("set")
		default:
			t.Fatalf("Deps.%s is a %s, which this test does not know how to populate",
				depsType.Field(i).Name, field.Kind())
		}
	}

	srv, err := NewServer(deps.Interface().(Deps))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	got := reflect.ValueOf(srv).Elem()
	for i := range depsType.NumField() {
		name := depsType.Field(i).Name
		if consumedByRenderer[name] {
			continue
		}

		target := got.FieldByName(unexport(name))
		if !target.IsValid() {
			t.Errorf("Deps.%s has no %s field on Server", name, unexport(name))
			continue
		}
		if target.IsZero() {
			t.Errorf("NewServer does not copy Deps.%s — Server.%s is still zero",
				name, unexport(name))
		}
	}
}

// unexport maps a Deps field name to the Server field it is copied into.
// Server.patRepo comes from Deps.PATRepo, so the whole leading run of capitals
// is lowered, not just the first letter.
func unexport(name string) string {
	lead := 0
	for lead < len(name) && unicode.IsUpper(rune(name[lead])) {
		lead++
	}
	if lead > 1 && lead < len(name) {
		lead--
	}
	return strings.ToLower(name[:lead]) + name[lead:]
}
