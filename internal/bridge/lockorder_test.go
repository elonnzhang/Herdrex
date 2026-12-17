package bridge

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The bridge takes hubMu before mu, never the other way round: a function
// that holds mu while it takes hubMu can deadlock against join and leave,
// which hold hubMu while they take a hub's mu or the bridge's. The check
// walks each function's statements with branch-aware control flow, keying
// locks on the receiver expression (so a hub's h.mu does not alias b.mu),
// and fails on a <recv>.hubMu.Lock() reached while <recv>.mu is held.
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

// exprKey renders a selector chain such as b or h.b as a canonical key.
func exprKey(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		if base := exprKey(x.X); base != "" {
			return base + "." + x.Sel.Name
		}
	case *ast.ParenExpr:
		return exprKey(x.X)
	}
	return ""
}

// lockCall reports whether call is <recv>.<field>.<method>() and returns
// recv, field and method, such as "b", "mu", "Lock".
func lockCall(n ast.Node) (recv, field, method string, ok bool) {
	call, isCall := n.(*ast.CallExpr)
	if !isCall {
		return "", "", "", false
	}
	sel, isSel := call.Fun.(*ast.SelectorExpr)
	if !isSel {
		return "", "", "", false
	}
	inner, isInner := sel.X.(*ast.SelectorExpr)
	if !isInner {
		return "", "", "", false
	}
	r := exprKey(inner.X)
	if r == "" {
		return "", "", "", false
	}
	return r, inner.Sel.Name, sel.Sel.Name, true
}

// hubAfterMu walks body's control flow (without descending into function
// literals) and returns every <recv>.hubMu.Lock() reachable while <recv>.mu
// may be held.
func hubAfterMu(body *ast.BlockStmt) []token.Pos {
	var bad []token.Pos
	type state = map[string]bool

	clone := func(s state) state {
		c := make(state, len(s))
		maps.Copy(c, s)
		return c
	}
	merge := func(a, b state) state {
		out := clone(a)
		for k, v := range b {
			if v {
				out[k] = true
			}
		}
		return out
	}

	var scanExpr func(n ast.Node, held state, deferred bool)
	scanExpr = func(n ast.Node, held state, deferred bool) {
		if n == nil {
			return
		}
		ast.Inspect(n, func(c ast.Node) bool {
			if c == nil {
				return false
			}
			if _, isLit := c.(*ast.FuncLit); isLit {
				return false
			}
			recv, field, method, ok := lockCall(c)
			if !ok {
				return true
			}
			switch {
			case field == "mu" && method == "Lock" && !deferred:
				held[recv] = true
			case field == "mu" && method == "Unlock" && !deferred:
				delete(held, recv)
			case field == "hubMu" && method == "Lock" && held[recv]:
				bad = append(bad, c.Pos())
			}
			return true
		})
	}

	var walkStmt func(s ast.Stmt, held state) (state, bool)
	var walkStmts func(stmts []ast.Stmt, held state) (state, bool)

	walkStmts = func(stmts []ast.Stmt, held state) (state, bool) {
		cur := held
		for _, st := range stmts {
			var term bool
			cur, term = walkStmt(st, cur)
			if term {
				return cur, true
			}
		}
		return cur, false
	}

	walkStmt = func(st ast.Stmt, held state) (state, bool) {
		if st == nil {
			return held, false
		}
		switch x := st.(type) {
		case *ast.BlockStmt:
			return walkStmts(x.List, held)
		case *ast.DeferStmt:
			scanExpr(x.Call, held, true)
			return held, false
		case *ast.ReturnStmt:
			for _, r := range x.Results {
				scanExpr(r, held, false)
			}
			return held, true
		case *ast.BranchStmt:
			return held, true
		case *ast.IfStmt:
			if x.Init != nil {
				held, _ = walkStmt(x.Init, held)
			}
			scanExpr(x.Cond, held, false)
			thenState, thenTerm := walkStmt(x.Body, clone(held))
			var elseState state
			var elseTerm bool
			if x.Else != nil {
				elseState, elseTerm = walkStmt(x.Else, clone(held))
			} else {
				elseState, elseTerm = clone(held), false
			}
			switch {
			case thenTerm && elseTerm:
				return held, true
			case thenTerm:
				return elseState, false
			case elseTerm:
				return thenState, false
			default:
				return merge(thenState, elseState), false
			}
		case *ast.SwitchStmt:
			if x.Init != nil {
				held, _ = walkStmt(x.Init, held)
			}
			scanExpr(x.Tag, held, false)
			return walkCases(x.Body.List, held, walkStmts, clone, merge)
		case *ast.TypeSwitchStmt:
			if x.Init != nil {
				held, _ = walkStmt(x.Init, held)
			}
			if x.Assign != nil {
				held, _ = walkStmt(x.Assign, held)
			}
			return walkCases(x.Body.List, held, walkStmts, clone, merge)
		case *ast.SelectStmt:
			return walkCases(x.Body.List, held, walkStmts, clone, merge)
		case *ast.ForStmt:
			if x.Init != nil {
				held, _ = walkStmt(x.Init, held)
			}
			scanExpr(x.Cond, held, false)
			bodyState, bodyTerm := walkStmt(x.Body, clone(held))
			if x.Post != nil && !bodyTerm {
				bodyState, _ = walkStmt(x.Post, bodyState)
			}
			if !bodyTerm {
				return merge(held, bodyState), false
			}
			return held, false
		case *ast.RangeStmt:
			scanExpr(x.X, held, false)
			bodyState, bodyTerm := walkStmt(x.Body, clone(held))
			if !bodyTerm {
				return merge(held, bodyState), false
			}
			return held, false
		case *ast.LabeledStmt:
			return walkStmt(x.Stmt, held)
		default:
			scanExpr(x, held, false)
			return held, false
		}
	}

	walkStmt(body, state{})
	return bad
}

