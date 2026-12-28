package common

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termcodec"
)

const (
	// maxUploadSize is the largest file an upload may carry. It bounds what
	// one caller can make Herdrex write to disk; Rex has a limit of its own.
	maxUploadSize = 256 << 20
	// maxUploadCount is the most files one batch may hold; each gets a slot
	// when the batch is reserved.
	maxUploadCount = 64
	// maxUploadBytes bounds the bytes of every file reserved and not yet
	// stored, over all connections, since files wait in memory until whole.
	maxUploadBytes = maxUploadSize
	// maxUploadBatches bounds the batches open at once, so empty files
	// cannot grow the table.
	maxUploadBatches = maxUploadCount
	// uploadIdle is how long a batch may go without a byte before it is
	// dropped; uploadStartTTL is how long a reserved file may wait for its
	// stream to start.
	uploadIdle     = 5 * time.Minute
	uploadStartTTL = 65 * time.Second
)

// uploadBatch is the files one group of upload_begin calls expects. Rex
// types their paths into the terminal in index order once every file has
// arrived, so Common keeps them until then.
type uploadBatch struct {
	key    string
	client string // the control connection that reserved it
	target api.BlockTarget
	fs     Files
	files  []*uploadFile
	seen   time.Time // last reservation or byte; guarded by upMu

	// done closes once the batch is dropped; its streams stop then.
	done <-chan struct{}
	stop context.CancelFunc
}

type uploadFile struct {
	name       string
	size       int64
	index      int
	got        []byte
	path       string // where Files.Store put it once whole
	discard    func()
	reservedAt time.Time
	started    bool
	done       bool
}

// TerminalUploadBegin reserves a file for the block and answers with the
// ticket of the rex.data.bytes.v1 stream that carries it. Once the batch is
// whole, its paths are written to the block as one bracketed paste through
// the implementation's TerminalWrite.
func (c *Common) TerminalUploadBegin(ctx context.Context, cl *server.Client, t api.BlockTarget, p *api.TerminalUploadBeginParams) (*api.TerminalUploadBeginResult, error) {
	if err := c.checkBlock(ctx, cl, t); err != nil {
		return nil, err
	}
	fs, err := c.filesFor(ctx, t)
	if err != nil {
		return nil, err
	}
	key, index, count, err := checkUpload(p, fs)
	if err != nil {
		return nil, err
	}

	c.upMu.Lock()
	now := time.Now()
	var discards []func()
	for _, u := range c.uploads {
		if now.Sub(u.seen) > uploadIdle || u.unstarted(now) {
			discards = append(discards, c.collectDropLocked(u)...)
		}
	}
	// Removing what the dropped batches stored can take a round trip to a
	// remote machine, so it runs once upMu is released.
	defer runDiscards(discards)
	if err := c.uploadRoomLocked(key, p.Size); err != nil {
		c.upMu.Unlock()
		return nil, err
	}
	u := c.uploads[key]
	if u == nil {
		done, stop := context.WithCancel(context.Background())
		u = &uploadBatch{key: key, client: cl.ID, target: t, fs: fs, files: make([]*uploadFile, count), done: done.Done(), stop: stop}
		c.uploads[key] = u
	}
	if u.target != t || u.client != cl.ID || len(u.files) != count {
		c.upMu.Unlock()
		return nil, rex.NewError(rex.CodeConflict, "the batch is already reserved by another connection or block", 409)
	}
	if u.files[index] != nil {
		c.upMu.Unlock()
		return nil, rex.NewError(rex.CodeConflict, fmt.Sprintf("file %d of the batch is already reserved", index), 409)
	}
	f := &uploadFile{name: p.Name, size: p.Size, index: index, reservedAt: now}
	u.files[index] = f
	u.seen = now
	c.upMu.Unlock()

	ticket, ttl, err := c.Srv.UploadTicketSession(cl, t.SessionID, rex.DataBytesProtocol, func(ctx context.Context, st *server.UploadStream) {
		c.receive(ctx, cl, u, f, st)
	})
	if err != nil {
		return nil, err
	}
	return &api.TerminalUploadBeginResult{Ticket: ticket, ExpiresInMs: int64(ttl)}, nil
}

