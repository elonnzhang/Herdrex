package hc

import (
	"archive/tar"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/viewer"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

var _ server.DataUploads = (*Backend)(nil)

const (
	// dropRefTTL is how long a drop waits for its content to start: Rex
	// abandons a drop with no stream open for a minute.
	dropRefTTL = time.Minute
	// maxDropSize is the most content one drop copies to this machine.
	maxDropSize = 256 << 20
)

// A pendingDrop is the item a viewer asked for with send, until its
// content arrives on the drop: ref.
type pendingDrop struct {
	session, block, sock string
	title                string // the name the viewer shows
	gen                  uint64 // the block's drop it belongs to
	expires              time.Time
}

// dropTable holds the drops waiting for content, by ref, and counts each
// block's drops so a newer one replaces an older one.
type dropTable struct {
	mu      sync.Mutex
	pending map[string]pendingDrop
	gens    map[string]uint64
}

// add makes a ref for the newest drop on d.block.
func (t *dropTable) add(d pendingDrop) string {
	var raw [16]byte
	rand.Read(raw[:])
	ref := "drop:" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw[:])
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pending == nil {
		t.pending, t.gens = map[string]pendingDrop{}, map[string]uint64{}
	}
	now := time.Now()
	for r, p := range t.pending {
		if now.After(p.expires) {
			delete(t.pending, r)
		}
	}
	t.gens[d.block]++
	d.gen, d.expires = t.gens[d.block], now.Add(dropRefTTL)
	t.pending[ref] = d
	return ref
}

// replace starts a drop that needs no content, so that one waiting on
// block shows nothing.
func (t *dropTable) replace(block string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gens == nil {
		t.gens = map[string]uint64{}
	}
	t.gens[block]++
}

// take removes and returns the drop of ref on block in session: a ref opens
// once.
func (t *dropTable) take(ref, session, block string) (pendingDrop, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	d, ok := t.pending[ref]
	if !ok || d.session != session || d.block != block || time.Now().After(d.expires) {
		return pendingDrop{}, false
	}
	delete(t.pending, ref)
	return d, true
}

// current reports whether d is still its block's newest drop.
func (t *dropTable) current(d pendingDrop) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.gens[d.block] == d.gen
}

// dataTitle is the name Rex's viewer shows for dropped data with none of
// its own.
func dataTitle(mime string) string {
	if viewer.IsText(mime) {
		return "Dropped text"
	}
	return "Dropped data"
}

// ViewerDrop shows the first item dropped on a viewer, as Rex 1.1.0-preview.2's
// viewer did: a file or folder in place from a path on this machine, data
// from its inline content, and otherwise the content the client copies to
// the drop: ref it answers with in send.
func (b *Backend) ViewerDrop(ctx context.Context, _ *server.Client, t backend.BlockTarget, p *backend.ViewerDropParams) (*backend.ViewerDropResult, error) {
	sock, err := b.viewerControl(ctx, t)
	if err != nil {
		return nil, err
	}
	data, err := dropData(p.Items)
	if err != nil {
		return nil, err
	}
	if len(p.Items) == 0 {
		return nil, rex.NewError(rex.CodeRefused, "nothing was dropped", 403)
	}
	it := p.Items[0]
	name, path := backend.Val(it.Name), backend.Val(it.Path)
	send := func(title string) *backend.ViewerDropResult {
		ref := b.drops.add(pendingDrop{session: t.SessionID, block: t.BlockID, sock: sock, title: title})
		return &backend.ViewerDropResult{Send: []backend.Send{{Item: 0, Ref: ref}}}
	}
	var item viewer.Item
	switch it.Kind {
	case "directory":
		if st, err := os.Stat(path); err != nil || !filepath.IsAbs(path) || !st.IsDir() {
			return nil, rex.NewError(rex.CodeRefused, fmt.Sprintf("cannot show %s: a folder from another machine cannot be shown", cmp.Or(name, "Dropped folder")), 403)
		}
		item = viewer.Item{Kind: "directory", Name: name, Path: path}
	case "file":
		// A file is copied unless it is here, whatever data it carries.
		if st, err := os.Stat(path); err != nil || !filepath.IsAbs(path) || !st.Mode().IsRegular() {
			return send(cmp.Or(name, "Dropped file")), nil
		}
		item = viewer.Item{Kind: "file", Name: name, Path: path}
	default: // data, and any kind Rex does not know
		title := cmp.Or(name, dataTitle(backend.Val(it.Mime)))
		if it.Data == nil {
			return send(title), nil
		}
		kept, err := keepDrop(viewer.DropDir(sock), title, strings.NewReader(string(data[0])))
		if err != nil {
			return nil, rex.NewError(rex.CodeInternal, "keeping the dropped content: "+err.Error(), 500)
		}
		item = viewer.Item{Kind: "file", Name: title, Path: kept}
	}
	b.drops.replace(t.BlockID)
	if _, err := sendViewer(ctx, sock, []viewer.Item{item}, 0); err != nil {
		return nil, err
	}
	return &backend.ViewerDropResult{}, nil
}

