// Package conventions checks rules about the source tree that the compiler
// and the linters do not state.
package conventions

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

const repoRoot = "../.."

// httpPackages are the packages that write HTTP responses.
var httpPackages = []string{"internal/handler", "internal/httpx", "internal/middleware", "internal/web"}

// A handler that writes an error and keeps going writes a second response on
// top of it: the client sees the error status with the success body appended.
// Once a statement has written the response, nothing that runs after it may
// touch the ResponseWriter.
func TestNothingWritesAfterTheResponse(t *testing.T) {
	fset := token.NewFileSet()
	var files []*ast.File
	for _, dir := range httpPackages {
		files = append(files, parseDir(t, fset, dir)...)
	}

	w := newResponseWriters(files)
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			var body *ast.BlockStmt
			switch fn := n.(type) {
			case *ast.FuncDecl:
				body = fn.Body
			case *ast.FuncLit:
				body = fn.Body
			}
			if body != nil {
				w.check(t, fset, file.Name.Name, body.List, false)
			}
			return true
		})
	}
}

// responseWriters knows which functions write a complete HTTP response.
type responseWriters struct {
	// writerParams holds the names given to http.ResponseWriter parameters.
	writerParams map[string]bool
	// funcs maps a package name to its response-writing functions.
	funcs map[string]map[string]bool
	// methods holds response-writing method names. Receivers are not
	// resolved, so a name counts wherever it is called with a ResponseWriter.
	methods map[string]bool
}

func newResponseWriters(files []*ast.File) *responseWriters {
	w := &responseWriters{
		writerParams: map[string]bool{},
		funcs: map[string]map[string]bool{
			"http": {"Error": true, "NotFound": true, "Redirect": true, "ServeContent": true, "ServeFile": true},
		},
		methods: map[string]bool{},
	}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			if fn, ok := n.(*ast.FuncType); ok {
				for _, name := range responseWriterParams(fn) {
					w.writerParams[name] = true
				}
			}
			return true
		})
	}

	// A helper that passes its ResponseWriter to a known writer is a writer
	// too, so repeat until no new helper is found.
	for found := true; found; {
		found = false
		for _, file := range files {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				// A helper that returns a value reports its outcome to the
				// caller, which decides whether to return.
				if !ok || fn.Body == nil || fn.Type.Results != nil ||
					len(responseWriterParams(fn.Type)) == 0 || w.declared(file.Name.Name, fn) || !w.writes(file.Name.Name, fn.Body) {
					continue
				}
				if fn.Recv != nil {
					w.methods[fn.Name.Name] = true
				} else {
					if w.funcs[file.Name.Name] == nil {
						w.funcs[file.Name.Name] = map[string]bool{}
					}
					w.funcs[file.Name.Name][fn.Name.Name] = true
				}
				found = true
			}
		}
	}
	return w
}

func responseWriterParams(fn *ast.FuncType) []string {
	var names []string
	for _, field := range fn.Params.List {
		sel, ok := field.Type.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "ResponseWriter" {
			continue
		}
		for _, name := range field.Names {
			names = append(names, name.Name)
		}
	}
	return names
}

func (w *responseWriters) declared(pkg string, fn *ast.FuncDecl) bool {
	if fn.Recv != nil {
		return w.methods[fn.Name.Name]
	}
	return w.funcs[pkg][fn.Name.Name]
}

// writes reports whether body commits a response: directly through the
// ResponseWriter, or by handing it to a function that does.
func (w *responseWriters) writes(pkg string, body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			if recv, ok := sel.X.(*ast.Ident); ok && w.writerParams[recv.Name] &&
				(sel.Sel.Name == "WriteHeader" || sel.Sel.Name == "Write") {
				found = true
			}
		}
		if w.isResponse(pkg, call) {
			found = true
		}
		return !found
	})
	return found
}

// isResponse reports whether call hands a ResponseWriter to a response-writing
// function.
func (w *responseWriters) isResponse(pkg string, call *ast.CallExpr) bool {
	passesWriter := false
	for _, arg := range call.Args {
		if ident, ok := arg.(*ast.Ident); ok && w.writerParams[ident.Name] {
			passesWriter = true
		}
	}
	if !passesWriter {
		return false
	}
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return w.funcs[pkg][fn.Name]
	case *ast.SelectorExpr:
		if qualifier, ok := fn.X.(*ast.Ident); ok && w.funcs[qualifier.Name] != nil {
			return w.funcs[qualifier.Name][fn.Sel.Name]
		}
		return w.methods[fn.Sel.Name]
	}
	return false
}