func walkCases(
	list []ast.Stmt,
	held map[string]bool,
	walkStmts func([]ast.Stmt, map[string]bool) (map[string]bool, bool),
	clone func(map[string]bool) map[string]bool,
	merge func(map[string]bool, map[string]bool) map[string]bool,
) (map[string]bool, bool) {
	hasDefault := false
	var out map[string]bool
	allTerm := true
	for _, st := range list {
		var body []ast.Stmt
		switch c := st.(type) {
		case *ast.CaseClause:
			if c.List == nil {
				hasDefault = true
			}
			body = c.Body
		case *ast.CommClause:
			if c.Comm == nil {
				hasDefault = true
			}
			body = c.Body
		}
		cs, term := walkStmts(body, clone(held))
		if !term {
			allTerm = false
			if out == nil {
				out = cs
			} else {
				out = merge(out, cs)
			}
		}
	}
	if !hasDefault {
		allTerm = false
		if out == nil {
			out = clone(held)
		} else {
			out = merge(out, held)
		}
	}
	if allTerm {
		return held, true
	}
	return out, false
}

// The check itself: it must flag mu then hubMu (including across branches),
// pass the reverse order, an unlock in between, and distinct receivers.
func TestLockOrderCheck(t *testing.T) {
	for src, want := range map[string]int{
		"b.mu.Lock(); b.hubMu.Lock()":                                                   1,
		"b.mu.Lock(); defer b.mu.Unlock(); b.hubMu.Lock()":                              1,
		"b.hubMu.Lock(); b.mu.Lock()":                                                   0,
		"b.mu.Lock(); b.mu.Unlock(); b.hubMu.Lock()":                                    0,
		"b.mu.Lock(); go func() { b.hubMu.Lock() }(); b.mu.Unlock()":                    0,
		"h.mu.Lock(); b.hubMu.Lock(); h.mu.Unlock()":                                    0,
		"h.b.mu.Lock(); h.b.hubMu.Lock(); h.b.mu.Unlock()":                              1,
		"b.mu.Lock(); if cond { b.mu.Unlock(); return }; b.hubMu.Lock()":                1,
		"b.mu.Lock(); if cond { b.mu.Unlock(); return }; b.mu.Unlock(); b.hubMu.Lock()": 0,
		"b.mu.Lock(); if cond { b.mu.Unlock() } else { b.mu.Unlock() }; b.hubMu.Lock()": 0,
		"b.mu.Lock(); if cond { b.mu.Unlock() }; b.hubMu.Lock()":                        1,
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x\nfunc f(cond bool) {"+src+"}", 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(hubAfterMu(f.Decls[0].(*ast.FuncDecl).Body)); got != want {
			t.Errorf("%q: %d findings, want %d", src, got, want)
		}
	}
}