// dropData decodes the inline content of items, failing as Rex 1.1.0-preview.2
// did on content that is not base64.
func dropData(items []backend.TerminalDropParamsItem) ([][]byte, error) {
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

// keepDrop copies dropped content into dir, which the viewer removes when it
// closes, in a file with the extension of title, and returns its path.
func keepDrop(dir, title string, r io.Reader) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "drop-*"+filepath.Ext(title))
	if err != nil {
		return "", err
	}
	n, err := io.Copy(f, io.LimitReader(r, maxDropSize+1))
	if err == nil && n > maxDropSize {
		err = errTooBig
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

var (
	errTooBig    = fmt.Errorf("the drop holds more than %d bytes", maxDropSize)
	errAbandoned = errors.New("the client left the drop")
)

// DataUpload serves the drop: refs a viewer answered a drop with: the
// client sends the item as a tar with one file, and the viewer shows it.
// As Rex 1.1.0-preview.2 did, data.connect gives a ticket for any drop:
// ref, and a ref no drop is waiting on ends its stream as unavailable.
func (b *Backend) DataUpload(ctx context.Context, _ *server.Client, r server.DataRequest) (func(context.Context, *server.UploadStream), error) {
	if !strings.HasPrefix(r.DataRefID, "drop:") {
		return nil, nil
	}
	d, ok := b.drops.take(r.DataRefID, r.SessionID, r.BlockID)
	if !ok {
		return func(_ context.Context, st *server.UploadStream) {
			st.Close(rex.CloseProviderUnavailable, "data provider unavailable")
		}, nil
	}
	return func(ctx context.Context, st *server.UploadStream) {
		code, reason := b.receiveDrop(ctx, st, d)
		st.Close(code, reason)
	}, nil
}

// receiveDrop takes the item of drop d from st and shows it, and returns
// the code to end the stream with.
func (b *Backend) receiveDrop(ctx context.Context, st *server.UploadStream, d pendingDrop) (int, string) {
	if err := st.EndOutput(ctx); err != nil {
		return rex.CloseProviderFailed, ""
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
	broke := func() (int, string) { return rex.ClosePolicy, "data stream broke a rule" }

	// tar.Reader reads exactly what each header and file needs, so cr counts
	// where the file's content ends.
	cr := &countingReader{r: pr}
	tr := tar.NewReader(cr)
	hdr, err := tr.Next()
	if errors.Is(err, errAbandoned) {
		return rex.CloseProviderCanceled, ""
	}
	if err != nil || (hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA) { //nolint:staticcheck // old tars use TypeRegA
		return broke()
	}
	path, err := keepDrop(viewer.DropDir(d.sock), d.title, tr)
	switch {
	case errors.Is(err, errAbandoned):
		return rex.CloseProviderCanceled, ""
	case errors.Is(err, io.ErrUnexpectedEOF):
		return broke()
	case err != nil:
		return rex.CloseProviderFailed, ""
	}
	shown := false
	defer func() {
		if !shown {
			os.Remove(path)
		}
	}()
	// One top-level entry: the file's padding, then the end marker of two
	// zero blocks. A tar.Reader would also take a tar cut short after it.
	rest := make([]byte, (512-cr.n%512)%512+1024)
	if _, err := io.ReadFull(cr, rest); err != nil {
		if errors.Is(err, errAbandoned) {
			return rex.CloseProviderCanceled, ""
		}
		return broke()
	}
	if strings.Trim(string(rest), "\x00") != "" {
		return broke()
	}
	if _, err := io.Copy(io.Discard, pr); err != nil {
		return rex.CloseProviderCanceled, ""
	}
	if !b.drops.current(d) {
		return rex.CloseProviderCanceled, "data provider canceled"
	}
	if _, err := sendViewer(ctx, d.sock, []viewer.Item{{Kind: "file", Name: d.title, Path: path}}, 0); err != nil {
		return rex.CloseProviderFailed, ""
	}
	shown = true
	return rex.CloseNormal, ""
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
