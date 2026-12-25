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
)

// A termDrop is a drop on a terminal waiting for content on its refs.
type termDrop struct {
	target  api.BlockTarget
	text    bool  // the items are text; else files
	files   Files // where a file that is not here is copied
	parts   []dropPart
	waiting int // parts whose content has not come
	got     int // bytes of text so far
	expires time.Time
}

// A dropPart is one item: its text, or the quoted path to paste.
type dropPart struct {
	text, path string
	name       string // the name of a file to copy here
	discard    func() // removes the copy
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
	d := &termDrop{target: t, text: text, parts: make([]dropPart, len(p.Items))}
	var want []int // the items whose content must come on a ref
	if text {
		size := 0
		for i, it := range p.Items {
			if it.Data == nil {
				want = append(want, i)
				size += int(max(api.Val(it.Size), 0))
				continue
			}
			if !utf8.Valid(data[i]) {
				return nil, refused("the text is not valid UTF-8, so the terminal can't paste it")
			}
			d.parts[i].text = pasteText(string(data[i]))
			size += len(data[i])
		}
		if size > maxPaste {
			return nil, refused("the text is larger than 2 MB, the most a terminal takes in one paste")
		}
		d.got = size - sizesOf(p.Items, want)
	} else {
		fs, err := c.filesFor(ctx, t)
		if err != nil {
			return nil, err
		}
		d.files = fs
		for i, it := range p.Items {
			path := api.Val(it.Path)
			name := cmp.Or(api.Val(it.Name), filepath.Base(path))
			if path != "" && filepath.IsAbs(path) && here(ctx, fs, it.Kind, path) {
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
	d.waiting = len(want)
	res := &api.TerminalDropResult{}
	for _, i := range want {
		res.Send = append(res.Send, api.Send{Item: int64(i), Ref: c.addDropRef(d, i)})
	}
	return res, nil
}

// sizesOf adds up the sizes the items at want say they have.
func sizesOf(items []api.TerminalDropParamsItem, want []int) int {
	n := 0
	for _, i := range want {
		n += int(max(api.Val(items[i].Size), 0))
	}
	return n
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
		return nil
	}
	c.inputMu.Lock()
	defer c.inputMu.Unlock()
	_, err := c.Self.TerminalWrite(ctx, cl, d.target, &api.TerminalWriteParams{Data: termcodec.PasteStart + b.String() + termcodec.PasteEnd})
	return err
}

// addDropRef makes a ref for item of d.
func (c *Common) addDropRef(d *termDrop, item int) string {
	ref := NewDropRef()
	d.expires = time.Now().Add(dropTTL)
	c.dropMu.Lock()
	if c.drops == nil {
		c.drops = map[string]dropRef{}
	}
	var stale []func()
	for r, x := range c.drops {
		if time.Now().After(x.d.expires) {
			delete(c.drops, r)
			for _, p := range x.d.parts {
				if p.discard != nil {
					stale = append(stale, p.discard)
				}
			}
		}
	}
	c.drops[ref] = dropRef{d, item}
	c.dropMu.Unlock()
	runDiscards(stale)
	return ref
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
	c.dropMu.Lock()
	x, ok := c.drops[r.DataRefID]
	if ok && x.d.target.SessionID == r.SessionID && x.d.target.BlockID == r.BlockID && time.Now().Before(x.d.expires) {
		delete(c.drops, r.DataRefID)
	} else {
		ok = false
	}
	c.dropMu.Unlock()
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
// content is here, and returns the code to end the stream with.
func (c *Common) receiveDrop(ctx context.Context, cl *server.Client, st *server.UploadStream, d *termDrop, item int) (int, string) {
	failed := func() (int, string) { return rex.CloseProviderFailed, "data provider failed" }
	limit := maxUploadSize
	if d.text {
		c.dropMu.Lock()
		limit = maxPaste - d.got
		c.dropMu.Unlock()
	} else if l, ok := d.files.(UploadLimit); ok {
		limit = int(min(l.MaxUploadSize(), maxUploadSize))
	}
	var buf bytes.Buffer
	code, reason, ok := ReadDropTar(ctx, st, &limitedWriter{w: &buf, n: limit})
	if !ok {
		if code == rex.CloseProviderFailed && reason == "" {
			return failed()
		}
		return code, reason
	}
	part := &d.parts[item]
	if d.text {
		if !utf8.Valid(buf.Bytes()) {
			return failed()
		}
		part.text = pasteText(buf.String())
	} else {
		path, discard, err := d.files.Store(ctx, part.name, buf.Bytes())
		if err != nil || !storedPath(path) || !pasteable(path) {
			if discard != nil {
				discard()
			}
			return failed()
		}
		part.path, part.discard = quotePath(path), discard
	}
	c.dropMu.Lock()
	d.got += buf.Len()
	d.waiting--
	whole := d.waiting == 0
	c.dropMu.Unlock()
	if whole {
		if err := c.pasteDrop(context.WithoutCancel(ctx), cl, d); err != nil {
			for _, p := range d.parts {
				if p.discard != nil {
					p.discard()
				}
			}
			return failed()
		}
	}
	return rex.CloseNormal, ""
}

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
