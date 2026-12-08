package bridge

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The bridge takes hubMu before mu, never the other way round: a function
// that holds mu while it takes hubMu can deadlock against join and leave,
// which hold hubMu while they take a hub's mu or the bridge's. The check
// walks each function's statements in order and fails on a hubMu.Lock()
// reached while a mu.Lock() is still held, counting a deferred Unlock as
// held to the end.
func TestLockOrder(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			var body *ast.BlockStmt
			switch fn := n.(type) {
			case *ast.FuncDecl:
				body = fn.Body
			case *ast.FuncLit:
				body = fn.Body
			}
			if body != nil {
				for _, pos := range hubAfterMu(body) {
					t.Errorf("%s: hubMu taken while mu is held; take hubMu first", fset.Position(pos))
				}
			}
			return true
		})
	}
}

// lockCall reports whether call is X.<field>.<method>() and returns field
// and method, such as "mu" and "Lock".
func lockCall(n ast.Node) (field, method string, ok bool) {
	call, isCall := n.(*ast.CallExpr)
	if !isCall {
		return "", "", false
	}
	sel, isSel := call.Fun.(*ast.SelectorExpr)
	if !isSel {
		return "", "", false
	}
	inner, isInner := sel.X.(*ast.SelectorExpr)
	if !isInner {
		return "", "", false
	}
	return inner.Sel.Name, sel.Sel.Name, true
}

// hubAfterMu walks body's statements in source order, not descending into
// function literals, and returns where hubMu is locked while mu is held.
func hubAfterMu(body *ast.BlockStmt) []token.Pos {
	var bad []token.Pos
	held := 0
	var walk func(n ast.Node, deferred bool)
	walk = func(n ast.Node, deferred bool) {
		ast.Inspect(n, func(c ast.Node) bool {
			switch x := c.(type) {
			case *ast.FuncLit:
				return false // checked on its own
			case *ast.DeferStmt:
				walk(x.Call, true)
				return false
			}
			field, method, ok := lockCall(c)
			if !ok {
				return true
			}
			switch {
			case field == "mu" && method == "Lock" && !deferred:
				held++
			case field == "mu" && method == "Unlock" && !deferred && held > 0:
				held--
			case field == "hubMu" && method == "Lock" && held > 0:
				bad = append(bad, c.Pos())
			}
			return true
		})
	}
	walk(body, false)
	return bad
}

// The check itself: it must flag mu then hubMu, and pass the reverse order
// and an unlock in between.
func TestLockOrderCheck(t *testing.T) {
	for src, want := range map[string]int{
		"b.mu.Lock(); b.hubMu.Lock()":                                1,
		"b.mu.Lock(); defer b.mu.Unlock(); b.hubMu.Lock()":           1,
		"b.hubMu.Lock(); b.mu.Lock()":                                0,
		"b.mu.Lock(); b.mu.Unlock(); b.hubMu.Lock()":                 0,
		"b.mu.Lock(); go func() { b.hubMu.Lock() }(); b.mu.Unlock()": 0,
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x\nfunc f() {"+src+"}", 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(hubAfterMu(f.Decls[0].(*ast.FuncDecl).Body)); got != want {
			t.Errorf("%q: %d findings, want %d", src, got, want)
		}
	}
}