// checkUpload checks the upload_begin arguments and returns the batch key
// and the file's place in it.
func checkUpload(p *api.TerminalUploadBeginParams, fs Files) (key string, index, count int, err error) {
	raw, ok := strings.CutPrefix(p.Ref, "upload:")
	if u, err := uuid.Parse(raw); !ok || err != nil || u.String() != raw {
		return "", 0, 0, badRequest("ref must be upload: followed by a lower-case canonical UUID")
	}
	if !fileName(p.Name) {
		return "", 0, 0, badRequest(fmt.Sprintf("upload name %q is not a file name", p.Name))
	}
	if p.Size < 0 || p.Size > maxUploadSize {
		return "", 0, 0, badRequest(fmt.Sprintf("upload size %d is outside 0 to %d", p.Size, maxUploadSize))
	}
	if l, ok := fs.(UploadLimit); ok && p.Size > l.MaxUploadSize() {
		return "", 0, 0, rex.NewError(rex.CodeTooLarge, fmt.Sprintf("upload size %d is over this block's limit of %d", p.Size, l.MaxUploadSize()), 413)
	}
	if p.Batch == nil || *p.Batch == "" {
		if (p.Index != nil && *p.Index != 0) || (p.Count != nil && *p.Count > 1) {
			return "", 0, 0, badRequest("index and count need a batch")
		}
		return p.Ref, 0, 1, nil
	}
	if p.Index != nil {
		index = int(*p.Index)
	}
	if p.Count != nil {
		count = int(*p.Count)
	}
	if count < 1 || count > maxUploadCount || index < 0 || index >= count {
		return "", 0, 0, badRequest(fmt.Sprintf("a batch needs count from 1 to %d, and index below it", maxUploadCount))
	}
	return *p.Batch, index, count, nil
}

// receive collects one file, stores it and, when the batch is whole, pastes
// the paths. The stream closes normally only after the file is stored, so a
// client never sees success for a file Herdrex could not keep.
func (c *Common) receive(ctx context.Context, cl *server.Client, u *uploadBatch, f *uploadFile, st *server.UploadStream) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-u.done:
			st.Close(1001, "the upload was dropped")
			cancel()
		case <-ctx.Done():
		}
	}()
	c.upMu.Lock()
	f.started = true
	c.upMu.Unlock()
	for int64(len(f.got)) < f.size {
		msg, err := st.Read(ctx)
		if err != nil {
			c.abortUpload(u, f, "the stream ended with %d of %d bytes", len(f.got), f.size)
			return
		}
		if int64(len(f.got))+int64(len(msg)) > f.size {
			st.Close(1008, "more bytes than the reserved size")
			c.abortUpload(u, f, "more than %d bytes", f.size)
			return
		}
		if !c.touchUpload(u) {
			st.Close(1001, "the upload expired")
			c.abortUpload(u, f, "no bytes for %v", uploadIdle)
			return
		}
		f.got = append(f.got, msg...)
	}
	paths, discards, err := c.storeUpload(ctx, u, f)
	if err != nil {
		st.Close(1011, "could not store the file")
		c.abortUpload(u, f, "%v", err)
		return
	}
	st.Close(1000, "")
	if len(paths) == 0 {
		return // the rest of the batch is still coming
	}
	// Spaces, not newlines, separate the paths: a newline would submit the
	// first one when the program has bracketed paste off.
	data := termcodec.PasteStart + strings.Join(paths, " ") + termcodec.PasteEnd
	if _, err := c.Self.TerminalWrite(context.WithoutCancel(ctx), cl, u.target, &api.TerminalWriteParams{Data: data}); err != nil {
		// Nobody learns the paths, so the files would stay behind.
		log.Printf("upload: pasting the paths: %v", err)
		runDiscards(discards)
	}
}

var errUploadDropped = errors.New("the upload was dropped")

// storeUpload writes a whole file through the batch's Files. Once the batch
// is whole it forgets it and returns the paths in index order, each quoted
// as one shell word, with what removes each stored file; while files are
// still missing it returns none.
func (c *Common) storeUpload(ctx context.Context, u *uploadBatch, f *uploadFile) ([]string, []func(), error) {
	select {
	case <-u.done:
		return nil, nil, errUploadDropped
	default:
	}
	path, discard, err := u.fs.Store(ctx, f.name, f.got)
	if err != nil {
		return nil, nil, fmt.Errorf("could not store the file: %w", err)
	}
	if !storedPath(path) {
		if discard != nil {
			discard()
		}
		return nil, nil, fmt.Errorf("the store returned the unsafe path %q", path)
	}
	c.upMu.Lock()
	if c.uploads[u.key] != u {
		c.upMu.Unlock()
		if discard != nil {
			discard()
		}
		return nil, nil, errUploadDropped
	}
	f.path, f.discard, f.done, f.got = path, discard, true, nil
	u.seen = time.Now()
	paths := make([]string, 0, len(u.files))
	var discards []func()
	for _, x := range u.files {
		if x == nil || !x.done {
			c.upMu.Unlock()
			return nil, nil, nil
		}
		paths = append(paths, shellWord(x.path))
		if x.discard != nil {
			discards = append(discards, x.discard)
		}
	}
	delete(c.uploads, u.key)
	c.upMu.Unlock()
	return paths, discards, nil
}

