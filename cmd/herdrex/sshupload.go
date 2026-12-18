package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	rexpkg "github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/util"
)

// sshUploads stores uploaded files and accesses remote files on the SSH host,
// where Herdr and the pane's programs run. Each operation goes over the shared
// ControlMaster connection as one remote command.
type sshUploads struct {
	ssh  string   // path of the ssh binary
	base []string // ssh options, ending with the ControlPath ones
	host string
}

var _ backend.Files = sshUploads{}

// sshUploadMark starts the line that carries the remote path, so that what a
// login shell prints before the command runs is ignored.
const sshUploadMark = "herdrex-upload-path:"

// sshUploadScript makes a private directory in the remote temporary
// directory and writes stdin to $1 there. It runs under sh, whatever the
// remote login shell is, and holds no single quote so that it quotes as one
// word.
const sshUploadScript = `umask 077; d=$(mktemp -d "${TMPDIR:-/tmp}/herdrex-upload-XXXXXX") || exit 1; cat > "$d/$1" || { rm -rf -- "$d"; exit 1; }; printf "\n` + sshUploadMark + `%s\n" "$d/$1"`

func (s sshUploads) runRemote(ctx context.Context, script string, stdin io.Reader, args ...string) ([]byte, error) {
	remote := util.RemoteCommand(script, args...)
	cmdArgs := append(append([]string{}, s.base...), "-T", s.host, remote)
	cmd := exec.CommandContext(ctx, s.ssh, cmdArgs...)
	cmd.Stdin = stdin
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ssh %s: %v %s", s.host, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// sshDiscardScript removes an upload that Store wrote, and the private
// directory Store made for it.
const sshDiscardScript = `rm -f -- "$1" && rmdir -- "${1%/*}"`

// Store writes data to name in a new private directory on the SSH host.
func (s sshUploads) Store(ctx context.Context, name string, data []byte) (string, func(), error) {
	out, err := s.runRemote(ctx, sshUploadScript, bytes.NewReader(data), name)
	if err != nil {
		return "", nil, fmt.Errorf("write %s on %s: %w", name, s.host, err)
	}
	for line := range strings.Lines(string(out)) {
		if path, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), sshUploadMark); ok && path != "" {
			discard := func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_, _ = s.runRemote(ctx, sshDiscardScript, nil, path)
			}
			return path, discard, nil
		}
	}
	return "", nil, fmt.Errorf("write %s on %s: the remote command printed no path", name, s.host)
}

const sshHomeMark = "herdrex-home:"
const sshHomeScript = `printf "\n` + sshHomeMark + `%s\n" "$HOME"`

func (s sshUploads) HomeDir(ctx context.Context) (string, error) {
	out, err := s.runRemote(ctx, sshHomeScript, nil)
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(out)) {
		if home, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), sshHomeMark); ok {
			return home, nil
		}
	}
	return "", fmt.Errorf("remote home directory not reported")
}

const (
	sshDirStatusMark = "herdrex-dir-status:"
	sshDirBeginMark  = "herdrex-dir-begin:\x00"
)

const sshListDirScript = `d=$1; inc=$2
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
printf "\n` + sshDirStatusMark + `%s\n" "$status"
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

func (s sshUploads) ListDir(ctx context.Context, dir, prefix string, limit int, includeFiles bool) (backend.ListDirResult, error) {
	inc := "0"
	if includeFiles {
		inc = "1"
	}
	out, err := s.runRemote(ctx, sshListDirScript, nil, dir, inc)
	if err != nil {
		return backend.ListDirResult{}, err
	}
	header, body, hasBegin := bytes.Cut(out, []byte(sshDirBeginMark))
	status := "denied"
	for line := range strings.Lines(string(header)) {
		line = strings.TrimRight(line, "\r\n")
		if st, ok := strings.CutPrefix(line, sshDirStatusMark); ok {
			status = st
		}
	}
	if status != "ok" {
		return backend.ListDirResult{Status: status, Entries: []backend.Entry{}}, nil
	}
	if !hasBegin {
		return backend.ListDirResult{Status: "denied", Entries: []backend.Entry{}}, nil
	}
	type dirEntry struct {
		name          string
		symlink, file bool
	}
	var raw []dirEntry
	lowerPrefix := strings.ToLower(prefix)
	for rec := range bytes.SplitSeq(body, []byte{0}) {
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
		raw = append(raw, dirEntry{name, strings.Contains(flags, "l"), strings.HasPrefix(flags, "f")})
	}
	sort.Slice(raw, func(i, j int) bool { return raw[i].name < raw[j].name })
	entries := []backend.Entry{}
	truncated := false
	approxBytes := 0
	yes := true
	for _, d := range raw {
		if len(entries) >= limit || approxBytes+len(d.name)+48 > 512<<10 {
			truncated = true
			break
		}
		ent := backend.Entry{Name: d.name}
		if d.symlink {
			ent.Symlink = &yes
		}
		if d.file {
			ent.File = &yes
		}
		entries = append(entries, ent)
		approxBytes += len(d.name) + 48
	}
	return backend.ListDirResult{Status: "ok", Entries: entries, Truncated: truncated}, nil
}

const (
	sshStatErrMark = "herdrex-stat-err:"
	sshStatOKMark  = "herdrex-stat-ok:"
)

const sshStatScript = `p=$1
if [ -L "$p" ] && [ ! -e "$p" ]; then
  printf "\n` + sshStatErrMark + `not_found\n"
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
  printf "\n` + sshStatErrMark + `%s\n" "$err"
  exit 0