// check walks a statement list. after reports whether code that runs once the
// list has finished still uses the ResponseWriter.
func (w *responseWriters) check(t *testing.T, fset *token.FileSet, pkg string, list []ast.Stmt, after bool) {
	t.Helper()
	for i, stmt := range list {
		later := w.usedAfter(list[i+1:], after)
		if labeled, ok := stmt.(*ast.LabeledStmt); ok {
			stmt = labeled.Stmt
		}
		switch s := stmt.(type) {
		case *ast.ExprStmt:
			if call, ok := s.X.(*ast.CallExpr); ok && w.isResponse(pkg, call) && later {
				t.Errorf("%s: %s writes the response, and later code uses the ResponseWriter again; return after it",
					fset.Position(call.Pos()), exprString(call.Fun))
			}
		case *ast.BlockStmt:
			w.check(t, fset, pkg, s.List, later)
		case *ast.IfStmt:
			for branch := ast.Stmt(s); branch != nil; {
				switch b := branch.(type) {
				case *ast.IfStmt:
					w.check(t, fset, pkg, b.Body.List, later)
					branch = b.Else
				case *ast.BlockStmt:
					w.check(t, fset, pkg, b.List, later)
					branch = nil
				}
			}
		case *ast.ForStmt:
			// The next iteration runs the body again.
			w.check(t, fset, pkg, s.Body.List, later || w.uses(s.Body))
		case *ast.RangeStmt:
			w.check(t, fset, pkg, s.Body.List, later || w.uses(s.Body))
		case *ast.SwitchStmt:
			w.checkClauses(t, fset, pkg, s.Body, later)
		case *ast.TypeSwitchStmt:
			w.checkClauses(t, fset, pkg, s.Body, later)
		case *ast.SelectStmt:
			w.checkClauses(t, fset, pkg, s.Body, later)
		}
	}
}

func (w *responseWriters) checkClauses(t *testing.T, fset *token.FileSet, pkg string, body *ast.BlockStmt, after bool) {
	t.Helper()
	for _, clause := range body.List {
		switch c := clause.(type) {
		case *ast.CaseClause:
			w.check(t, fset, pkg, c.Body, after)
		case *ast.CommClause:
			w.check(t, fset, pkg, c.Body, after)
		}
	}
}

// usedAfter reports whether the statements that follow a response, or the
// code after their list, use the ResponseWriter before the function returns.
func (w *responseWriters) usedAfter(rest []ast.Stmt, after bool) bool {
	for _, stmt := range rest {
		if w.uses(stmt) {
			return true
		}
		if _, returns := stmt.(*ast.ReturnStmt); returns {
			return false
		}
	}
	return after
}

func (w *responseWriters) uses(node ast.Node) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if ident, ok := n.(*ast.Ident); ok && w.writerParams[ident.Name] {
			found = true
		}
		return !found
	})
	return found
}

func exprString(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return exprString(e.X) + "." + e.Sel.Name
	}
	return fmt.Sprintf("%T", expr)
}

// A 500 is a failure the client cannot fix, and its cause can carry SQL, file
// paths or addresses. The cause goes to the log and the client gets fixed text.
func TestServerErrorsDoNotQuoteTheCause(t *testing.T) {
	fset := token.NewFileSet()
	for _, dir := range httpPackages {
		for _, file := range parseDir(t, fset, dir) {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || !isServerError(call) {
					return true
				}
				for _, arg := range call.Args {
					if quotesError(arg) {
						t.Errorf("%s: %s sends the underlying error to the client; log it and send fixed text",
							fset.Position(call.Pos()), exprString(call.Fun))
					}
				}
				return true
			})
		}
	}
}

// isServerError reports whether call writes a 500: it is InternalError, or it
// is handed http.StatusInternalServerError.
func isServerError(call *ast.CallExpr) bool {
	if strings.HasSuffix(exprString(call.Fun), "InternalError") {
		return true
	}
	for _, arg := range call.Args {
		if exprString(arg) == "http.StatusInternalServerError" {
			return true
		}
	}
	return false
}

// quotesError reports whether expr uses err itself or the text of any error.
func quotesError(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.Ident:
			found = found || e.Name == "err"
		case *ast.CallExpr:
			if sel, ok := e.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Error" && len(e.Args) == 0 {
				found = true
			}
		}
		return !found
	})
	return found
}

// API responses marshal these structs directly, so a credential digest that
// gains a JSON name is handed to every client that can read the row. A storage
// key names an object inside the store, which no client needs to know.
func TestPrivateFieldsStayOutOfJSON(t *testing.T) {
	fset := token.NewFileSet()
	for _, dir := range []string{"internal/model", "internal/repository"} {
		for _, file := range parseDir(t, fset, dir) {
			ast.Inspect(file, func(n ast.Node) bool {
				structType, ok := n.(*ast.StructType)
				if !ok {
					return true
				}
				for _, field := range structType.Fields.List {
					tag := ""
					if field.Tag != nil {
						tag, _ = strconv.Unquote(field.Tag.Value)
					}
					jsonName, named := reflect.StructTag(tag).Lookup("json")
					for _, name := range field.Names {
						private := strings.HasSuffix(name.Name, "Hash") || (name.Name == "StorageKey" && named)
						if private && jsonName != "-" {
							t.Errorf("%s: %s must be tagged `json:\"-\"`", fset.Position(name.Pos()), name.Name)
						}
					}
				}
				return true
			})
		}
	}
}

// Two lockfiles resolve two different dependency trees. bun.lock is the one
// the build, CI and the Dockerfile install from.
func TestBunIsTheOnlyPackageManager(t *testing.T) {
	foreign := map[string]bool{
		"package-lock.json": true, "npm-shrinkwrap.json": true, "yarn.lock": true, "pnpm-lock.yaml": true,
	}
	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "data", "bin", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		if foreign[d.Name()] {
			rel, _ := filepath.Rel(repoRoot, path)
			t.Errorf("%s: dependencies are installed with bun; delete this file and run `bun install`", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// parseDir parses the non-test Go files of a directory under the repository
// root.
func parseDir(t *testing.T, fset *token.FileSet, dir string) []*ast.File {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(repoRoot, dir))
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(repoRoot, dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	if len(files) == 0 {
		t.Fatalf("no Go files in %s", dir)
	}
	return files
}