func (c *Common) touchUpload(u *uploadBatch) bool {
	c.upMu.Lock()
	if time.Since(u.seen) > uploadIdle {
		discards := c.collectDropLocked(u)
		c.upMu.Unlock()
		runDiscards(discards)
		return false
	}
	u.seen = time.Now()
	c.upMu.Unlock()
	return true
}

// unstarted reports whether a file of the batch was reserved and its stream
// never started in time. The caller holds upMu.
func (u *uploadBatch) unstarted(now time.Time) bool {
	for _, f := range u.files {
		if f != nil && !f.started && !f.done && now.Sub(f.reservedAt) > uploadStartTTL {
			return true
		}
	}
	return false
}

// uploadRoomLocked checks that a file of size fits under the bounds on
// reserved bytes and open batches. The caller holds upMu.
func (c *Common) uploadRoomLocked(key string, size int64) error {
	if c.uploads[key] == nil && len(c.uploads) >= maxUploadBatches {
		return rex.NewError(rex.CodeTooLarge, fmt.Sprintf("%d uploads are already in progress", maxUploadBatches), 413)
	}
	var reserved int64
	for _, u := range c.uploads {
		for _, f := range u.files {
			if f != nil && !f.done {
				reserved += f.size
			}
		}
	}
	if reserved+size > maxUploadBytes {
		return rex.NewError(rex.CodeTooLarge, fmt.Sprintf("uploads in progress hold %d bytes; %d more would pass %d", reserved, size, maxUploadBytes), 413)
	}
	return nil
}

// collectDropLocked forgets u if it is still the batch under its key, never
// a newer one, and stops its streams. It returns what removes the files the
// batch stored, for the caller to run once it has released upMu: removing a
// remote file blocks on the machine. The caller holds upMu.
func (c *Common) collectDropLocked(u *uploadBatch) []func() {
	if c.uploads[u.key] == u {
		delete(c.uploads, u.key)
	}
	var discards []func()
	for _, f := range u.files {
		if f != nil && f.discard != nil {
			discards = append(discards, f.discard)
			f.discard = nil
		}
	}
	u.stop()
	return discards
}

func runDiscards(discards []func()) {
	for _, d := range discards {
		d()
	}
}

// dropUploadsWhere forgets every batch drop selects and removes the files
// they stored.
func (c *Common) dropUploadsWhere(drop func(*uploadBatch) bool) {
	var discards []func()
	c.upMu.Lock()
	for _, u := range c.uploads {
		if drop(u) {
			discards = append(discards, c.collectDropLocked(u)...)
		}
	}
	c.upMu.Unlock()
	runDiscards(discards)
}

// dropUploads forgets the batches a client reserved, in one session or,
// when sid is empty, in all: nobody else can complete them.
func (c *Common) dropUploads(clientID, sid string) {
	c.dropUploadsWhere(func(u *uploadBatch) bool {
		return u.client == clientID && (sid == "" || u.target.SessionID == sid)
	})
}

// CloseUploads drops every upload in progress and every drop waiting for
// content, and removes the files they stored. An implementation calls it when
// it shuts down.
func (c *Common) CloseUploads() {
	c.dropUploadsWhere(func(*uploadBatch) bool { return true })
	c.closeDrops()
}

func (c *Common) abortUpload(u *uploadBatch, f *uploadFile, format string, args ...any) {
	log.Printf("upload %s: %s", f.name, fmt.Sprintf(format, args...))
	c.upMu.Lock()
	discards := c.collectDropLocked(u)
	c.upMu.Unlock()
	runDiscards(discards)
}

// fileName reports whether name is usable as a single file name.
func fileName(name string) bool {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, 0) {
		return false
	}
	if filepath.Base(name) != name || strings.ContainsAny(name, `/\`) {
		return false
	}
	return strings.IndexFunc(name, func(r rune) bool { return r < 0x20 || (r >= 0x7f && r <= 0x9f) }) < 0
}

// storedPath reports whether a path a store returned is safe to paste.
func storedPath(p string) bool {
	if p == "" || strings.ContainsRune(p, 0) || (!filepath.IsAbs(p) && strings.HasPrefix(p, "-")) {
		return false
	}
	return strings.IndexFunc(p, func(r rune) bool { return r < 0x20 || (r >= 0x7f && r <= 0x9f) }) < 0
}

// shellWord quotes a path for a POSIX shell when it holds anything but
// characters a shell leaves alone, so that a pasted path is one word and a
// file name such as "x;id;#" cannot run a command when the user presses Enter.
func shellWord(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+@%,=:", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
