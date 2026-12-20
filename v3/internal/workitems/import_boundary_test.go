package workitems

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

func TestImportBoundary(t *testing.T) {
	if err := checkImportBoundary(os.DirFS("../..")); err != nil {
		t.Fatal(err)
	}
}

// Scan both complete trees, including tests and build-tagged files. For other
// internal packages follow only the files imported by their consumers, not
// unrelated subpackages or the dependencies of their own tests.
func checkImportBoundary(tree fs.FS) error {
	const tracker, cli = "internal/workitems", "cmd/df-items"
	pending := []string{tracker, cli}
	seen := map[string]bool{tracker: true, cli: true}
	for len(pending) != 0 {
		dir := pending[0]
		pending = pending[1:]
		files, err := goSources(tree, dir, dir == tracker || dir == cli)
		if err != nil {
			return err
		}
		for _, name := range files {
			deps, err := internalImports(tree, name)
			if err != nil {
				return err
			}
			for _, dep := range deps {
				if !seen[dep] {
					seen[dep] = true
					pending = append(pending, dep)
				}
			}
		}
	}
	return nil
}

func goSources(tree fs.FS, dir string, recursive bool) ([]string, error) {
	var files []string
	err := fs.WalkDir(tree, dir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if !recursive && name != dir {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(name, ".go") && (recursive || !strings.HasSuffix(name, "_test.go")) {
			files = append(files, name)
		}
		return nil
	})
	if err == nil && len(files) == 0 {
		return nil, fmt.Errorf("no Go sources scanned in %s", dir)
	}
	return files, err
}

func internalImports(tree fs.FS, name string) ([]string, error) {
	src, err := fs.ReadFile(tree, name)
	if err != nil {
		return nil, err
	}
	positions := token.NewFileSet()
	file, err := parser.ParseFile(positions, name, src, parser.ImportsOnly)
	if err != nil {
		return nil, err
	}
	var deps []string
	for _, spec := range file.Imports {
		imp, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", positions.Position(spec.Pos()), err)
		}
		relative, ok := strings.CutPrefix(imp, "df3/internal/")
		if !ok {
			continue
		}
		first, _, _ := strings.Cut(relative, "/")
		if first == "book" || first == "engine" {
			return nil, fmt.Errorf("%s: forbidden import %q", positions.Position(spec.Pos()), imp)
		}
		deps = append(deps, "internal/"+relative)
	}
	return deps, nil
}

func TestImportBoundaryDetectsDirectAndTransitiveImports(t *testing.T) {
	for _, tc := range []struct{ file, source, forbidden string }{
		{"internal/workitems/sub/tagged_test.go", `import _ "df3/internal/\x62ook"`, "df3/internal/book"},
		{"cmd/df-items/main.go", "import alias `df3/internal/engine`", "df3/internal/engine"},
		{"internal/leaf/leaf.go", `import . "df3/internal/book"`, "df3/internal/book"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			tree := fstest.MapFS{
				"internal/workitems/items.go": {Data: []byte(`package workitems // no import "df3/internal/book"`)},
				"cmd/df-items/main.go":        {Data: []byte(`package main; import "df3/internal/middle"`)},
				"internal/middle/middle.go":   {Data: []byte(`package middle; import "df3/internal/leaf"`)},
				"internal/leaf/leaf.go":       {Data: []byte(`package leaf`)},
			}
			if err := checkImportBoundary(tree); err != nil {
				t.Fatal(err)
			}
			tree[tc.file] = &fstest.MapFile{Data: []byte("//go:build other\n\npackage sample\n" + tc.source)}
			err := checkImportBoundary(tree)
			if err == nil || !strings.Contains(err.Error(), tc.file) || !strings.Contains(err.Error(), tc.forbidden) {
				t.Fatalf("expected %s importing %s, got %v", tc.file, tc.forbidden, err)
			}
		})
	}
}
