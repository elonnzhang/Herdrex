package backend

import (
	"os"
	"path/filepath"
	"sync"
)

// GitCache remembers which git repository each directory is in.
type GitCache struct {
	mu    sync.RWMutex
	roots map[string]string // dir -> repo basename ("" if none)
}

func NewGitCache() *GitCache {
	return &GitCache{roots: map[string]string{}}
}

func (g *GitCache) repoName(dir string) string {
	if dir == "" {
		return ""
	}
	dir = filepath.Clean(dir)
	g.mu.RLock()
	if name, ok := g.roots[dir]; ok {
		g.mu.RUnlock()
		return name
	}
	g.mu.RUnlock()

	cur := dir
	found := ""
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			found = filepath.Base(cur)
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	g.mu.Lock()
	g.roots[dir] = found
	g.mu.Unlock()
	return found
}

// ProjectName names the project a terminal in cwd belongs to: "~" for home,
// the git repository cwd is in, else the directory's name. A nil gc skips
// the repository lookup, for directories not on this machine.
func ProjectName(cwd, home string, gc *GitCache) string {
	if cwd == "" {
		return "shell"
	}
	cleaned := filepath.Clean(cwd)
	if home != "" && cleaned == filepath.Clean(home) {
		return "~"
	}
	if gc != nil {
		if repo := gc.repoName(cleaned); repo != "" {
			return repo
		}
	}
	base := filepath.Base(cleaned)
	if base == "" || base == "/" || base == "." {
		return "shell"
	}
	return base
}
