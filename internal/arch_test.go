package internal_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const modulePrefix = "github.com/Dachacho/acp-connector/"

// repoRoot returns the repository root relative to the package directory
// (go test runs with the package directory as the working directory).
func repoRoot() string {
	return ".."
}

func relPath(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(rel)
}

// walkGoFiles visits every .go file under the given directories. testOnly
// restricts the walk to *_test.go files; otherwise all .go files are visited.
func walkGoFiles(t *testing.T, root string, dirs []string, testOnly bool) []string {
	t.Helper()
	var files []string
	for _, dir := range dirs {
		start := filepath.Join(root, dir)
		err := filepath.WalkDir(start, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(name, ".go") {
				return nil
			}
			if testOnly && !strings.HasSuffix(name, "_test.go") {
				return nil
			}
			files = append(files, path)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", start, err)
		}
	}
	return files
}

func parseFile(t *testing.T, fset *token.FileSet, root, path string) *ast.File {
	t.Helper()
	file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Errorf("%s: parse error: %v", relPath(root, path), err)
		return nil
	}
	return file
}

func unquoteImportPath(value string) string {
	return strings.Trim(value, "\"`")
}

func TestNoTimeSleepInTests(t *testing.T) {
	root := repoRoot()
	files := walkGoFiles(t, root, []string{"cmd", "internal"}, true)
	for _, path := range files {
		fset := token.NewFileSet()
		file := parseFile(t, fset, root, path)
		if file == nil {
			continue
		}

		// Collect local names bound to the "time" package, including aliases.
		timeNames := map[string]bool{}
		dotImported := false
		for _, imp := range file.Imports {
			if unquoteImportPath(imp.Path.Value) != "time" {
				continue
			}
			if imp.Name == nil {
				timeNames["time"] = true
				continue
			}
			switch imp.Name.Name {
			case "_":
			case ".":
				dotImported = true
			default:
				timeNames[imp.Name.Name] = true
			}
		}

		rel := relPath(root, path)
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fun := call.Fun.(type) {
			case *ast.SelectorExpr:
				ident, ok := fun.X.(*ast.Ident)
				if ok && fun.Sel.Name == "Sleep" && timeNames[ident.Name] {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d: time.Sleep call is forbidden in tests", rel, pos.Line)
				}
			case *ast.Ident:
				if dotImported && fun.Name == "Sleep" {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d: time.Sleep call is forbidden in tests", rel, pos.Line)
				}
			}
			return true
		})
	}
}

func TestNoCGOImports(t *testing.T) {
	root := repoRoot()
	files := walkGoFiles(t, root, []string{"cmd", "internal"}, false)
	for _, path := range files {
		fset := token.NewFileSet()
		file := parseFile(t, fset, root, path)
		if file == nil {
			continue
		}

		rel := relPath(root, path)
		for _, imp := range file.Imports {
			if unquoteImportPath(imp.Path.Value) == "C" {
				pos := fset.Position(imp.Pos())
				t.Errorf("%s:%d: cgo import \"C\" is forbidden", rel, pos.Line)
			}
		}
	}
}

func TestPackageImportBoundaries(t *testing.T) {
	type rule struct {
		forbiddenExact  []string
		forbiddenPrefix []string
	}

	importPath := func(rel string) string {
		return modulePrefix + rel
	}

	rules := map[string]rule{
		"internal/store": {
			forbiddenExact: []string{
				importPath("internal/httpapi"),
				importPath("internal/provider"),
				importPath("internal/mcp"),
			},
			forbiddenPrefix: []string{
				importPath("cmd/"),
			},
		},
		"internal/provider": {
			forbiddenExact: []string{
				importPath("internal/httpapi"),
			},
			forbiddenPrefix: []string{
				importPath("cmd/"),
			},
		},
		"internal/mcp": {
			forbiddenExact: []string{
				importPath("internal/httpapi"),
				importPath("internal/provider"),
				importPath("internal/store"),
			},
			forbiddenPrefix: []string{
				importPath("cmd/"),
			},
		},
		"internal/checkpoint": {
			forbiddenExact: []string{
				importPath("internal/httpapi"),
				importPath("internal/provider"),
				importPath("internal/mcp"),
			},
		},
	}

	root := repoRoot()
	files := walkGoFiles(t, root, []string{"internal"}, false)
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		rel := relPath(root, path)
		pkgDir := filepath.ToSlash(filepath.Dir(rel))
		rule, ok := rules[pkgDir]
		if !ok {
			continue
		}

		fset := token.NewFileSet()
		file := parseFile(t, fset, root, path)
		if file == nil {
			continue
		}

		for _, imp := range file.Imports {
			impPath := unquoteImportPath(imp.Path.Value)
			forbidden := false
			for _, exact := range rule.forbiddenExact {
				if impPath == exact {
					forbidden = true
					break
				}
			}
			if !forbidden {
				for _, prefix := range rule.forbiddenPrefix {
					if strings.HasPrefix(impPath, prefix) {
						forbidden = true
						break
					}
				}
			}
			if forbidden {
				pos := fset.Position(imp.Pos())
				t.Errorf("%s:%d: package %s must not import %s", rel, pos.Line, pkgDir, impPath)
			}
		}
	}
}
