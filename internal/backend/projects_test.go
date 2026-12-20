package backend

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProjectName(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "myrepo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "src", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	gc := NewGitCache()
	for _, tc := range []struct {
		cwd  string
		gc   *GitCache
		want string
	}{
		{"", gc, "shell"},
		{home + "/", gc, "~"},
		{filepath.Join(repo, "src", "pkg"), gc, "myrepo"},
		{filepath.Join(repo, "src", "pkg"), nil, "pkg"},
		{"/", gc, "shell"},
		{filepath.Join(root, "plain"), gc, "plain"},
	} {
		if got := ProjectName(tc.cwd, home, tc.gc); got != tc.want {
			t.Errorf("ProjectName(%q, gc=%v) = %q, want %q", tc.cwd, tc.gc != nil, got, tc.want)
		}
	}
	if got := gc.repoName(""); got != "" {
		t.Errorf("repoName(\"\") = %q, want empty", got)
	}
	// The cache answers for a directory it has seen even after the repo goes.
	if err := os.RemoveAll(filepath.Join(repo, ".git")); err != nil {
		t.Fatal(err)
	}
	if got := gc.repoName(filepath.Join(repo, "src", "pkg")); got != "myrepo" {
		t.Errorf("cached repoName = %q, want myrepo", got)
	}
}
