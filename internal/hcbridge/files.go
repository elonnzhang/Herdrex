package hcbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

const (
	defaultListDirLimit    = 2000
	maxListDirReply        = 512 << 10
	maxRemoteDownloadBytes = 8 << 20 // hc machine.exec 8 MiB stdout cap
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
	Recent  bool
}

type fileBackend interface {
	HomeDir(ctx context.Context) (string, error)
	ListDir(ctx context.Context, dir, prefix string, limit int, includeFiles bool) (ListDirResult, error)
	StatRegular(ctx context.Context, path string) (FileMeta, error)
	ReadRegular(ctx context.Context, path string, w io.Writer) error
}

func (b *Bridge) fileBackendFor(machine string) fileBackend {
	if machine == "" {
		return localFiles{}
	}
	return remoteFiles{hc: b.HC, machine: machine}
}

type localFiles struct{}

func (localFiles) HomeDir(_ context.Context) (string, error) {
	return os.UserHomeDir()
}

func (localFiles) ListDir(_ context.Context, dir, prefix string, limit int, includeFiles bool) (ListDirResult, error) {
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

func (localFiles) StatRegular(_ context.Context, path string) (FileMeta, error) {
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

func (localFiles) ReadRegular(_ context.Context, path string, w io.Writer) error {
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

type remoteFiles struct {
	hc      *hc.Client
	machine string
}

const (
	remoteHomeMark      = "herdrex-home:"
	remoteHomeScript    = `printf "\n` + remoteHomeMark + `%s\n" "$HOME"`
	remoteDirStatusMark = "herdrex-dir-status:"
	remoteDirBeginMark  = "herdrex-dir-begin:\x00"
	remoteStatErrMark   = "herdrex-stat-err:"
	remoteStatOKMark    = "herdrex-stat-ok:"
	remoteReadScript    = `[ -f "$1" ] && [ -r "$1" ] || exit 1; cat -- "$1"`
)

const remoteListDirScript = `d=$1; inc=$2
status="ok"
if [ -L "$d" ] && [ ! -e "$d" ]; then
  status="missing"
elif [ ! -e "$d" ]; then
  status="missing"
  anc="$d"
  while :; do
    while [ "${anc%/}" != "$anc" ] && [ "$anc" != "/" ]; do
      anc="${anc%/}"
    done
    if [ -e "$anc" ]; then
      if [ ! -d "$anc" ]; then
        status="not_dir"
      elif [ ! -x "$anc" ]; then
        status="denied"
      fi
      break
    fi
    case "$anc" in
      ""|"/"|".") break ;;
      */*)
        anc="${anc%/*}"
        [ -n "$anc" ] || anc="/"
        ;;
      *) break ;;
    esac
  done
elif [ ! -d "$d" ]; then
  status="not_dir"
elif [ ! -r "$d" ] || [ ! -x "$d" ]; then
  status="denied"
else
  cd_target="$d"
  case "$cd_target" in
    -*) cd_target="./$cd_target" ;;
  esac
  if ! CDPATH= cd -- "$cd_target" >/dev/null 2>&1; then
    status="denied"
  fi
fi
printf "\n` + remoteDirStatusMark + `%s\n" "$status"
if [ "$status" != "ok" ]; then
  exit 0
fi
printf "herdrex-dir-begin:\0"
for p in .[!.]* ..?* *; do
  [ -e "$p" ] || [ -L "$p" ] || continue
  link=""
  if [ -L "$p" ]; then
    [ -e "$p" ] || continue
    link="l"
  fi
  if [ -d "$p" ]; then
    printf "d%s\t%s\0" "$link" "$p"
  elif [ "$inc" = "1" ]; then
    printf "f%s\t%s\0" "$link" "$p"
  fi
done`

const remoteStatScript = `p=$1
if [ -L "$p" ] && [ ! -e "$p" ]; then
  printf "\n` + remoteStatErrMark + `not_found\n"
  exit 0
fi
if [ ! -e "$p" ]; then
  err="not_found"
  anc="$p"
  while :; do
    while [ "${anc%/}" != "$anc" ] && [ "$anc" != "/" ]; do
      anc="${anc%/}"
    done
    if [ -e "$anc" ]; then
      if [ -d "$anc" ] && [ ! -x "$anc" ]; then
        err="refused"
      fi
      break
    fi
    case "$anc" in
      ""|"/"|".") break ;;
      */*)
        anc="${anc%/*}"
        [ -n "$anc" ] || anc="/"
        ;;
      *) break ;;
    esac
  done
  printf "\n` + remoteStatErrMark + `%s\n" "$err"
  exit 0
fi
if [ ! -f "$p" ]; then printf "\n` + remoteStatErrMark + `not_regular\n"; exit 0; fi
if [ ! -r "$p" ]; then printf "\n` + remoteStatErrMark + `refused\n"; exit 0; fi
now=$(date +%s 2>/dev/null)
info=$(stat -L -c "%s:%Y:%Z:%i" -- "$p" 2>/dev/null || stat -L -f "%z:%m:%c:%i" -- "$p" 2>/dev/null)
if [ -n "$info" ]; then
  printf "\n` + remoteStatOKMark + `%s:%s\n" "$info" "$now"
else
  sz=$(wc -c < "$p" 2>/dev/null | tr -d " \t")
  printf "\n` + remoteStatOKMark + `%s::::%s\n" "$sz" "$now"
fi`

func (r remoteFiles) exec(ctx context.Context, script string, args ...string) (hc.ExecResult, error) {
	argv := make([]string, 0, 4+len(args))
	argv = append(argv, "sh", "-c", script, "sh")
	argv = append(argv, args...)
	return r.hc.Exec(ctx, hc.ExecParams{
		On:   r.machine,
		Argv: argv,
	})
}

func (r remoteFiles) HomeDir(ctx context.Context) (string, error) {
	res, err := r.exec(ctx, remoteHomeScript)
	if err != nil {
		return "", err
	}
	if res.TimedOut || res.Code == nil || *res.Code != 0 {
		return "", fmt.Errorf("remote home on %s failed", r.machine)
	}
	for line := range strings.Lines(string(res.Stdout)) {
		if home, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), remoteHomeMark); ok {
			return home, nil
		}
	}
	return "", fmt.Errorf("remote home directory not reported on %s", r.machine)
}

func (r remoteFiles) ListDir(ctx context.Context, dir, prefix string, limit int, includeFiles bool) (ListDirResult, error) {
	inc := "0"
	if includeFiles {
		inc = "1"
	}
	res, err := r.exec(ctx, remoteListDirScript, dir, inc)
	if err != nil {
		return ListDirResult{}, err
	}
	if res.TimedOut {
		return ListDirResult{}, rex.NewError(rex.CodeTimeout, "remote list_dir timed out on "+r.machine, 504)
	}
	if res.Code == nil || *res.Code != 0 {
		return ListDirResult{}, rex.NewError(rex.CodeConflict, fmt.Sprintf("remote list_dir on %s failed: %s", r.machine, strings.TrimSpace(string(res.Stderr))), 400)
	}
	header, body, hasBegin := bytes.Cut(res.Stdout, []byte(remoteDirBeginMark))
	status := "denied"
	for line := range strings.Lines(string(header)) {
		line = strings.TrimRight(line, "\r\n")
		if st, ok := strings.CutPrefix(line, remoteDirStatusMark); ok {
			status = st
		}
	}
	if status != "ok" {
		return ListDirResult{Status: status, Entries: []DirEntry{}}, nil
	}
	if !hasBegin {
		return ListDirResult{Status: "denied", Entries: []DirEntry{}}, nil
	}
	recs := bytes.Split(body, []byte{0})
	if res.Truncated && len(recs) > 0 && !bytes.HasSuffix(body, []byte{0}) {
		recs = recs[:len(recs)-1]
	}
	var raw []DirEntry
	lowerPrefix := strings.ToLower(prefix)
	for _, rec := range recs {
		if len(rec) == 0 {
			continue
		}
		flagsBytes, nameBytes, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok || len(nameBytes) == 0 {
			continue
		}
		flags := string(flagsBytes)
		if flags != "d" && flags != "dl" && flags != "f" && flags != "fl" {
			continue
		}
		name := string(nameBytes)
		if lowerPrefix != "" && !strings.HasPrefix(strings.ToLower(name), lowerPrefix) {
			continue
		}
		raw = append(raw, DirEntry{
			Name:    name,
			Symlink: strings.Contains(flags, "l"),
			File:    strings.HasPrefix(flags, "f"),
		})
	}
	sort.Slice(raw, func(i, j int) bool { return raw[i].Name < raw[j].Name })
	entries := []DirEntry{}
	truncated := res.Truncated
	approxBytes := 0
	for _, ent := range raw {
		if len(entries) >= limit || approxBytes+len(ent.Name)+48 > maxListDirReply {
			truncated = true
			break
		}
		entries = append(entries, ent)
		approxBytes += len(ent.Name) + 48
	}
	return ListDirResult{Status: "ok", Entries: entries, Truncated: truncated}, nil
}

func (r remoteFiles) StatRegular(ctx context.Context, path string) (FileMeta, error) {
	res, err := r.exec(ctx, remoteStatScript, path)
	if err != nil {
		return FileMeta{}, hcError(err)
	}
	if res.TimedOut {
		return FileMeta{}, rex.NewError(rex.CodeTimeout, "remote stat timed out on "+r.machine, 504)
	}
	if res.Code == nil || *res.Code != 0 {
		return FileMeta{}, rex.NewError(rex.CodeConflict, fmt.Sprintf("could not stat %s on %s: %s", path, r.machine, strings.TrimSpace(string(res.Stderr))), 400)
	}
	for line := range strings.Lines(string(res.Stdout)) {
		line = strings.TrimRight(line, "\r\n")
		if code, ok := strings.CutPrefix(line, remoteStatErrMark); ok {
			switch code {
			case "not_found":
				return FileMeta{}, rex.NewError(rex.CodeNotFound, "file not found: "+path, 404)
			case "not_regular":
				return FileMeta{}, rex.NewError(rex.CodeBadRequest, "only regular files can be downloaded", 400)
			case "refused":
				return FileMeta{}, rex.NewError(rex.CodeRefused, "permission denied: "+path, 403)
			}
		}
		if rest, ok := strings.CutPrefix(line, remoteStatOKMark); ok {
			parts := strings.Split(rest, ":")
			if len(parts) < 2 {
				break
			}
			sz, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
			if err != nil {
				break
			}
			if sz > maxRemoteDownloadBytes {
				return FileMeta{}, rex.NewError(rex.CodeTooLarge, fmt.Sprintf("remote file %d bytes exceeds hc 8 MiB machine.exec limit", sz), 413)
			}
			var mod time.Time
			var recent bool
			mtStr := strings.TrimSpace(parts[1])
			if mtStr != "" {
				if sec, err := strconv.ParseInt(mtStr, 10, 64); err == nil {
					nowSec := time.Now().Unix()
					if len(parts) >= 5 {
						if n, err := strconv.ParseInt(strings.TrimSpace(parts[4]), 10, 64); err == nil {
							nowSec = n
						}
					}
					if nowSec-sec < 2 {
						mod = time.Now().UTC()
						recent = true
					} else {
						mod = time.Unix(sec, 0).UTC()
					}
				}
			}
			var ctime int64
			var ino uint64
			if len(parts) >= 4 {
				if ct, err := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64); err == nil {
					ctime = ct
				}
				if iv, err := strconv.ParseUint(strings.TrimSpace(parts[3]), 10, 64); err == nil {
					ino = iv
				}
			}
			return FileMeta{Size: sz, ModTime: mod, Ino: ino, Ctime: ctime, Recent: recent}, nil
		}
	}
	return FileMeta{}, rex.NewError(rex.CodeConflict, "could not stat "+path+" on "+r.machine, 400)
}

