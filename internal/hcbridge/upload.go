package hcbridge

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

const (
	maxPutSize       = 8 << 20   // hc terminal.put limit
	maxUploadSize    = 256 << 20 // local fallback limit
	maxUploadCount   = 64
	maxUploadBytes   = maxUploadSize
	maxUploadBatches = maxUploadCount
	uploadIdle       = 5 * time.Minute
	uploadStartTTL   = 65 * time.Second
)

type uploadBatch struct {
	key     string
	client  string
	sessKey string
	addr    string
	block   string
	files   []*uploadFile
	seen    time.Time
	done    <-chan struct{}
	stop    context.CancelFunc
}

type uploadFile struct {
	name       string
	size       int64
	index      int
	got        []byte
	path       string
	tempDir    string
	reservedAt time.Time
	started    bool
	done       bool
}

type uploadSpec struct {
	ref, name, batch string
	size             int64
	index, count     int
}

func parseUpload(args P) (uploadSpec, error) {
	s := uploadSpec{
		ref: args.str("ref"), name: args.str("name"), batch: args.str("batch"),
		size: int64(args.num("size")), index: int(args.num("index")), count: int(args.num("count")),
	}
	if !strings.HasPrefix(s.ref, "upload:") {
		return s, rex.NewError(rex.CodeBadRequest, "ref must start with upload:", 400)
	}
	if _, err := uuid.Parse(strings.TrimPrefix(s.ref, "upload:")); err != nil {
		return s, rex.NewError(rex.CodeBadRequest, "ref must hold a UUID: "+err.Error(), 400)
	}
	if !validFileName(s.name) {
		return s, rex.NewError(rex.CodeBadRequest, fmt.Sprintf("upload name %q is not a file name", s.name), 400)
	}
	if s.size < 0 || s.size > maxUploadSize {
		return s, rex.NewError(rex.CodeBadRequest, fmt.Sprintf("upload size %d is outside 0 to %d", s.size, maxUploadSize), 400)
	}
	if s.batch == "" {
		if s.index != 0 || s.count > 1 {
			return s, rex.NewError(rex.CodeBadRequest, "index and count need a batch", 400)
		}
		s.count = 1
	} else if s.count < 1 || s.count > maxUploadCount || s.index < 0 || s.index >= s.count {
		return s, rex.NewError(rex.CodeBadRequest, fmt.Sprintf("a batch needs count from 1 to %d, and index below it", maxUploadCount), 400)
	}
	return s, nil
}

func (b *Bridge) uploadBegin(ctx context.Context, c *rexsvr.Client, p P, addr, block string) (any, error) {
	sid := p.str("session_id")
	checkedAddr, w, err := b.checkBlockInSession(ctx, sid, block)
	if err != nil {
		return nil, err
	}
	addr = checkedAddr
	sk := ""
	if w != nil {
		sk = w.SessOf[addr]
	}
	if !c.Attached(sid) {
		return nil, rex.NewError(rex.CodeConflict, "connection is not attached to this session", 409)
	}
	s, err := parseUpload(p.obj("args"))
	if err != nil {
		return nil, err
	}
	// Remote terminals rely on hc terminal.put which caps raw payload at 8 MiB.
	if strings.Contains(addr, "/") && s.size > maxPutSize {
		return nil, rex.NewError(rex.CodeTooLarge, fmt.Sprintf("remote upload %d bytes exceeds hc 8 MiB terminal.put limit", s.size), 413)
	}
	key, index, count := s.batch, s.index, s.count
	if key == "" {
		key = s.ref
	}
	b.upMu.Lock()
	for _, u := range b.uploads {
		if time.Since(u.seen) > uploadIdle {
			b.dropUploadLocked(u)
		}
	}
	if err := b.uploadRoomLocked(key, s.size); err != nil {
		b.upMu.Unlock()
		return nil, err
	}
	u := b.uploads[key]
	if u == nil {
		doneCtx, stop := context.WithCancel(context.Background())
		u = &uploadBatch{key: key, client: c.ID, sessKey: sk, addr: addr, block: block, files: make([]*uploadFile, count), done: doneCtx.Done(), stop: stop}
		b.uploads[key] = u
	}
	if u.addr != addr || u.client != c.ID || len(u.files) != count {
		b.upMu.Unlock()
		return nil, rex.NewError(rex.CodeConflict, "the batch is already reserved by another connection or block", 409)
	}
	if u.files[index] != nil {
		b.upMu.Unlock()
		return nil, rex.NewError(rex.CodeConflict, fmt.Sprintf("file %d of the batch is already reserved", index), 409)
	}
	f := &uploadFile{name: s.name, size: s.size, index: index, reservedAt: time.Now()}
	u.files[index] = f
	u.seen = time.Now()
	b.upMu.Unlock()

	ticket, ttl, err := b.srv.UploadTicketSession(c, sid, rex.DataBytesProtocol, func(ctx context.Context, st *rexsvr.UploadStream) {
		b.receiveUpload(ctx, u, f, st)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ticket": ticket, "expires_in_ms": ttl}, nil
}

func (b *Bridge) receiveUpload(ctx context.Context, u *uploadBatch, f *uploadFile, st *rexsvr.UploadStream) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	b.upMu.Lock()
	f.started = true
	u.seen = time.Now()
	b.upMu.Unlock()
	go func() {
		select {
		case <-u.done:
			st.Close(1001, "the upload was dropped")
			cancel()
		case <-ctx.Done():
		}
	}()
	for int64(len(f.got)) < f.size {
		msg, err := st.Read(ctx)
		if err != nil {
			b.abortUpload(u, f, "ended with %d of %d bytes", len(f.got), f.size)
			return
		}
		if int64(len(f.got))+int64(len(msg)) > f.size {
			st.Close(1008, "more bytes than reserved")
			b.abortUpload(u, f, "more than %d bytes", f.size)
			return
		}
		if !b.touchUpload(u) {
			st.Close(1001, "upload expired")
			b.abortUpload(u, f, "expired")
			return
		}
		f.got = append(f.got, msg...)
	}
	if err := b.completeUpload(ctx, u, f); err != nil {
		st.Close(1011, "could not store the file")
		b.abortUpload(u, f, "%v", err)
		return
	}
	st.Close(1000, "")
}

func (b *Bridge) storeFile(ctx context.Context, addr, name string, data []byte) (string, string, error) {
	if len(data) <= maxPutSize {
		path, err := b.HC.Put(ctx, addr, name, data)
		if err != nil {
			return "", "", err
		}
		if !validStoredPath(path) {
			return "", "", fmt.Errorf("hc: terminal.put returned unsafe path %q", path)
		}
		return path, "", nil
	}
	// Fallback to local temp directory for local terminals when > 8 MiB.
	dir, err := os.MkdirTemp("", "herdrex-hc-upload-")
	if err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", err
	}
	return path, dir, nil
}

