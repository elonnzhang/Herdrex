package common

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

const (
	defaultListDirLimit = 2000
	maxListDirReply     = 512 << 10
)

// Files is the filesystem a block's programs see. Common serves list_dir,
// download_begin and upload_begin with it; LocalFiles is this machine's.
type Files interface {
	HomeDir(ctx context.Context) (string, error)
	ListDir(ctx context.Context, dir, prefix string, limit int, includeFiles bool) (ListDirResult, error)
	StatRegular(ctx context.Context, path string) (FileMeta, error)
	ReadRegular(ctx context.Context, path string, w io.Writer) error
	// Store writes an uploaded file where the block's programs can read it
	// and returns its path there. discard, if not nil, removes the file
	// again when the rest of its upload never arrives.
	Store(ctx context.Context, name string, data []byte) (path string, discard func(), err error)
}

// FileSource is implemented by a backend whose blocks do not all run on this
// machine. Without it, every block uses LocalFiles.
type FileSource interface {
	BlockFiles(ctx context.Context, t api.BlockTarget) (Files, error)
}

// UploadLimit is implemented by Files that store less than Common's own
// limit per file.
type UploadLimit interface {
	MaxUploadSize() int64
}

// ListDirResult is what Files.ListDir found in one directory.
type ListDirResult struct {
	Status    string
	Entries   []api.Entry
	Truncated bool
}

// FileMeta describes a regular file opened for download_begin.
type FileMeta struct {
	Size    int64
	ModTime time.Time
	Ino     uint64
	Ctime   int64
}

// LocalFiles is this machine's filesystem. Uploads go to a new private
// directory under os.TempDir.
type LocalFiles struct{}

func (LocalFiles) Store(_ context.Context, name string, data []byte) (string, func(), error) {
	dir, err := os.MkdirTemp("", "herdrex-upload-")
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	return path, func() { os.RemoveAll(dir) }, nil
}

func (LocalFiles) HomeDir(_ context.Context) (string, error) {
	return os.UserHomeDir()
}