fi
if [ ! -f "$p" ]; then printf "\n` + sshStatErrMark + `not_regular\n"; exit 0; fi
if [ ! -r "$p" ]; then printf "\n` + sshStatErrMark + `refused\n"; exit 0; fi
now=$(date +%s 2>/dev/null)
info=$(stat -L -c "%s:%Y:%Z:%i" -- "$p" 2>/dev/null || stat -L -f "%z:%m:%c:%i" -- "$p" 2>/dev/null)
if [ -n "$info" ]; then
  printf "\n` + sshStatOKMark + `%s:%s\n" "$info" "$now"
else
  sz=$(wc -c < "$p" 2>/dev/null | tr -d " \t")
  printf "\n` + sshStatOKMark + `%s::::%s\n" "$sz" "$now"
fi`

func (s sshUploads) StatRegular(ctx context.Context, path string) (backend.FileMeta, error) {
	out, err := s.runRemote(ctx, sshStatScript, nil, path)
	if err != nil {
		return backend.FileMeta{}, rexpkg.NewError(rexpkg.CodeConflict, err.Error(), 400)
	}
	for line := range strings.Lines(string(out)) {
		line = strings.TrimRight(line, "\r\n")
		if code, ok := strings.CutPrefix(line, sshStatErrMark); ok {
			switch code {
			case "not_found":
				return backend.FileMeta{}, rexpkg.NewError(rexpkg.CodeNotFound, "file not found: "+path, 404)
			case "not_regular":
				return backend.FileMeta{}, rexpkg.NewError(rexpkg.CodeBadRequest, "only regular files can be downloaded", 400)
			case "refused":
				return backend.FileMeta{}, rexpkg.NewError(rexpkg.CodeRefused, "permission denied: "+path, 403)
			}
		}
		if rest, ok := strings.CutPrefix(line, sshStatOKMark); ok {
			parts := strings.Split(rest, ":")
			if len(parts) < 2 {
				break
			}
			sz, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
			if err != nil {
				break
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
	return backend.FileMeta{}, rexpkg.NewError(rexpkg.CodeConflict, "could not stat "+path+" on "+s.host, 400)
}

const (
	sshReadMark   = "herdrex-file-start:\n"
	sshReadScript = `[ -f "$1" ] && [ -r "$1" ] || exit 1; printf "\nherdrex-file-start:\n" && cat -- "$1"`
)

func (s sshUploads) ReadRegular(ctx context.Context, path string, w io.Writer) error {
	remote := util.RemoteCommand(sshReadScript, path)
	cmdArgs := append(append([]string{}, s.base...), "-T", s.host, remote)
	cmd := exec.CommandContext(ctx, s.ssh, cmdArgs...)
	mw := &markerWriter{mark: []byte(sshReadMark), dst: w}
	cmd.Stdout = mw
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("read %s on %s: %v %s", path, s.host, err, strings.TrimSpace(stderr.String()))
	}
	if !mw.found {
		return fmt.Errorf("read %s on %s: stream marker not found", path, s.host)
	}
	return nil
}

type markerWriter struct {
	mark  []byte
	dst   io.Writer
	buf   []byte
	found bool
}

func (m *markerWriter) Write(p []byte) (int, error) {
	if m.found {
		return m.dst.Write(p)
	}
	m.buf = append(m.buf, p...)
	idx := bytes.Index(m.buf, m.mark)
	if idx < 0 {
		// Keep only tail of len(mark)-1 bytes so memory stays bounded.
		if keep := len(m.mark) - 1; len(m.buf) > keep {
			m.buf = append(m.buf[:0], m.buf[len(m.buf)-keep:]...)
		}
		return len(p), nil
	}
	m.found = true
	rest := m.buf[idx+len(m.mark):]
	m.buf = nil
	if len(rest) > 0 {
		if _, err := m.dst.Write(rest); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}
