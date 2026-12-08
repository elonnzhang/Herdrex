package main

import (
	"strings"
	"testing"
)

// install adds the block once, a second install replaces it in place, and
// uninstall takes it out and leaves the rest of init.lua as it was.
func TestWithBlock(t *testing.T) {
	user := "-- mine\nrex.bind(\"cmd+k\", \"pane.close\")\n"
	b1 := pluginBlock("/c/plugins/herdrex/init.lua", "/bin/herdrex", "")
	b2 := pluginBlock("/c/plugins/herdrex/init.lua", "/opt/herdrex", "alt+cmd+h")

	once, err := withBlock(user, b1)
	if err != nil || once != user+"\n"+b1 {
		t.Fatalf("install: %q %v", once, err)
	}
	after := once + "require(\"annotate\").setup()\n"
	twice, err := withBlock(after, b2)
	if err != nil || strings.Count(twice, pluginBegin) != 1 || !strings.Contains(twice, `"/opt/herdrex"`) ||
		!strings.Contains(twice, `key = "alt+cmd+h"`) || !strings.HasSuffix(twice, "require(\"annotate\").setup()\n") {
		t.Fatalf("reinstall: %q %v", twice, err)
	}
	gone, err := withBlock(twice, "")
	if err != nil || gone != user+"\nrequire(\"annotate\").setup()\n" {
		t.Fatalf("uninstall: %q %v", gone, err)
	}
	if got, _ := withBlock(user, ""); got != user {
		t.Fatalf("uninstall without a block changed init.lua: %q", got)
	}
	if got, _ := withBlock("", b1); got != b1 {
		t.Fatalf("install into an empty file: %q", got)
	}
	if got, _ := withBlock("x = 1", b1); got != "x = 1\n\n"+b1 {
		t.Fatalf("install after a line without newline: %q", got)
	}
	if _, err := withBlock(user+pluginBegin+"\nhalf\n", b1); err == nil {
		t.Fatal("a block without its end was replaced")
	}
}

// Paths with quotes, backslashes and control characters stay one Lua string.
func TestLuaString(t *testing.T) {
	for in, want := range map[string]string{
		`/Users/a b/herdrex`: `"/Users/a b/herdrex"`,
		`a"b\c`:              `"a\"b\\c"`,
		"a\nb\tc":            `"a\nb\009c"`,
	} {
		if got := luaString(in); got != want {
			t.Errorf("luaString(%q) = %s, want %s", in, got, want)
		}
	}
}
