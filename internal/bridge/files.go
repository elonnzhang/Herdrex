package bridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

const (
	defaultListDirLimit = 2000
	maxListDirReply     = 512 << 10
)

// DirEntry is one entry returned by terminal.list_dir.
type DirEntry struct {
	Name    string `json:"name"`
	Symlink bool   `json:"symlink,omitempty"`
	File    bool   `json:"file,omitempty"`
}

// ListDirResult is the filesystem result of listing one directory.
type ListDirResult struct {
	Status    string
	Entries   []DirEntry
	Truncated bool
}

// FileMeta describes a regular file opened for terminal.download_begin.
type FileMeta struct {
	Size    int64
	ModTime time.Time
	Ino     uint64
	Ctime   int64
}

// FileBackend provides filesystem access on the machine where Herdr's panes
// run. LocalFiles implements it for local Herdr; sshUploads implements it over
// SSH for herdrex ssh.
type FileBackend interface {
	HomeDir(ctx context.Context) (string, error)
	ListDir(ctx context.Context, dir, prefix string, limit int, includeFiles bool) (ListDirResult, error)
	StatRegular(ctx context.Context, path string) (FileMeta, error)
	ReadRegular(ctx context.Context, path string, w io.Writer) error
}

// LocalFiles implements FileBackend against the local OS filesystem.
type LocalFiles struct{}

func (LocalFiles) HomeDir(_ context.Context) (string, error) {
	return os.UserHomeDir()
}

func (LocalFiles) ListDir(_ context.Context, dir, prefix string, limit int, includeFiles bool) (ListDirResult, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return ListDirResult{Status: dirErrStatus(err), Entries: []DirEntry{}}, nil
	}
	if !info.IsDir() {
		return ListDirResult{Status: "not_dir", Entries: []DirEntry{}}, nil
	}
	dents, err := os.ReadDir(dir)
	if err != nil {
		return ListDirResult{Status: dirErrStatus(err), Entries: []DirEntry{}}, nil
	}
	lowerPrefix := strings.ToLower(prefix)
	entries := []DirEntry{}
	approxBytes := 0
	truncated := false
	for _, de := range dents {
		name := de.Name()
		if lowerPrefix != "" && !strings.HasPrefix(strings.ToLower(name), lowerPrefix) {
			continue
		}
		isLink := de.Type()&os.ModeSymlink != 0
		isDir := de.IsDir()
		if isLink {
			targetInfo, err := os.Stat(filepath.Join(dir, name))
			if err != nil {
				continue // broken symlink: omitted per Rex schema
			}
			isDir = targetInfo.IsDir()
		}
		if !isDir && !includeFiles {
			continue
		}
		if len(entries) >= limit || approxBytes+len(name)+48 > maxListDirReply {
			truncated = true
			break
		}
		ent := DirEntry{Name: name, Symlink: isLink}
		if !isDir && includeFiles {
			ent.File = true
		}
		entries = append(entries, ent)
		approxBytes += len(name) + 48
	}
	return ListDirResult{Status: "ok", Entries: entries, Truncated: truncated}, nil
}

func dirErrStatus(err error) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "missing"
	case errors.Is(err, os.ErrPermission):
		return "denied"
	case errors.Is(err, syscall.ENOTDIR):
		return "not_dir"
	default:
		return "denied"
	}
}

func (LocalFiles) StatRegular(_ context.Context, path string) (FileMeta, error) {
	f, err := os.OpenFile(path, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return FileMeta{}, rex.NewError(rex.CodeNotFound, "file not found: "+path, 404)
		}
		if errors.Is(err, os.ErrPermission) {
			return FileMeta{}, rex.NewError(rex.CodeRefused, "permission denied: "+path, 403)
		}
		return FileMeta{}, rex.NewError(rex.CodeConflict, err.Error(), 400)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return FileMeta{}, rex.NewError(rex.CodeConflict, err.Error(), 400)
	}
	if !info.Mode().IsRegular() {
		return FileMeta{}, rex.NewError(rex.CodeBadRequest, "only regular files can be downloaded", 400)
	}
	ino, ctime := fileStatMeta(info)
	return FileMeta{Size: info.Size(), ModTime: info.ModTime(), Ino: ino, Ctime: ctime}, nil
}

func (LocalFiles) ReadRegular(_ context.Context, path string, w io.Writer) error {
	f, err := os.OpenFile(path, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return rex.NewError(rex.CodeBadRequest, "only regular files can be downloaded", 400)
	}
	_, err = io.Copy(w, f)
	return err
}

func (b *Bridge) fileBackend() (FileBackend, error) {
	if b.Uploads == nil {
		return LocalFiles{}, nil
	}
	if fb, ok := b.Uploads.(FileBackend); ok {
		return fb, nil
	}
	return nil, rex.NewError(rex.CodeNotSupported, "filesystem access is not available for this upload backend", 400)
}

