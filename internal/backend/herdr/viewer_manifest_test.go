package herdr

import (
	"os"
	"strings"
	"testing"
)

// itemsFiles lists the items manifests left in dir.
func itemsFiles(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".sock.items") {
			out = append(out, e.Name())
		}
	}
	return out
}

// When Herdr cannot finish starting the viewer after the items manifest was
// written beside its socket, no manifest is left behind.
func TestFailedOpenItemsOnHerdrLeavesNoItemsFile(t *testing.T) {
	for _, method := range []string{"layout.apply", "pane.report_metadata"} {
		t.Run(method, func(t *testing.T) {
			r := newViewerRig(t, false)
			r.f.edit(func(s *fakeState) {
				s.failMethod = func(m string, _ map[string]any) string {
					if m == method {
						return "failed"
					}
					return ""
				}
			})
			if _, err := r.openItems(t); err == nil {
				t.Fatalf("session.open_items succeeded with %s failing", method)
			}
			if got := itemsFiles(t, r.b.ViewerDir); len(got) != 0 {
				t.Errorf("items manifests left after %s failure: %v", method, got)
			}
		})
	}
}
