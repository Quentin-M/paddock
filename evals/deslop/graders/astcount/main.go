package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

func main() {
	fset := token.NewFileSet()
	files, astNodes := 0, 0
	exportedSymbols := 0
	deps := map[string]struct{}{}
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if (name != "." && strings.HasPrefix(name, ".")) || name == "graders" || name == "astcount" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		files++
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			switch n.(type) {
			case *ast.Comment, *ast.CommentGroup:
				return false
			}
			astNodes++
			return true
		})
		for _, decl := range f.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				if decl.Name != nil && ast.IsExported(decl.Name.Name) {
					exportedSymbols++
				}
			case *ast.GenDecl:
				if decl.Tok == token.TYPE {
					for _, spec := range decl.Specs {
						if ts, ok := spec.(*ast.TypeSpec); ok && ast.IsExported(ts.Name.Name) {
							exportedSymbols++
						}
					}
				}
			}
		}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			deps[p] = struct{}{}
		}
		return nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if files == 0 {
		fmt.Fprintln(os.Stderr, "found 0 non-test .go files")
		os.Exit(1)
	}
	depList := make([]string, 0, len(deps))
	var externalDeps []string
	for dep := range deps {
		depList = append(depList, dep)
		first, _, _ := strings.Cut(dep, "/")
		if strings.Contains(first, ".") {
			externalDeps = append(externalDeps, dep)
		}
	}
	sort.Strings(depList)
	sort.Strings(externalDeps)
	fmt.Fprintf(os.Stderr, "size: files=%d ast_nodes=%d exported_symbols=%d direct_deps=%d external_deps=%v deps=%v\n", files, astNodes, exportedSymbols, len(deps), externalDeps, depList)
	fmt.Printf("BenchmarkDeslop 1 %d nodes\n", astNodes)
}
