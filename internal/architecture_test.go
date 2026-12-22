package internal_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestPackageBoundaries(t *testing.T) {
	const module = "github.com/elonnzhang/herdrex/"
	for _, boundary := range []struct {
		source    string
		forbidden []string
		shallow   bool // leave out the packages below source
	}{
		{"pkg/rex", []string{"pkg/herdr", "pkg/hc", "pkg/tmux", "internal", "cmd"}, false},
		{"pkg/herdr", []string{"pkg/rex", "pkg/hc", "pkg/tmux", "internal", "cmd"}, false},
		{"pkg/hc", []string{"pkg/rex", "pkg/herdr", "pkg/tmux", "internal", "cmd"}, false},
		{"pkg/tmux", []string{"pkg/rex", "pkg/herdr", "pkg/hc", "internal", "cmd"}, false},
		{"pkg/util", []string{"pkg/rex", "pkg/herdr", "pkg/hc", "pkg/tmux", "internal", "cmd"}, false},
		{"internal", []string{"cmd"}, false},
		{"pkg/programstatus", []string{"pkg/rex", "pkg/herdr", "pkg/hc", "pkg/tmux", "pkg/util", "internal", "cmd"}, false},
		{"internal/registry", []string{"cmd"}, false},
		{"internal/e2e", []string{"cmd"}, false},
		{"internal/backend", []string{"pkg/herdr", "pkg/hc", "pkg/tmux", "internal/backend/herdr", "internal/backend/hc", "internal/backend/tmux", "cmd"}, true},
		{"internal/backend/common", []string{"pkg/herdr", "pkg/hc", "pkg/tmux", "internal/backend", "internal/registry", "internal/e2e", "cmd"}, false},
		{"internal/backend/herdr", []string{"pkg/hc", "pkg/tmux", "internal/backend/hc", "internal/backend/tmux", "cmd"}, false},
		{"internal/backend/hc", []string{"pkg/herdr", "pkg/tmux", "internal/backend/herdr", "internal/backend/tmux", "cmd"}, false},
		{"internal/backend/tmux", []string{"pkg/herdr", "pkg/hc", "internal/backend/herdr", "internal/backend/hc", "cmd"}, false},
		{"plugin", []string{"pkg", "internal", "cmd", "tools"}, false}, // a leaf: it only embeds init.lua
		{"tools", []string{"internal", "cmd"}, false},                  // probes and generators speak to servers as clients
	} {
		t.Run(boundary.source, func(t *testing.T) {
			root := filepath.Join("..", boundary.source)
			if _, err := os.Stat(root); err != nil {
				t.Fatalf("%s: %v; drop or fix the boundary", boundary.source, err)
			}
			err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if entry.IsDir() && boundary.shallow && path != root {
					return fs.SkipDir
				}
				if entry.IsDir() || filepath.Ext(path) != ".go" {
					return nil
				}
				file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
				if err != nil {
					return err
				}
				for _, spec := range file.Imports {
					importPath, err := strconv.Unquote(spec.Path.Value)
					if err != nil {
						return err
					}
					for _, prefix := range boundary.forbidden {
						if importPath == module+prefix || strings.HasPrefix(importPath, module+prefix+"/") {
							t.Errorf("%s imports %s across the %s package boundary", path, importPath, boundary.source)
						}
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRexDataHandshakeFrameOwnership(t *testing.T) {
	const dir = "../pkg/rex/server"
	positions := token.NewFileSet()
	type parsedFile struct {
		file    *ast.File
		imports map[string]bool
	}
	var files []parsedFile
	funcsByName := map[string][]*ast.FuncDecl{}
	funcFile := map[*ast.FuncDecl]parsedFile{}

	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(positions, path, nil, 0)
		if err != nil {
			return err
		}
		imports := map[string]bool{}
		for _, spec := range f.Imports {
			if spec.Name != nil {
				imports[spec.Name.Name] = true
				continue
			}
			p, err := strconv.Unquote(spec.Path.Value)
			if err == nil {
				if idx := strings.LastIndex(p, "/"); idx >= 0 {
					p = p[idx+1:]
				}
				imports[p] = true
			}
		}
		pf := parsedFile{file: f, imports: imports}
		files = append(files, pf)
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				funcsByName[fn.Name.Name] = append(funcsByName[fn.Name.Name], fn)
				funcFile[fn] = pf
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	tainted := map[*ast.FuncDecl]map[string]bool{}
	mark := func(fn *ast.FuncDecl, name string) bool {
		if name == "" || name == "_" {
			return false
		}
		if tainted[fn] == nil {
			tainted[fn] = map[string]bool{}
		}
		if tainted[fn][name] {
			return false
		}
		tainted[fn][name] = true
		return true
	}

	paramName := func(fn *ast.FuncDecl, idx int) string {
		if fn.Type == nil || fn.Type.Params == nil {
			return ""
		}
		pos := 0
		for _, field := range fn.Type.Params.List {
			if len(field.Names) == 0 {
				pos++
				continue
			}
			for _, name := range field.Names {
				if pos == idx {
					return name.Name
				}
				pos++
			}
		}
		return ""
	}

	unwrapIdent := func(expr ast.Expr) *ast.Ident {
		for {
			switch e := expr.(type) {
			case *ast.Ident:
				return e
			case *ast.ParenExpr:
				expr = e.X
			case *ast.CallExpr:
				// Handle conversions like []byte(msg).
				if len(e.Args) == 1 {
					if _, ok := e.Fun.(*ast.ArrayType); ok {
						expr = e.Args[0]
						continue
					}
				}
				return nil
			default:
				return nil
			}
		}
	}

	foundServeData := false
	foundServeDataFrame := false

	// Seed taint from any 3-result *.Read(...) call across all functions in pkg/rex/server.
	for fn := range funcFile {
		if fn.Name.Name == "serveData" {
			foundServeData = true
		}
		for node := range ast.Preorder(fn.Body) {
			assign, ok := node.(*ast.AssignStmt)
			if !ok || len(assign.Lhs) != 3 || len(assign.Rhs) != 1 {
				continue
			}
			call, ok := assign.Rhs[0].(*ast.CallExpr)
			if !ok {
				continue
			}
			method, ok := call.Fun.(*ast.SelectorExpr)
			message, named := assign.Lhs[1].(*ast.Ident)
			if ok && named && method.Sel.Name == "Read" && message.Name != "_" {
				mark(fn, message.Name)
				if fn.Name.Name == "serveData" {
					foundServeDataFrame = true
				}
			}
		}
	}

	if !foundServeData {
		t.Fatal("cannot identify the Rex data handler")
	}
	if !foundServeDataFrame {
		t.Fatal("cannot identify the WebSocket handshake frame in serveData")
	}

	// Propagate taint through aliases and package-local helper calls to a fixed point.
	for changed := true; changed; {
		changed = false
		for fn, pf := range funcFile {
			fnTaint := tainted[fn]
			if len(fnTaint) == 0 {
				continue
			}
			for node := range ast.Preorder(fn.Body) {
				switch stmt := node.(type) {
				case *ast.AssignStmt:
					if len(stmt.Lhs) == len(stmt.Rhs) {
						for i, rhs := range stmt.Rhs {
							if src := unwrapIdent(rhs); src != nil && fnTaint[src.Name] {
								if dst, ok := stmt.Lhs[i].(*ast.Ident); ok && mark(fn, dst.Name) {
									changed = true
								}
							}
						}
					}
				case *ast.ValueSpec:
					if len(stmt.Names) == len(stmt.Values) {
						for i, val := range stmt.Values {
							if src := unwrapIdent(val); src != nil && fnTaint[src.Name] {
								if mark(fn, stmt.Names[i].Name) {
									changed = true
								}
							}
						}
					}
				case *ast.CallExpr:
					var calleeName string
					switch fun := stmt.Fun.(type) {
					case *ast.Ident:
						calleeName = fun.Name
					case *ast.SelectorExpr:
						if x, ok := fun.X.(*ast.Ident); ok && !fnTaint[x.Name] && pf.imports[x.Name] {
							continue
						}
						calleeName = fun.Sel.Name
					}
					if calleeName == "" {
						continue
					}
					for i, arg := range stmt.Args {
						src := unwrapIdent(arg)
						if src == nil || !fnTaint[src.Name] {
							continue
						}
						for _, callee := range funcsByName[calleeName] {
							if mark(callee, paramName(callee, i)) {
								changed = true
							}
						}
					}
				}
			}
		}
	}

	// Report any direct indexing or slicing of a tainted handshake frame across pkg/rex/server.
	for fn := range funcFile {
		fnTaint := tainted[fn]
		if len(fnTaint) == 0 {
			continue
		}
		for node := range ast.Preorder(fn.Body) {
			switch expression := node.(type) {
			case *ast.IndexExpr:
				if value, ok := expression.X.(*ast.Ident); ok && fnTaint[value.Name] {
					t.Errorf("%s (%s) decodes a Rex handshake byte directly; parse the frame in pkg/rex/termstream", positions.Position(expression.Pos()), fn.Name.Name)
				}
			case *ast.SliceExpr:
				if value, ok := expression.X.(*ast.Ident); ok && fnTaint[value.Name] {
					t.Errorf("%s (%s) slices a Rex handshake frame directly; parse the frame in pkg/rex/termstream", positions.Position(expression.Pos()), fn.Name.Name)
				}
			}
		}
	}
}
