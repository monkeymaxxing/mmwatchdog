package store_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// Store.DB, MeasurementHistory.DB, and Hub.DB are exported so tests can
// inspect SQLite state and inject storage failures. Production code outside
// internal/store and internal/fleet must use store or fleet methods instead.
func TestOnlyStoreAndFleetAccessDatabaseHandles(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()

	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				rel, _ := filepath.Rel(root, path)
				rel = filepath.ToSlash(rel)
				if rel == "internal/store" || rel == "internal/fleet" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "DB" {
					return true
				}
				pos := fset.Position(sel.Pos())
				rel, _ := filepath.Rel(root, pos.Filename)
				t.Errorf("%s:%d accesses .DB outside internal/store and internal/fleet; add a method on store or fleet instead", rel, pos.Line)
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