func resolveTerminalPath(raw, baseDir, home string) string {
	p := raw
	if rest, ok := strings.CutPrefix(p, "file://"); ok {
		if idx := strings.IndexByte(rest, '/'); idx >= 0 {
			p = rest[idx:]
		}
	}
	fallbackBase := func() string {
		if baseDir != "" {
			return filepath.Clean(baseDir)
		}
		return "/"
	}
	switch {
	case p == "":
		if baseDir != "" {
			return filepath.Clean(baseDir)
		}
		if home != "" {
			return filepath.Clean(home)
		}
		return "/"
	case p == "~":
		if home != "" {
			return filepath.Clean(home)
		}
		return fallbackBase()
	case strings.HasPrefix(p, "~/"):
		if home != "" {
			return filepath.Clean(filepath.Join(home, p[2:]))
		}
		return filepath.Clean(filepath.Join(fallbackBase(), p[2:]))
	case filepath.IsAbs(p):
		return filepath.Clean(p)
	default:
		base := baseDir
		if base == "" {
			base = home
		}
		if base == "" {
			base = "/"
		}
		return filepath.Clean(filepath.Join(base, p))
	}
}

func (b *Bridge) listDir(ctx context.Context, pane string, args P) (any, error) {
	fb, err := b.fileBackend()
	if err != nil {
		return nil, err
	}
	x, err := b.pane(ctx, pane)
	if err != nil {
		return nil, err
	}
	home, _ := fb.HomeDir(ctx)
	absPath := resolveTerminalPath(args.str("path"), pwdOf(x), home)
	limit, _, err := intArg(args, "limit")
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultListDirLimit
	}
	includeFiles, _ := args["files"].(bool)
	res, err := fb.ListDir(ctx, absPath, args.str("prefix"), limit, includeFiles)
	if err != nil {
		return nil, err
	}
	if res.Entries == nil {
		res.Entries = []DirEntry{}
	}
	return map[string]any{
		"path":      absPath,
		"home":      home,
		"status":    res.Status,
		"entries":   res.Entries,
		"truncated": res.Truncated,
	}, nil
}

func (b *Bridge) downloadBegin(ctx context.Context, c *rexsvr.Client, p P, pane string) (any, error) {
	sid := p.str("session_id")
	ws, err := b.herdrID(sid, "session")
	if err != nil {
		return nil, err
	}
	if !c.Attached(sid) {
		return nil, rex.NewError(rex.CodeConflict, "connection is not attached to this session", 409)
	}
	fb, err := b.fileBackend()
	if err != nil {
		return nil, err
	}
	args := p.obj("args")
	ref := args.str("ref")
	if !strings.HasPrefix(ref, "download:") {
		return nil, rex.NewError(rex.CodeBadRequest, "ref must start with download:", 400)
	}
	rawUUID := strings.TrimPrefix(ref, "download:")
	parsedUUID, err := uuid.Parse(rawUUID)
	if err != nil || parsedUUID.String() != rawUUID {
		return nil, rex.NewError(rex.CodeBadRequest, "ref must hold a lower-case canonical UUID", 400)
	}
	rawPath := args.str("path")
	if rawPath == "" {
		return nil, rex.NewError(rex.CodeBadRequest, "path is required", 400)
	}
	x, err := b.pane(ctx, pane)
	if err != nil {
		return nil, err
	}
	if x.WorkspaceID != ws {
		return nil, rex.NewError(rex.CodeNotFound, "block is not in the session", 404)
	}
	home, _ := fb.HomeDir(ctx)
	absPath := resolveTerminalPath(rawPath, pwdOf(x), home)
	meta, err := fb.StatRegular(ctx, absPath)
	if err != nil {
		return nil, err
	}
	modAt := meta.ModTime.UTC().Format(time.RFC3339Nano)
	version := ""
	if !meta.ModTime.IsZero() && time.Since(meta.ModTime) >= time.Second {
		if meta.Ino != 0 || meta.Ctime != 0 {
			version = fmt.Sprintf(`"%x-%x-%x-%x"`, meta.Size, meta.ModTime.UnixNano(), meta.Ino, meta.Ctime)
		} else {
			version = fmt.Sprintf(`"%x-%x"`, meta.Size, meta.ModTime.UnixNano())
		}
	}
	out := map[string]any{
		"path":        absPath,
		"name":        filepath.Base(absPath),
		"size":        meta.Size,
		"modified_at": modAt,
	}
	if version != "" {
		out["version"] = version
		if inm := args.str("if_none_match"); inm != "" && inm == version {
			out["not_modified"] = true
			return out, nil
		}
	}
	ticket, ttl, err := b.srv.DownloadTicketSession(c, sid, rex.DataBytesProtocol, func(sctx context.Context, st *rexsvr.DataStream) {
		w := &dataStreamWriter{ctx: sctx, st: st}
		if err := fb.ReadRegular(sctx, absPath, w); err != nil {
			st.Close(rex.CloseProviderFailed, "could not read the file")
			return
		}
		st.Close(rex.CloseNormal, "")
	})
	if err != nil {
		return nil, err
	}
	out["ticket"] = ticket
	out["expires_in_ms"] = ttl
	return out, nil
}

type dataStreamWriter struct {
	ctx context.Context
	st  *rexsvr.DataStream
}

func (w *dataStreamWriter) Write(p []byte) (int, error) {
	if err := w.st.Send(w.ctx, p); err != nil {
		return 0, err
	}
	return len(p), nil
}
