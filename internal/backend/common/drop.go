package common

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termcodec"
)

// Drops on terminals, as Rex 1.1.0-preview.4 takes them on a shell: text
// is pasted, files and folders here are pasted as their paths, and a file
// that is not here is copied here first. Content too large to come inline
// comes on a drop: ref, as a tar holding one file.

const (
	// maxPaste is the most text one drop pastes.
	maxPaste = 2 << 20
	// dropTTL is how long a drop waits for its content: Rex abandons a
	// drop with no stream open for a minute.
	dropTTL = time.Minute
	// maxDropRefs bounds the refs waiting for content at once, and
	// maxDropBytes the content they hold over all blocks: each part waits in
	// memory until its drop is whole.
	maxDropRefs  = 64
	maxDropBytes = maxUploadSize
)

// A termDrop is a drop on a terminal waiting for content on its refs. Every
// field is guarded by Common.dropMu; the content of a part is written by the
// stream that brings it, which can run beside another part's.
type termDrop struct {
	client  string // the connection that made it, whose going drops it
	target  api.BlockTarget
	text    bool  // the items are text; else files
	files   Files // where a file that is not here is copied
	parts   []dropPart
	waiting int // parts whose content has not come
	got     int // bytes of content here so far
	cap     int // the most content the drop takes
	expires time.Time
	// abandoned reports a drop whose content can no longer be pasted: a
	// part failed, the drop expired, or its block went away.
	abandoned bool
}

// A dropPart is one item: its text, or the quoted path to paste.
type dropPart struct {
	text, path string
	name       string // the name of a file to copy here
	discard    func() // removes the copy; under dropMu, run at most once
	claimed    bool   // a stream took its ref
}

type dropRef struct {
	d    *termDrop
	item int
}

func refused(msg string) error { return rex.NewError(rex.CodeRefused, msg, 403) }

// TerminalDrop takes items dropped on a terminal block.
func (c *Common) TerminalDrop(ctx context.Context, cl *server.Client, t api.BlockTarget, p *api.TerminalDropParams) (*api.TerminalDropResult, error) {
	data, err := DropData(p.Items)
	if err != nil {
		return nil, err
	}
	if len(p.Items) == 0 {
		return &api.TerminalDropResult{}, nil
	}
	text, files := false, false
	for _, it := range p.Items {
		switch it.Kind {
		case "file", "directory":
			files = true
		default: // data, and any kind Rex does not know
			if !strings.EqualFold(api.Val(it.Mime), "text/plain") {
				return nil, refused("an item is not a file or folder, and a terminal only takes files and folders")
			}
			text = true
		}
	}
	if text && files {
		return nil, refused("a terminal takes text or files in one drop, but not both")
	}
	d := &termDrop{client: cl.ID, target: t, text: text, cap: maxUploadSize, parts: make([]dropPart, len(p.Items))}
	var want []int // the items whose content must come on a ref
	if text {
		d.cap = maxPaste
		size := int64(0) // the text, inline and declared, which adds up to the paste limit
		inline := 0
		for i, it := range p.Items {
			if it.Data == nil {
				want = append(want, i)
				declared := max(api.Val(it.Size), 0)
				if declared > maxPaste {
					return nil, refused("the text is larger than 2 MB, the most a terminal takes in one paste")
				}
				size += declared
			} else {
				if !utf8.Valid(data[i]) {
					return nil, refused("the text is not valid UTF-8, so the terminal can't paste it")
				}
				d.parts[i].text = pasteText(string(data[i]))
				size += int64(len(data[i]))
				inline += len(data[i])
			}
			if size > maxPaste {
				return nil, refused("the text is larger than 2 MB, the most a terminal takes in one paste")
			}
		}
		d.got = inline
	} else {
		fs, err := c.filesFor(ctx, t)
		if err != nil {
			return nil, err
		}
		d.files = fs
		for i, it := range p.Items {
			path := api.Val(it.Path)
			name := cmp.Or(api.Val(it.Name), filepath.Base(path))
			if path != "" && pathAbs(path, filepath.IsAbs) && here(ctx, fs, it.Kind, path) {
				if !pasteable(path) {
					return nil, refused(fmt.Sprintf("the path of %q has a control character or an invisible character in it, and pasting it could run a command or hide part of the line", name))
				}
				d.parts[i].path = quotePath(path)
				continue
			}
			if it.Kind == "directory" {
				return nil, refused(fmt.Sprintf("cannot paste %s: a folder that is not on the machine the terminal runs on cannot be copied there", cmp.Or(name, "the folder")))
			}
			if name = cmp.Or(api.Val(it.Name), "Dropped file"); !fileName(name) {
				return nil, refused(fmt.Sprintf("cannot paste %q: it is not a name a file can have", name))
			}
			d.parts[i].name = name
			want = append(want, i)
		}
	}
	if len(want) == 0 {
		return &api.TerminalDropResult{}, c.pasteDrop(ctx, cl, d)
	}
	// Content that comes later needs a block to paste it on.
	if err := c.checkBlockExists(ctx, cl, t); err != nil {
		return nil, err
	}
	d.waiting = len(want)
	c.dropMu.Lock()
	c.dropBytes += d.got // the text that came inline waits with the rest
	c.dropMu.Unlock()
	res := &api.TerminalDropResult{}
	for _, i := range want {
		ref, err := c.addDropRef(d, i)
		if err != nil {
			c.abandonDrop(d)
			return nil, err
		}
		res.Send = append(res.Send, api.Send{Item: int64(i), Ref: ref})
	}
	return res, nil
}

