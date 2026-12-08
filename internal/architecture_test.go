package internal_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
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
	}{
		{"pkg/rex", []string{"pkg/herdr", "internal", "cmd"}},
		{"pkg/herdr", []string{"pkg/rex", "internal", "cmd"}},
		{"pkg/util", []string{"pkg/rex", "pkg/herdr", "internal", "cmd"}},
		{"internal", []string{"cmd"}},
	} {
		t.Run(boundary.source, func(t *testing.T) {
			err := filepath.WalkDir(filepath.Join("..", boundary.source), func(path string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() || filepath.Ext(path) != ".go" {
					return err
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
	const path = "../pkg/rex/server/data.go"
	positions := token.NewFileSet()
	file, err := parser.ParseFile(positions, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, declaration := range file.Decls {
		handler, ok := declaration.(*ast.FuncDecl)
		if !ok || handler.Name.Name != "serveData" {
			continue
		}
		var frame *ast.Object
		for node := range ast.Preorder(handler.Body) {
			switch expression := node.(type) {
			case *ast.AssignStmt:
				if len(expression.Lhs) == 3 && len(expression.Rhs) == 1 {
					call, ok := expression.Rhs[0].(*ast.CallExpr)
					if !ok {
						continue
					}
					method, ok := call.Fun.(*ast.SelectorExpr)
					message, named := expression.Lhs[1].(*ast.Ident)
					if ok && named && method.Sel.Name == "Read" {
						frame = message.Obj
					}
				}
			case *ast.IndexExpr:
				if value, ok := expression.X.(*ast.Ident); ok && frame != nil && value.Obj == frame {
					t.Errorf("%s decodes a Rex handshake byte directly; parse the frame in pkg/rex/termstream", positions.Position(expression.Pos()))
				}
			case *ast.SliceExpr:
				if value, ok := expression.X.(*ast.Ident); ok && frame != nil && value.Obj == frame {
					t.Errorf("%s slices a Rex handshake frame directly; parse the frame in pkg/rex/termstream", positions.Position(expression.Pos()))
				}
			}
		}
		if frame == nil {
			t.Fatal("cannot identify the WebSocket handshake frame in serveData")
		}
		return
	}
	t.Fatal("cannot identify the Rex data handler")
}
