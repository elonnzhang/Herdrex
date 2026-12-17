package hc

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

const (
	maxPutSize             = 8 << 20 // hc terminal.put single-file limit (8 MiB)
	maxRemoteDownloadBytes = 8 << 20 // hc machine.exec stdout cap (8 MiB)
	maxListDirReply        = 512 << 10
)

// BlockFiles returns the filesystem a block's programs see: local files (with
// hc terminal.put staging for <= 8 MiB uploads) for local terminals, or
// machine.exec + terminal.put for remote hc machines.
func (b *Backend) BlockFiles(ctx context.Context, t backend.BlockTarget) (backend.Files, error) {
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	machine := ""
	if blk := w.ByAddr[addr]; blk != nil {
		machine = blk.Terminal.MachineName()
	}
	if machine == "" {
		if i := strings.IndexByte(addr, '/'); i > 0 {
			machine = addr[:i]
		}
	}
	if machine == "" {
		var fs backend.Files = backend.LocalFiles{}
		if b.Files != nil {
			fs = b.Files
		}
		return localFiles{Files: fs, hc: b.HC, addr: addr}, nil
	}
	return remoteFiles{hc: b.HC, machine: machine, addr: addr}, nil
}

// localFiles are the files of the machine hc runs on: Files, with uploads
// staged by hc terminal.put when they fit.
type localFiles struct {
	backend.Files
	hc   *hcctl.Client
	addr string
}

func (l localFiles) Store(ctx context.Context, name string, data []byte) (string, func(), error) {
	if len(data) <= maxPutSize {
		path, err := l.hc.Put(ctx, l.addr, name, data)
		if err != nil {
			return "", nil, hcError(err)
		}
		return path, nil, nil
	}
	return l.Files.Store(ctx, name, data)
}

type remoteFiles struct {
	hc      *hcctl.Client
	machine string
	addr    string
}

var _ backend.UploadLimit = remoteFiles{}

func (remoteFiles) MaxUploadSize() int64 { return maxPutSize }

func (r remoteFiles) Store(ctx context.Context, name string, data []byte) (string, func(), error) {
	path, err := r.hc.Put(ctx, r.addr, name, data)
	if err != nil {
		return "", nil, hcError(err)
	}
	return path, nil, nil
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

func (r remoteFiles) exec(ctx context.Context, script string, args ...string) (hcctl.ExecResult, error) {
	argv := make([]string, 0, 4+len(args))
	argv = append(argv, "sh", "-c", script, "sh")
	argv = append(argv, args...)
	return r.hc.Exec(ctx, hcctl.ExecParams{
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

func (r remoteFiles) ListDir(ctx context.Context, dir, prefix string, limit int, includeFiles bool) (backend.ListDirResult, error) {
	inc := "0"
	if includeFiles {
		inc = "1"
	}
	res, err := r.exec(ctx, remoteListDirScript, dir, inc)
	if err != nil {
		return backend.ListDirResult{}, hcError(err)
	}
	if res.TimedOut {
		return backend.ListDirResult{}, rex.NewError(rex.CodeTimeout, "remote list_dir timed out on "+r.machine, 504)
	}
	if res.Code == nil || *res.Code != 0 {
		return backend.ListDirResult{}, rex.NewError(rex.CodeConflict, fmt.Sprintf("remote list_dir on %s failed: %s", r.machine, strings.TrimSpace(string(res.Stderr))), 400)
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
		return backend.ListDirResult{Status: status, Entries: []backend.Entry{}}, nil
	}
	if !hasBegin {
		return backend.ListDirResult{Status: "denied", Entries: []backend.Entry{}}, nil
	}
	recs := bytes.Split(body, []byte{0})
	if res.Truncated && len(recs) > 0 && !bytes.HasSuffix(body, []byte{0}) {
		recs = recs[:len(recs)-1]
	}
	type rawEntry struct {
		name    string
		symlink bool
		file    bool
	}
	var raw []rawEntry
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
		raw = append(raw, rawEntry{
			name:    name,
			symlink: strings.Contains(flags, "l"),
			file:    strings.HasPrefix(flags, "f"),
		})
	}
	sort.Slice(raw, func(i, j int) bool { return raw[i].name < raw[j].name })
	entries := []backend.Entry{}
	truncated := res.Truncated
	approxBytes := 0
	for _, ent := range raw {
		if len(entries) >= limit || approxBytes+len(ent.name)+48 > maxListDirReply {
			truncated = true
			break
		}
		yes := true
		e := backend.Entry{Name: ent.name}
		if ent.symlink {
			e.Symlink = &yes
		}
		if ent.file {
			e.File = &yes
		}
		entries = append(entries, e)
		approxBytes += len(ent.name) + 48
	}
	return backend.ListDirResult{Status: "ok", Entries: entries, Truncated: truncated}, nil
}

func (r remoteFiles) StatRegular(ctx context.Context, path string) (backend.FileMeta, error) {
	res, err := r.exec(ctx, remoteStatScript, path)
	if err != nil {
		return backend.FileMeta{}, hcError(err)
	}
	if res.TimedOut {
		return backend.FileMeta{}, rex.NewError(rex.CodeTimeout, "remote stat timed out on "+r.machine, 504)
	}
	if res.Code == nil || *res.Code != 0 {
		return backend.FileMeta{}, rex.NewError(rex.CodeConflict, fmt.Sprintf("could not stat %s on %s: %s", path, r.machine, strings.TrimSpace(string(res.Stderr))), 400)
	}
	for line := range strings.Lines(string(res.Stdout)) {
		line = strings.TrimRight(line, "\r\n")
		if code, ok := strings.CutPrefix(line, remoteStatErrMark); ok {
			switch code {
			case "not_found":
				return backend.FileMeta{}, rex.NewError(rex.CodeNotFound, "file not found: "+path, 404)
			case "not_regular":
				return backend.FileMeta{}, rex.NewError(rex.CodeBadRequest, "only regular files can be downloaded", 400)
			case "refused":
				return backend.FileMeta{}, rex.NewError(rex.CodeRefused, "permission denied: "+path, 403)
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
				return backend.FileMeta{}, rex.NewError(rex.CodeTooLarge, fmt.Sprintf("remote file %d bytes exceeds hc 8 MiB machine.exec limit", sz), 413)
			}
			var mod time.Time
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
						// Setting ModTime to now ensures Common.TerminalDownloadBegin
						// sees time.Since(ModTime) < 1s and omits Version even under
						// remote clock skew or 1-second stat granularity.
						mod = time.Now().UTC()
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
			return backend.FileMeta{Size: sz, ModTime: mod, Ino: ino, Ctime: ctime}, nil
		}
	}
	return backend.FileMeta{}, rex.NewError(rex.CodeConflict, "could not stat "+path+" on "+r.machine, 400)
}

func (r remoteFiles) ReadRegular(ctx context.Context, path string, w io.Writer) error {
	res, err := r.exec(ctx, remoteReadScript, path)
	if err != nil {
		return hcError(err)
	}
	if res.TimedOut {
		return rex.NewError(rex.CodeTimeout, "remote file read timed out on "+r.machine, 504)
	}
	if res.Truncated || int64(len(res.Stdout)) > maxRemoteDownloadBytes {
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