func (r remoteFiles) ReadRegular(ctx context.Context, path string, w io.Writer) error {
	res, err := r.exec(ctx, remoteReadScript, path)
	if err != nil {
		return err
	}
	if res.TimedOut {
		return rex.NewError(rex.CodeTimeout, "remote file read timed out on "+r.machine, 504)
	}
	if res.Truncated {
		return rex.NewError(rex.CodeTooLarge, "remote file exceeds hc 8 MiB machine.exec limit", 413)
	}
	if res.Code == nil || *res.Code != 0 {
		return fmt.Errorf("read %s on %s failed: %s", path, r.machine, strings.TrimSpace(string(res.Stderr)))
	}
	if len(res.Stdout) > 0 {
		_, err = w.Write(res.Stdout)
		return err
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

func (b *Bridge) listDir(ctx context.Context, addr string, args P) (any, error) {
	t, err := b.HC.Get(ctx, addr)
	if err != nil {
		return nil, hcError(err)
	}
	m := t.MachineName()
	fb := b.fileBackendFor(m)
	home, _ := fb.HomeDir(ctx)
	baseDir := pwdOf(t)
	if baseDir == "" {
		baseDir = b.defaultCWD(m)
	}
	absPath := resolveTerminalPath(args.str("path"), baseDir, home)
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
		return nil, hcError(err)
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

func (b *Bridge) downloadBegin(ctx context.Context, c *rexsvr.Client, sid, addr string, args P) (any, error) {
	sk, err := b.hcID(sid, "session")
	if err != nil {
		return nil, err
	}
	if c == nil || !c.Attached(sid) {
		return nil, rex.NewError(rex.CodeConflict, "connection is not attached to this session", 409)
	}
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
	w, err := b.current(ctx)
	if err != nil {
		return nil, hcError(err)
	}
	if w == nil || w.ByAddr[addr] == nil {
		if err := b.Refresh(ctx); err != nil {
			return nil, hcError(err)
		}
		w = b.snapshot()
	}
	if w == nil || w.ByAddr[addr] == nil || w.SessOf[addr] != sk {
		return nil, rex.NewError(rex.CodeNotFound, "block is not in the session", 404)
	}
	t, err := b.HC.Get(ctx, addr)
	if err != nil {
		return nil, hcError(err)
	}
	m := t.MachineName()
	fb := b.fileBackendFor(m)
	home, _ := fb.HomeDir(ctx)
	baseDir := pwdOf(t)
	if baseDir == "" {
		baseDir = b.defaultCWD(m)
	}
	absPath := resolveTerminalPath(rawPath, baseDir, home)
	meta, err := fb.StatRegular(ctx, absPath)
	if err != nil {
		return nil, hcError(err)
	}
	if m != "" && meta.Size > maxRemoteDownloadBytes {
		return nil, rex.NewError(rex.CodeTooLarge, fmt.Sprintf("remote file %d bytes exceeds hc 8 MiB machine.exec limit", meta.Size), 413)
	}
	modAt := meta.ModTime.UTC().Format(time.RFC3339Nano)
	version := ""
	if !meta.Recent && !meta.ModTime.IsZero() && time.Since(meta.ModTime) >= time.Second {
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
		dw := &dataStreamWriter{ctx: sctx, st: st}
		if err := fb.ReadRegular(sctx, absPath, dw); err != nil {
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
