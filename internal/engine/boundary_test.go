package engine

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestGitopsEngineImportsStayInsideEngine(t *testing.T) {
	root := filepath.Join("..", "..")
	const module = "github.com/argoproj/argo-cd/gitops-engine"
	err := fs.WalkDir(os.DirFS(root), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path == "internal/engine" || path == "docs/plans" || entry.Name() == "vendor" || (path != "." && strings.HasPrefix(entry.Name(), ".")) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, path), nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range f.Imports {
			name, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			if name == module || strings.HasPrefix(name, module+"/") {
				t.Errorf("%s imports %s; use internal/engine", path, name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