func (b *Bridge) completeUpload(ctx context.Context, u *uploadBatch, f *uploadFile) error {
	select {
	case <-u.done:
		return errors.New("upload dropped")
	default:
	}
	path, tempDir, err := b.storeFile(ctx, u.addr, f.name, f.got)
	if err != nil {
		return err
	}
	b.upMu.Lock()
	if b.uploads[u.key] != u {
		b.upMu.Unlock()
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return errors.New("upload dropped")
	}
	f.path, f.tempDir, f.done, f.got = path, tempDir, true, nil
	u.seen = time.Now()
	var paths []string
	for _, x := range u.files {
		if x == nil || !x.done {
			b.upMu.Unlock()
			return nil
		}
		paths = append(paths, shellWord(x.path))
	}
	delete(b.uploads, u.key)
	b.upMu.Unlock()

	text := strings.Join(paths, " ")
	if err := b.writeTerminalPaste(ctx, u.addr, u.block, text); err != nil {
		log.Printf("hc upload paste %s: %v", u.addr, err)
	}
	return nil
}

func (b *Bridge) touchUpload(u *uploadBatch) bool {
	b.upMu.Lock()
	defer b.upMu.Unlock()
	if time.Since(u.seen) > uploadIdle {
		b.dropUploadLocked(u)
		return false
	}
	u.seen = time.Now()
	return true
}

func (b *Bridge) uploadRoomLocked(key string, size int64) error {
	now := time.Now()
	for _, u := range b.uploads {
		expired := false
		for _, f := range u.files {
			if f != nil && !f.started && !f.done && !f.reservedAt.IsZero() && now.Sub(f.reservedAt) > uploadStartTTL {
				expired = true
				break
			}
		}
		if expired {
			b.dropUploadLocked(u)
		}
	}
	if b.uploads[key] == nil && len(b.uploads) >= maxUploadBatches {
		return rex.NewError(rex.CodeTooLarge, fmt.Sprintf("%d uploads are already in progress", maxUploadBatches), 413)
	}
	var reserved int64
	for _, u := range b.uploads {
		for _, f := range u.files {
			if f != nil && !f.done {
				reserved += f.size
			}
		}
	}
	if reserved+size > maxUploadBytes {
		return rex.NewError(rex.CodeTooLarge, "uploads in progress exceed limit", 413)
	}
	return nil
}

func (b *Bridge) dropUploadLocked(u *uploadBatch) {
	if b.uploads[u.key] == u {
		delete(b.uploads, u.key)
	}
	for _, f := range u.files {
		if f != nil && f.tempDir != "" {
			_ = os.RemoveAll(f.tempDir)
			f.tempDir = ""
		}
	}
	u.stop()
}

func (b *Bridge) dropUploads(client string) {
	b.upMu.Lock()
	defer b.upMu.Unlock()
	for _, u := range b.uploads {
		if u.client == client {
			b.dropUploadLocked(u)
		}
	}
}

func (b *Bridge) dropSessionUploads(clientID, sk string) {
	b.upMu.Lock()
	defer b.upMu.Unlock()
	for _, u := range b.uploads {
		if u.client == clientID && u.sessKey == sk {
			b.dropUploadLocked(u)
		}
	}
}

func (b *Bridge) dropAllUploads() {
	b.upMu.Lock()
	defer b.upMu.Unlock()
	for _, u := range b.uploads {
		b.dropUploadLocked(u)
	}
}

func (b *Bridge) abortUpload(u *uploadBatch, f *uploadFile, format string, args ...any) {
	log.Printf("hc upload %s: %s", f.name, fmt.Sprintf(format, args...))
	b.upMu.Lock()
	b.dropUploadLocked(u)
	b.upMu.Unlock()
}

func validFileName(name string) bool {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, 0) {
		return false
	}
	if filepath.Base(name) != name || strings.ContainsAny(name, `/\`) {
		return false
	}
	return strings.IndexFunc(name, func(r rune) bool { return r < 0x20 || (r >= 0x7f && r <= 0x9f) }) < 0
}

func validStoredPath(p string) bool {
	if p == "" || strings.ContainsRune(p, 0) {
		return false
	}
	if !filepath.IsAbs(p) && strings.HasPrefix(p, "-") {
		return false
	}
	return strings.IndexFunc(p, func(r rune) bool { return r < 0x20 || (r >= 0x7f && r <= 0x9f) }) < 0
}

func shellWord(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+@%,=:", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
