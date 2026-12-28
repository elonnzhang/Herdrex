package common

import (
	"context"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termcodec"
)

const (
	defaultBlobReadBytes = 49152  // 48 KiB
	maxBlobReadBytes     = 983040 // 960 KiB
	maxClipboardText     = 64 << 10
)

func newBlobStores() (blobs, clipboards *blobStore) {
	return newBlobStore(5*time.Minute, 16<<20), newBlobStore(2*time.Minute, 4<<20)
}

func (c *Common) TerminalBlobRead(ctx context.Context, cl *server.Client, t api.BlockTarget, p *api.TerminalBlobReadParams) (*api.TerminalBlobReadResult, error) {
	if t.BlockID == "" {
		return nil, badRequest("block_id is required")
	}
	// A wrong session_id fails the same way whether or not a result is kept.
	if t.SessionID != "" {
		if err := c.checkBlockExists(ctx, cl, t); err != nil {
			return nil, err
		}
	}
	return readBlob(c.blobs, t.BlockID, p)
}

func (c *Common) TerminalClipboardRead(ctx context.Context, cl *server.Client, t api.BlockTarget, p *api.TerminalClipboardReadParams) (*api.TerminalClipboardReadResult, error) {
	if t.BlockID == "" {
		return nil, badRequest("block_id is required")
	}
	// A wrong session_id fails the same way whether or not a result is kept.
	if t.SessionID != "" {
		if err := c.checkBlockExists(ctx, cl, t); err != nil {
			return nil, err
		}
	}
	return readBlob(c.clipboards, t.BlockID, p)
}

func readBlob(s *blobStore, block string, p *api.TerminalBlobReadParams) (*api.TerminalBlobReadResult, error) {
	if s == nil {
		return nil, rex.NewError(rex.CodeNotFound, "stored result not found", 404)
	}
	num := func(v *int64) int {
		if v == nil {
			return 0
		}
		return int(*v)
	}
	id, data, total, eof, err := s.read(block, num(p.ID), num(p.Offset), num(p.MaxBytes))
	if err != nil {
		return nil, err
	}
	return &api.TerminalBlobReadResult{ID: int64(id), Data: data, Total: int64(total), Eof: eof}, nil
}

// Page answers terminal.format with content, cut to maxBytes when the
// caller set it. The whole content is kept for blob_read when it does not
// fit, under the id the result gives.
func (c *Common) Page(block, content string, maxBytes *int64) (*api.TerminalFormatResult, error) {
	// The blob store keeps valid UTF-8, so total and the first chunk must
	// count the same bytes blob_read will serve.
	content = strings.ToValidUTF8(content, "\uFFFD")
	if maxBytes == nil || *maxBytes == 0 {
		return &api.TerminalFormatResult{Content: content}, nil
	}
	if *maxBytes < 0 {
		return nil, badRequest("max_bytes must not be negative")
	}
	chunk := cutJSONString(content, int(min(*maxBytes, maxBlobReadBytes)))
	eof := len(chunk) >= len(content)
	res := &api.TerminalFormatResult{Content: chunk, Eof: &eof}
	if len(content) > 0 {
		total := int64(len(content))
		res.Total = &total
	}
	if !eof {
		id, ok := c.PutBlob(block, content)
		if !ok {
			return nil, rex.NewError(rex.CodeTooLarge, "formatted output exceeds blob store limit", 413)
		}
		res.ID = &id
	}
	return res, nil
}

// PutBlob keeps a block's text, such as a selection, for blob_read and
// returns its id; ok is false when it is larger than the store.
func (c *Common) PutBlob(block, text string) (id int64, ok bool) {
	if c.blobs == nil {
		return 0, false
	}
	n, ok := c.blobs.put(block, text)
	return int64(n), ok
}

// ClipboardWritten keeps a clipboard copy a block's program made with OSC 52
// (b64 is the sequence's payload) for clipboard_read and announces it with
// a clipboard_written block event. Feed the block's output through an
// OSC52Parser to find the copies.
func (c *Common) ClipboardWritten(sid, block, b64 string) {
	if b64 == "?" || c.Srv == nil || c.clipboards == nil {
		return
	}
	raw, err := termcodec.DecodeOSC52Base64(b64)
	if err != nil {
		return
	}
	text := strings.ToValidUTF8(string(raw), "\uFFFD")
	var p api.ClipboardWritten
	if id, ok := c.clipboards.put(block, text); ok {
		p.ID = new(int64(id))
	}
	if len(text) > 0 {
		p.Bytes = new(int64(len(text)))
		if len(text) <= maxClipboardText {
			p.Text = &text
		}
	}
	server.SendBlockEvent(c.Srv, sid, block, p)
}