// here reports whether path is a file, or a folder for kind directory, on
// the machine of fs.
func here(ctx context.Context, fs Files, kind, path string) bool {
	if kind == "directory" {
		r, err := fs.ListDir(ctx, path, "", 1, false)
		return err == nil && r.Status == "ok"
	}
	_, err := fs.StatRegular(ctx, path)
	return err == nil
}

// pathAbs reports whether a dropped path is absolute on the machine the
// terminal runs on. A leading slash is absolute in the POSIX namespace of a
// remote host reached with --remote, even when the bridge itself runs on
// Windows, where filepath.IsAbs rejects it; abs decides for the rest, keeping
// a local Windows drive or UNC path absolute.
func pathAbs(path string, abs func(string) bool) bool {
	return strings.HasPrefix(path, "/") || abs(path)
}

// pasteText is text as a terminal takes it pasted: a line feed becomes the
// carriage return Enter types, and C0 controls other than tab and carriage
// return, and DEL, become spaces, so no escape sequence gets through.
func pasteText(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return '\r'
		case r == '\t' || r == '\r':
			return r
		case r < 0x20 || r == 0x7f:
			return ' '
		}
		return r
	}, s)
}

// pasteable reports whether a path can be pasted: no control character or
// character a terminal does not show.
func pasteable(path string) bool {
	return strings.IndexFunc(path, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError
	}) < 0
}

