package backend

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base32"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend/common"
	"github.com/elonnzhang/herdrex/internal/viewer"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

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
func (v *Viewers) ViewerDrop(ctx context.Context, _ *server.Client, t BlockTarget, p *ViewerDropParams) (*ViewerDropResult, error) {
	sock, err := v.host.ViewerSocket(ctx, t)
	if err != nil {
		return nil, err
	}
	data, err := common.DropData(p.Items)
	if err != nil {
		return nil, err
	}
	if len(p.Items) == 0 {
		return nil, rex.NewError(rex.CodeRefused, "nothing was dropped", 403)
	}
	it := p.Items[0]
	name, path := Val(it.Name), Val(it.Path)
	send := func(title string) *ViewerDropResult {
		ref := v.drops.add(pendingDrop{session: t.SessionID, block: t.BlockID, sock: sock, title: title})
		return &ViewerDropResult{Send: []Send{{Item: 0, Ref: ref}}}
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
		title := cmp.Or(name, dataTitle(Val(it.Mime)))
		if it.Data == nil {
			return send(title), nil
		}
		kept, err := keepDrop(viewer.DropDir(sock), title, strings.NewReader(string(data[0])))
		if err != nil {
			return nil, rex.NewError(rex.CodeInternal, "keeping the dropped content: "+err.Error(), 500)
		}
		item = viewer.Item{Kind: "file", Name: title, Path: kept}
	}
	v.drops.replace(t.BlockID)
	if _, err := sendViewer(ctx, sock, []viewer.Item{item}, 0); err != nil {
		return nil, err
	}
	return &ViewerDropResult{}, nil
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
		err = common.ErrTooBig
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

// ViewerDropUpload serves the drop: refs a viewer answered a drop with:
// the client sends the item as a tar with one file, and the viewer shows
// it. It reports false for a ref no viewer drop made. Common.DataUpload
// asks it for the refs that are not a terminal's.
func (v *Viewers) ViewerDropUpload(_ context.Context, _ *server.Client, r server.DataRequest) (func(context.Context, *server.UploadStream), bool) {
	d, ok := v.drops.take(r.DataRefID, r.SessionID, r.BlockID)
	if !ok {
		return nil, false
	}
	return func(ctx context.Context, st *server.UploadStream) {
		code, reason := v.receiveDrop(ctx, st, d)
		st.Close(code, reason)
	}, true
}

// receiveDrop takes the item of drop d from st and shows it, and returns
// the code to end the stream with.
func (v *Viewers) receiveDrop(ctx context.Context, st *server.UploadStream, d pendingDrop) (int, string) {
	path, code, reason := keepDropFrom(ctx, st, viewer.DropDir(d.sock), d.title)
	if path == "" {
		return code, reason
	}
	if !v.drops.current(d) {
		os.Remove(path)
		return rex.CloseProviderCanceled, "data provider canceled"
	}
	if _, err := sendViewer(ctx, d.sock, []viewer.Item{{Kind: "file", Name: d.title, Path: path}}, 0); err != nil {
		os.Remove(path)
		return rex.CloseProviderFailed, ""
	}
	return rex.CloseNormal, ""
}

// keepDropFrom reads the tar of one file from st into a new file in dir,
// with the extension of title, and returns its path, or "" and the code to
// end the stream with.
func keepDropFrom(ctx context.Context, st *server.UploadStream, dir, title string) (path string, code int, reason string) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", rex.CloseProviderFailed, ""
	}
	f, err := os.CreateTemp(dir, "drop-*"+filepath.Ext(title))
	if err != nil {
		return "", rex.CloseProviderFailed, ""
	}
	code, reason, ok := common.ReadDropTar(ctx, st, common.LimitWriter(f, maxDropSize))
	if cerr := f.Close(); ok && cerr != nil {
		ok, code, reason = false, rex.CloseProviderFailed, ""
	}
	if !ok {
		os.Remove(f.Name())
		return "", code, reason
	}
	return f.Name(), rex.CloseNormal, ""
}
