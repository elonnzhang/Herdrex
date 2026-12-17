package herdr

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

// block_creator.list names every block event and method the backend serves,
// and no other, so a new emitBlockEvent or block method cannot drift from
// terminal_creator.json.
func TestCreatorEvents(t *testing.T) {
	_, conn := newRecordHerdr(t, nil).connect(t)
	var r struct {
		Creators []struct {
			API struct {
				Events  map[string]any `json:"events"`
				Methods map[string]any `json:"methods"`
			} `json:"api"`
		} `json:"creators"`
	}
	if err := conn.Call(t.Context(), "block_creator.list", nil, &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Creators) != 1 {
		t.Fatalf("%d creators, want 1", len(r.Creators))
	}
	listed := slices.Sorted(maps.Keys(r.Creators[0].API.Events))
	if got, want := listed, sentEvents(t); !slices.Equal(got, want) {
		t.Errorf("block_creator.list events %v, the bridge sends %v", got, want)
	}
	listedMethods := slices.Sorted(maps.Keys(r.Creators[0].API.Methods))
	var wantMethods []string
	for _, m := range backend.Methods {
		if m.BlockMethod {
			wantMethods = append(wantMethods, strings.TrimPrefix(m.Rex, rex.TerminalCreator+"."))
		}
	}
	slices.Sort(wantMethods)
	if !slices.Equal(listedMethods, wantMethods) {
		t.Errorf("block_creator.list methods %v, block methods %v", listedMethods, wantMethods)
	}
}

// commonEvents are the block events Common sends for a backend.
var commonEvents = []string{"clipboard_written", "size_changed"}

// sentEvents returns the event names the package's code passes to
// emitBlockEvent, and those Common sends.
func sentEvents(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, n := range commonEvents {
		names[n] = true
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			id, ok := call.Fun.(*ast.Ident)
			if !ok || id.Name != "emitBlockEvent" || len(call.Args) != 5 {
				return true
			}
			lit, ok := call.Args[3].(*ast.BasicLit)
			if !ok {
				t.Errorf("%s: blockEvent with a name that is not a literal", fset.Position(call.Pos()))
				return true
			}
			s, _ := strconv.Unquote(lit.Value)
			names[s] = true
			return true
		})
	}
	return slices.Sorted(maps.Keys(names))
}