func (LocalFiles) ListDir(_ context.Context, dir, prefix string, limit int, includeFiles bool) (ListDirResult, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return ListDirResult{Status: dirErrStatus(err), Entries: []api.Entry{}}, nil
	}
	if !info.IsDir() {
		return ListDirResult{Status: "not_dir", Entries: []api.Entry{}}, nil
	}
	dents, err := os.ReadDir(dir)
	if err != nil {
		return ListDirResult{Status: dirErrStatus(err), Entries: []api.Entry{}}, nil
	}
	lowerPrefix := strings.ToLower(prefix)
	entries := []api.Entry{}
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
		yes := true
		ent := api.Entry{Name: name}
		if isLink {
			ent.Symlink = &yes
		}
		if !isDir {
			ent.File = &yes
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
	f, err := openReadOnlyNonBlock(path)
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
	f, err := openReadOnlyNonBlock(path)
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

func (c *Common) filesFor(ctx context.Context, t api.BlockTarget) (Files, error) {
	if fs, ok := c.Self.(FileSource); ok {
		return fs.BlockFiles(ctx, t)
	}
	return LocalFiles{}, nil
}

// blockDir is the block's working directory, which relative paths start
// from, or "" when the implementation cannot tell.
func (c *Common) blockDir(ctx context.Context, cl *server.Client, t api.BlockTarget) string {
	r, err := c.Self.TerminalPwd(ctx, cl, t)
	if err != nil || r == nil || r.Pwd == nil {
		return ""
	}
	// terminal.pwd reports an OSC 7 file:// URL, which percent-encodes
	// spaces and non-ASCII characters; a caller's path is taken verbatim.
	if strings.HasPrefix(*r.Pwd, "file://") {
		if u, err := url.Parse(*r.Pwd); err == nil && u.Path != "" {
			return resolveTerminalPath(u.Path, "", "")
		}
	}
	return resolveTerminalPath(*r.Pwd, "", "")
}

// checkBlockExists checks that the block exists, in SessionID when given.
func (c *Common) checkBlockExists(ctx context.Context, cl *server.Client, t api.BlockTarget) error {
	_, err := c.resolveBlockSession(ctx, cl, t)
	return err
}

// resolveBlockSession checks that the block exists, in SessionID when it is
// given, and returns the session it is in. An unregistered Common checks
// nothing.
func (c *Common) resolveBlockSession(ctx context.Context, cl *server.Client, t api.BlockTarget) (string, error) {
	if t.BlockID == "" {
		return "", badRequest("block_id is required")
	}
	if c.Self == nil {
		return t.SessionID, nil
	}
	if t.SessionID != "" {
		found, err := c.sessionHasBlock(ctx, cl, t.SessionID, t.BlockID)
		if err != nil {
			return "", err
		}
		if !found {
			return "", rex.NewError(rex.CodeNotFound, "block is not in the session", 404)
		}
		return t.SessionID, nil
	}
	if sid := c.findBlockSession(ctx, cl, t.BlockID); sid != "" {
		return sid, nil
	}
	return "", rex.NewError(rex.CodeNotFound, "block not found", 404)
}

// A blockSessionIndex names the session that held a block at the last
// refresh. Its view may have changed since, for example after a transfer.
type blockSessionIndex interface {
	BlockSessionID(blockID string) string
}

// A backend may check one block against its live layout without building
// the entire session view. The last known session alone is insufficient.
type blockMembership interface {
	SessionHasBlock(ctx context.Context, sessionID, blockID string) (bool, error)
}

func (c *Common) sessionHasBlock(ctx context.Context, cl *server.Client, sid, block string) (bool, error) {
	if check, ok := c.Self.(blockMembership); ok {
		return check.SessionHasBlock(ctx, sid, block)
	}
	v, err := c.Self.SessionView(ctx, cl, &api.SessionViewParams{SessionID: sid})
	return err == nil && hasBlock(v, "", block), err
}

// findBlockSession is the session whose view holds the block, or "".
func (c *Common) findBlockSession(ctx context.Context, cl *server.Client, block string) string {
	var checked string
	if index, ok := c.Self.(blockSessionIndex); ok {
		checked = index.BlockSessionID(block)
	}
	if checked != "" {
		found, err := c.sessionHasBlock(ctx, cl, checked, block)
		if found {
			return checked
		}
		if err != nil {
			checked = "" // Let the scan retry a failed view once.
		}
	}
	ss, err := c.Self.SessionList(ctx, cl)
	if err != nil {
		return ""
	}
	for _, s := range ss.Sessions {
		if s.SessionID == checked {
			continue
		}
		if found, _ := c.sessionHasBlock(ctx, cl, s.SessionID, block); found {
			return s.SessionID
		}
	}
	return ""
}

// checkBlock checks that the caller is attached to the session and that the
// block is in it.
func (c *Common) checkBlock(ctx context.Context, cl *server.Client, t api.BlockTarget) error {
	if t.SessionID == "" || t.BlockID == "" {
		return badRequest("session_id and block_id are required")
	}
	if err := c.checkBlockExists(ctx, cl, t); err != nil {
		return err
	}
	if !cl.Attached(t.SessionID) {
		return rex.NewError(rex.CodeConflict, "connection is not attached to this session", 409)
	}
	return nil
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

func (c *Common) TerminalListDir(ctx context.Context, cl *server.Client, t api.BlockTarget, p *api.TerminalListDirParams) (*api.TerminalListDirResult, error) {
	if err := c.checkBlockExists(ctx, cl, t); err != nil {
		return nil, err
	}
	fs, err := c.filesFor(ctx, t)
	if err != nil {
		return nil, err
	}
	home, _ := fs.HomeDir(ctx)
	raw, prefix := "", ""
	if p.Path != nil {
		raw = *p.Path
	}
	if p.Prefix != nil {
		prefix = *p.Prefix
	}
	dir := resolveTerminalPath(raw, c.blockDir(ctx, cl, t), home)
	limit := defaultListDirLimit
	if p.Limit != nil && *p.Limit > 0 {
		limit = int(*p.Limit)
	}
	res, err := fs.ListDir(ctx, dir, prefix, limit, p.Files != nil && *p.Files)
	if err != nil {
		return nil, err
	}
	if res.Entries == nil {
		res.Entries = []api.Entry{}
	}
	return &api.TerminalListDirResult{Path: dir, Home: home, Status: res.Status, Entries: res.Entries, Truncated: res.Truncated}, nil
}

func (c *Common) TerminalDownloadBegin(ctx context.Context, cl *server.Client, t api.BlockTarget, p *api.TerminalDownloadBeginParams) (*api.TerminalDownloadBeginResult, error) {
	if err := c.checkBlock(ctx, cl, t); err != nil {
		return nil, err
	}
	fs, err := c.filesFor(ctx, t)
	if err != nil {
		return nil, err
	}
	rawUUID, ok := strings.CutPrefix(p.Ref, "download:")
	if !ok {
		return nil, badRequest("ref must start with download:")
	}
	if u, err := uuid.Parse(rawUUID); err != nil || u.String() != rawUUID {
		return nil, badRequest("ref must hold a lower-case canonical UUID")
	}
	if p.Path == "" {
		return nil, badRequest("path is required")
	}
	home, _ := fs.HomeDir(ctx)
	path := resolveTerminalPath(p.Path, c.blockDir(ctx, cl, t), home)
	meta, err := fs.StatRegular(ctx, path)
	if err != nil {
		return nil, err
	}
	res := &api.TerminalDownloadBeginResult{
		Path: path, Name: filepath.Base(path), Size: meta.Size,
		ModifiedAt: meta.ModTime.UTC().Format(time.RFC3339Nano),
	}
	// A file changed within the last second may change again in the same
	// mtime tick, so it gets no version to compare.
	if !meta.ModTime.IsZero() && time.Since(meta.ModTime) >= time.Second {
		version := fmt.Sprintf(`"%x-%x"`, meta.Size, meta.ModTime.UnixNano())
		if meta.Ino != 0 || meta.Ctime != 0 {
			version = fmt.Sprintf(`"%x-%x-%x-%x"`, meta.Size, meta.ModTime.UnixNano(), meta.Ino, meta.Ctime)
		}
		res.Version = &version
		if p.IfNoneMatch != nil && *p.IfNoneMatch == version {
			res.NotModified = &ok
			return res, nil
		}
	}
	ticket, ttl, err := c.Srv.DownloadTicketSession(cl, t.SessionID, rex.DataBytesProtocol, func(sctx context.Context, st *server.DataStream) {
		if err := fs.ReadRegular(sctx, path, &dataStreamWriter{ctx: sctx, st: st}); err != nil {
			st.Close(rex.CloseProviderFailed, "could not read the file")
			return
		}
		st.Close(rex.CloseNormal, "")
	})
	if err != nil {
		return nil, err
	}
	expires := int64(ttl)
	res.Ticket, res.ExpiresInMs = &ticket, &expires
	return res, nil
}

type dataStreamWriter struct {
	ctx context.Context
	st  *server.DataStream
}

func (w *dataStreamWriter) Write(p []byte) (int, error) {
	if err := w.st.Send(w.ctx, p); err != nil {
		return 0, err
	}
	return len(p), nil
}