// ForgetBlock drops what Common keeps for a block that closed: its stored
// results, clipboard copies, uploads in progress, drops waiting for content,
// owner and the sizes clients asked for.
func (c *Common) ForgetBlock(block string) {
	c.dropUploadsWhere(func(u *uploadBatch) bool { return u.target.BlockID == block })
	c.forgetDropsBlock(block)
	if c.blobs != nil {
		c.blobs.deleteBlock(block)
		c.clipboards.deleteBlock(block)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.owners, block)
	delete(c.waiters, block)
	delete(c.blockSession, block)
	delete(c.desired, block)
}

type blobEntry struct {
	id      int
	block   string
	data    string
	expires time.Time
}

// blobStore holds large terminal outputs, selections, and clipboard copies for
// paginated reads via blob_read and clipboard_read.
type blobStore struct {
	ttl      time.Duration
	maxBytes int

	mu      sync.Mutex
	nextID  int
	total   int
	entries []blobEntry // oldest first
}

func newBlobStore(ttl time.Duration, maxBytes int) *blobStore {
	return &blobStore{ttl: ttl, maxBytes: maxBytes}
}

func (s *blobStore) sweepLocked(now time.Time) {
	keep := s.entries[:0]
	for _, e := range s.entries {
		if now.Before(e.expires) {
			keep = append(keep, e)
		} else {
			s.total -= len(e.data)
		}
	}
	clear(s.entries[len(keep):])
	s.entries = keep
}

func (s *blobStore) appendLocked(e blobEntry) bool {
	e.data = strings.ToValidUTF8(e.data, "\uFFFD")
	now := time.Now()
	s.sweepLocked(now)
	if len(e.data) > s.maxBytes {
		return false
	}
	for len(s.entries) > 0 && s.total+len(e.data) > s.maxBytes {
		s.total -= len(s.entries[0].data)
		s.entries[0] = blobEntry{}
		s.entries = s.entries[1:]
	}
	e.expires = now.Add(s.ttl)
	s.entries = append(s.entries, e)
	s.total += len(e.data)
	return true
}

func (s *blobStore) put(block, data string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.nextID + 1
	if !s.appendLocked(blobEntry{id: id, block: block, data: data}) {
		return 0, false
	}
	s.nextID = id
	return id, true
}

func (s *blobStore) deleteBlock(block string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := s.entries[:0]
	for _, e := range s.entries {
		if e.block != block {
			keep = append(keep, e)
		} else {
			s.total -= len(e.data)
		}
	}
	clear(s.entries[len(keep):])
	s.entries = keep
}

func (s *blobStore) read(block string, id, offset, maxBytes int) (resolvedID int, chunk string, total int, eof bool, err error) {
	if id < 0 {
		return 0, "", 0, false, rex.NewError(rex.CodeBadRequest, "id must not be negative", 400)
	}
	if offset < 0 {
		return 0, "", 0, false, rex.NewError(rex.CodeBadRequest, "offset must not be negative", 400)
	}
	if maxBytes < 0 {
		return 0, "", 0, false, rex.NewError(rex.CodeBadRequest, "max_bytes must not be negative", 400)
	}
	if maxBytes == 0 {
		maxBytes = defaultBlobReadBytes
	} else if maxBytes > maxBlobReadBytes {
		maxBytes = maxBlobReadBytes
	}

	s.mu.Lock()
	s.sweepLocked(time.Now())
	var found *blobEntry
	for i := len(s.entries) - 1; i >= 0; i-- {
		e := &s.entries[i]
		if e.block != block {
			continue
		}
		if id == 0 || e.id == id {
			cp := *e
			found = &cp
			break
		}
	}
	s.mu.Unlock()

	if found == nil {
		return 0, "", 0, false, rex.NewError(rex.CodeNotFound, "stored result not found", 404)
	}
	total = len(found.data)
	if offset >= total {
		return found.id, "", total, true, nil
	}
	if !utf8.RuneStart(found.data[offset]) {
		return 0, "", 0, false, rex.NewError(rex.CodeBadRequest, "offset falls inside a UTF-8 character", 400)
	}
	chunk = cutJSONString(found.data[offset:], maxBytes)
	eof = offset+len(chunk) >= total
	return found.id, chunk, total, eof, nil
}

// jsonCharBytes is the number of bytes encoding r takes inside a JSON string
// (without surrounding quotes).
func jsonCharBytes(r rune, size int) int {
	switch r {
	case '"', '\\', '\b', '\f', '\n', '\r', '\t':
		return 2
	case '<', '>', '&':
		return 6 // Go's default json.Marshal escapes HTML characters as \u00XX
	}
	if r < 0x20 || r == '\u2028' || r == '\u2029' {
		return 6
	}
	return size
}

// cutJSONString returns the longest UTF-8 prefix of s whose JSON-encoded
// string body (without surrounding quotes) is at most maxBytes bytes.
// When maxBytes > 0 and even the first rune exceeds maxBytes once JSON-escaped,
// it still emits the first rune so paginated readers always advance.
func cutJSONString(s string, maxBytes int) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	used := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		n := jsonCharBytes(r, size)
		if used+n > maxBytes {
			if i == 0 {
				return s[:size]
			}
			return s[:i]
		}
		used += n
		i += size
	}
	return s
}