// quotePath is path with a backslash before each character a POSIX shell
// would read as more than itself, as Rex quotes a dropped path.
func quotePath(path string) string {
	var b strings.Builder
	for _, r := range path {
		if r < utf8.RuneSelf && !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-/=,@+%:^", r)) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// pasteDrop types the text, or the paths each followed by a space, of a
// drop whose content is all here, as one bracketed paste.
func (c *Common) pasteDrop(ctx context.Context, cl *server.Client, d *termDrop) error {
	data := d.pasteText()
	if data == "" {
		return nil
	}
	return c.writeDrop(ctx, cl, d.target, data)
}

// pasteText is what d pastes, in item order, around the markers of a
// bracketed paste; empty when it pastes nothing.
func (d *termDrop) pasteText() string {
	var b strings.Builder
	for _, p := range d.parts {
		if d.text {
			b.WriteString(p.text)
		} else {
			b.WriteString(p.path)
			b.WriteByte(' ')
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return termcodec.PasteStart + b.String() + termcodec.PasteEnd
}

// addDropRef makes a ref for item of d, and refuses one when drops already
// wait for all the content they can hold.
func (c *Common) addDropRef(d *termDrop, item int) (string, error) {
	ref := NewDropRef()
	now := time.Now()
	c.dropMu.Lock()
	if c.drops == nil {
		c.drops = map[string]dropRef{}
	}
	stale := c.sweepDropsLocked(now)
	if len(c.drops) >= maxDropRefs {
		c.dropMu.Unlock()
		runDiscards(stale)
		return "", rex.NewError(rex.CodeTooLarge, fmt.Sprintf("%d refs are already waiting for content", maxDropRefs), 413)
	}
	d.expires = now.Add(dropTTL)
	c.drops[ref] = dropRef{d, item}
	c.dropMu.Unlock()
	runDiscards(stale)
	return ref, nil
}

// sweepDropsLocked forgets the drops past their time and returns what
// removes the content they kept, for the caller to run once it has released
// dropMu. The caller holds dropMu.
func (c *Common) sweepDropsLocked(now time.Time) []func() {
	var discards []func()
	for r, x := range c.drops {
		if now.After(x.d.expires) {
			delete(c.drops, r)
			discards = append(discards, x.d.abandonLocked(c)...)
		}
	}
	return discards
}

// abandonLocked makes d one whose content is never pasted: it leaves no refs
// behind, gives back the bytes it held, and returns what removes the content
// it kept, each discarded at most once. The caller holds dropMu.
func (d *termDrop) abandonLocked(c *Common) []func() {
	d.abandoned = true
	d.endLocked(c)
	var discards []func()
	for i := range d.parts {
		if f := d.parts[i].discard; f != nil {
			d.parts[i].discard = nil
			discards = append(discards, f)
		}
	}
	return discards
}

// endLocked forgets d's refs and gives back the bytes it held, leaving the
// content it kept for the paste. The caller holds dropMu.
func (d *termDrop) endLocked(c *Common) {
	for r, x := range c.drops {
		if x.d == d {
			delete(c.drops, r)
		}
	}
	c.dropBytes -= d.got
	if c.dropBytes < 0 {
		c.dropBytes = 0
	}
	d.got = 0
}

// abandonDrop forgets d, already released from dropMu, and removes the
// content it kept.
func (c *Common) abandonDrop(d *termDrop) {
	c.dropMu.Lock()
	discards := d.abandonLocked(c)
	c.dropMu.Unlock()
	runDiscards(discards)
}

// dropTermDrops forgets the drops a client made, in one session or, when sid
// is empty, in all, and removes the content they kept.
func (c *Common) dropTermDrops(clientID, sid string) {
	c.dropTermDropsWhere(func(d *termDrop) bool {
		return d.client == clientID && (sid == "" || d.target.SessionID == sid)
	})
}

// forgetDropsBlock forgets the drops waiting on a block that closed and
// removes the content they kept. ForgetBlock calls it.
func (c *Common) forgetDropsBlock(block string) {
	c.dropTermDropsWhere(func(d *termDrop) bool { return d.target.BlockID == block })
}

// dropTermDropsWhere forgets every drop pred picks and removes the content
// they kept.
func (c *Common) dropTermDropsWhere(pred func(*termDrop) bool) {
	var discards []func()
	c.dropMu.Lock()
	for _, x := range c.drops {
		if pred(x.d) {
			discards = append(discards, x.d.abandonLocked(c)...)
		}
	}
	c.dropMu.Unlock()
	runDiscards(discards)
}

// closeDrops forgets every drop waiting for content and removes the content
// they kept. An implementation calls it when it shuts down.
func (c *Common) closeDrops() {
	var discards []func()
	c.dropMu.Lock()
	for _, x := range c.drops {
		discards = append(discards, x.d.abandonLocked(c)...)
	}
	c.dropMu.Unlock()
	runDiscards(discards)
}

// NewDropRef is a new drop: ref, as Rex makes them.
func NewDropRef() string {
	var raw [16]byte
	rand.Read(raw[:])
	return "drop:" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw[:])
}

// A ViewerDropUploader serves the drop: refs of blocks that are not
// terminals, such as viewers. It reports false for a ref it did not make.
type ViewerDropUploader interface {
	ViewerDropUpload(ctx context.Context, c *server.Client, r server.DataRequest) (func(context.Context, *server.UploadStream), bool)
}

// DataUpload serves the drop: refs of drops on blocks, the terminals' and,
// through ViewerDropUploader, the implementation's other blocks'. As Rex
// 1.1.0-preview.4 did, data.connect gives a ticket for any drop: ref, and a
// ref no drop is waiting on ends its stream as unavailable.
func (c *Common) DataUpload(ctx context.Context, cl *server.Client, r server.DataRequest) (func(context.Context, *server.UploadStream), error) {
	if !strings.HasPrefix(r.DataRefID, "drop:") {
		return nil, nil
	}
	now := time.Now()
	c.dropMu.Lock()
	x, ok := c.drops[r.DataRefID]
	if ok {
		d := x.d
		part := &d.parts[x.item]
		if d.target.SessionID != r.SessionID || d.target.BlockID != r.BlockID ||
			now.After(d.expires) || d.abandoned || part.claimed {
			ok = false
		} else {
			// The ref stays until its drop is pasted or goes, so going away
			// finds the content a stream brought, but it opens only once.
			part.claimed = true
			d.expires = now.Add(dropTTL)
		}
	}
	var stale []func()
	if !ok {
		stale = c.sweepDropsLocked(now) // nothing opens it; the drops past their time go
	}
	c.dropMu.Unlock()
	runDiscards(stale)
	if ok {
		return func(ctx context.Context, st *server.UploadStream) {
			code, reason := c.receiveDrop(ctx, cl, st, x.d, x.item)
			st.Close(code, reason)
		}, nil
	}
	if v, isV := c.Self.(ViewerDropUploader); isV {
		if h, ok := v.ViewerDropUpload(ctx, cl, r); ok {
			return h, nil
		}
	}
	return func(_ context.Context, st *server.UploadStream) {
		st.Close(rex.CloseProviderUnavailable, "data provider unavailable")
	}, nil
}

// receiveDrop takes item of drop d from st, pastes the drop once all its
// content is here, and returns the code to end the stream with. A part that
// fails takes the whole drop with it: what it holds can never be pasted
// whole, and its copies would stay behind.
func (c *Common) receiveDrop(ctx context.Context, cl *server.Client, st *server.UploadStream, d *termDrop, item int) (int, string) {
	failed := func() (int, string) { return rex.CloseProviderFailed, "data provider failed" }
	limit := maxUploadSize
	if !d.text {
		if l, ok := d.files.(UploadLimit); ok {
			limit = int(min(l.MaxUploadSize(), maxUploadSize))
		}
	}
	w := &dropWriter{c: c, d: d, limit: limit}
	code, reason, ok := ReadDropTar(ctx, st, w)
	if !ok {
		c.abandonDrop(d)
		if code == rex.CloseProviderFailed && reason == "" {
			return failed()
		}
		return code, reason
	}

	// A copy can take a round trip to a remote machine, so it happens
	// outside dropMu.
	var path string
	var discard func()
	if !d.text {
		p, di, err := d.files.Store(ctx, d.parts[item].name, w.buf.Bytes())
		if err != nil || !storedPath(p) || !pasteable(p) {
			if di != nil {
				di()
			}
			c.abandonDrop(d)
			return failed()
		}
		path, discard = quotePath(p), di
	} else if !utf8.Valid(w.buf.Bytes()) {
		c.abandonDrop(d)
		return failed()
	}

	c.dropMu.Lock()
	if d.abandoned {
		c.dropMu.Unlock()
		if discard != nil {
			discard() // the drop went while its content came
		}
		return rex.CloseProviderCanceled, "data provider canceled"
	}
	part := &d.parts[item]
	if d.text {
		part.text = pasteText(w.buf.String())
	} else {
		part.path, part.discard = path, discard
	}
	d.waiting--
	whole := d.waiting == 0
	var data string
	if whole {
		data = d.pasteText()
		// The content is all here, so the drop no longer waits for anything;
		// the copies it made stay for the paste.
		d.endLocked(c)
	}
	c.dropMu.Unlock()

	if !whole || data == "" {
		return rex.CloseNormal, ""
	}
	if err := c.writeDrop(context.WithoutCancel(ctx), cl, d.target, data); err != nil {
		c.abandonDrop(d)
		return failed()
	}
	return rex.CloseNormal, ""
}

// writeDrop writes data to a terminal as the paste of d, one write at a time
// so two drops pasting at the same moment do not interleave.
func (c *Common) writeDrop(ctx context.Context, cl *server.Client, t api.BlockTarget, data string) error {
	c.inputMu.Lock()
	defer c.inputMu.Unlock()
	_, err := c.Self.TerminalWrite(ctx, cl, t, &api.TerminalWriteParams{Data: data})
	return err
}

// A dropWriter keeps what one stream sends, counting it against its drop and
// every drop as it comes, so parallel streams share the drop's limits.
type dropWriter struct {
	c     *Common
	d     *termDrop
	limit int
	buf   bytes.Buffer
}

func (w *dropWriter) Write(p []byte) (int, error) {
	c, d := w.c, w.d
	c.dropMu.Lock()
	var err error
	switch {
	case d.abandoned:
		err = errDropGone
	case len(p) > w.limit-w.buf.Len(), d.got+len(p) > d.cap, c.dropBytes+len(p) > maxDropBytes:
		err = ErrTooBig
	default:
		d.got += len(p)
		c.dropBytes += len(p)
		d.expires = time.Now().Add(dropTTL)
	}
	c.dropMu.Unlock()
	if err != nil {
		return 0, err
	}
	return w.buf.Write(p)
}

var errDropGone = errors.New("the drop is gone")

// DropData decodes the inline content of drop items, failing as Rex
// 1.1.0-preview.2 did on content that is not base64.
func DropData(items []api.TerminalDropParamsItem) ([][]byte, error) {
	// BlockDropInput is named as Rex's is, so a decoding error reads the same.
	type BlockDropInput struct {
		Items []struct {
			Data []byte `json:"data"`
		} `json:"items"`
	}
	raw, _ := json.Marshal(map[string]any{"items": items})
	var in BlockDropInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, badRequest("decoding input: " + err.Error())
	}
	out := make([][]byte, len(in.Items))
	for i, it := range in.Items {
		out[i] = it.Data
	}
	return out, nil
}

var errAbandoned = errors.New("the client left the drop")

// ReadDropTar reads the content a client sends on a drop: ref: a tar
// holding one regular file, then an empty message. It writes the file to w
// and reports whether all of it came, or else the code to end the stream
// with: 4006 for a tar that breaks the rules, 1001 when the client left,
// and 1011, with no reason, when w failed.
func ReadDropTar(ctx context.Context, st *server.UploadStream, w io.Writer) (code int, reason string, ok bool) {
	if err := st.EndOutput(ctx); err != nil {
		return rex.CloseProviderFailed, "", false
	}
	// The client's messages are the tar, and an empty one ends it.
	pr, pw := io.Pipe()
	go func() {
		for {
			msg, err := st.Read(ctx)
			if err != nil {
				pw.CloseWithError(errAbandoned)
				return
			}
			if len(msg) == 0 {
				pw.Close()
				return
			}
			if _, err := pw.Write(msg); err != nil {
				return
			}
		}
	}()
	defer pr.Close()
	const broke = "data stream broke a rule"

	// tar.Reader reads exactly what each header and file needs, so cr counts
	// where the file's content ends.
	cr := &countingReader{r: pr}
	tr := tar.NewReader(cr)
	hdr, err := tr.Next()
	if errors.Is(err, errAbandoned) {
		return rex.CloseProviderCanceled, "", false
	}
	if err != nil || (hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA) { //nolint:staticcheck // old tars use TypeRegA
		return rex.ClosePolicy, broke, false
	}
	if _, err := io.Copy(w, tr); err != nil {
		switch {
		case errors.Is(err, errAbandoned):
			return rex.CloseProviderCanceled, "", false
		case errors.Is(err, io.ErrUnexpectedEOF):
			return rex.ClosePolicy, broke, false
		}
		return rex.CloseProviderFailed, "", false
	}
	// One top-level entry: the file's padding, then the end marker of two
	// zero blocks. A tar.Reader would also take a tar cut short after it.
	rest := make([]byte, (512-cr.n%512)%512+1024)
	if _, err := io.ReadFull(cr, rest); err != nil {
		if errors.Is(err, errAbandoned) {
			return rex.CloseProviderCanceled, "", false
		}
		return rex.ClosePolicy, broke, false
	}
	if strings.Trim(string(rest), "\x00") != "" {
		return rex.ClosePolicy, broke, false
	}
	if _, err := io.Copy(io.Discard, pr); err != nil {
		return rex.CloseProviderCanceled, "", false
	}
	return rex.CloseNormal, "", true
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// ErrTooBig is the error of a LimitedWriter given more than it takes.
var ErrTooBig = errors.New("the drop holds more than it may")

// limitedWriter writes at most n bytes to w, and fails with ErrTooBig on
// more.
type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > l.n {
		return 0, ErrTooBig
	}
	l.n -= len(p)
	return l.w.Write(p)
}

// LimitWriter writes at most n bytes to w, and fails with ErrTooBig on more.
func LimitWriter(w io.Writer, n int) io.Writer { return &limitedWriter{w: w, n: n} }
