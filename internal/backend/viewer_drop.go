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
	// maxViewerDrops is the most drops one server waits for content on: each
	// keeps a copy in its viewer's folder until its stream comes.
	maxViewerDrops = 64
)

// A pendingDrop is the item a viewer asked for with send, until its
// content arrives on the drop: ref.
type pendingDrop struct {
	session, block, sock string
	title                string // the name the viewer shows
	gen                  uint64 // the block's drop it belongs to
	expires              time.Time
}

// dropTable holds the drops waiting for content, by ref, counts each block's
// drops so a newer one replaces an older one, and keeps track of the copy
// each viewer shows so a new drop can remove the old one.
type dropTable struct {
	mu      sync.Mutex
	pending map[string]pendingDrop
	gens    map[string]uint64
	// locks are the per-viewer locks held while a drop goes to the viewer at
	// sock, so drops on a block take turns: an older one whose content came
	// late never shows after a newer one, while another viewer's drops go on.
	locks map[string]*sockLock
	// copies is the copy each viewer at sock shows, if it shows one kept in
	// its drop folder.
	copies map[string]string
}

// A sockLock serializes the drops sent to one viewer's control socket.
type sockLock struct {
	mu   sync.Mutex
	refs int
}

// lockSock takes the lock of the viewer at sock and returns its unlock.
func (t *dropTable) lockSock(sock string) func() {
	t.mu.Lock()
	if t.locks == nil {
		t.locks = map[string]*sockLock{}
	}
	l := t.locks[sock]
	if l == nil {
		l = &sockLock{}
		t.locks[sock] = l
	}
	l.refs++
	t.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		t.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(t.locks, sock)
		}
		t.mu.Unlock()
	}
}

// setCopy records path as the copy the viewer at sock shows and removes the
// copy it showed before. An empty path records none, as when the drop shows
// a file from this machine in place. It is called with the viewer's lock held.
func (t *dropTable) setCopy(sock, path string) {
	t.mu.Lock()
	old := t.copies[sock]
	if path == "" {
		delete(t.copies, sock)
	} else {
		if t.copies == nil {
			t.copies = map[string]string{}
		}
		t.copies[sock] = path
	}
	if len(t.copies) > maxViewerDrops {
		for s, p := range t.copies {
			if s == sock {
				continue
			}
			if _, err := os.Lstat(p); err != nil {
				delete(t.copies, s)
			}
		}
	}
	t.mu.Unlock()
	if old != "" && old != path {
		forgetCopy(old)
	}
}

// add makes a ref for the newest drop on d.block.
func (t *dropTable) add(d pendingDrop) (string, error) {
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
	if len(t.pending) >= maxViewerDrops {
		return "", rex.NewError(rex.CodeTooLarge, fmt.Sprintf("%d refs are already waiting for content", maxViewerDrops), 413)
	}
	t.gens[d.block]++
	d.gen, d.expires = t.gens[d.block], now.Add(dropRefTTL)
	t.pending[ref] = d
	return ref, nil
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

// withCurrent runs f if d is still its block's newest drop, so its content
// only shows while it is what the drop shows. It reports whether f ran.
func (t *dropTable) withCurrent(d pendingDrop, f func() error) (bool, error) {
	unlock := t.lockSock(d.sock)
	defer unlock()
	if !t.current(d) {
		return false, nil
	}
	return true, f()
}

// withCurrentCopy runs f if d is still its block's newest drop and, when f
// succeeds, makes path the viewer's copy, removing the copy it showed before.
// It reports whether f ran.
func (t *dropTable) withCurrentCopy(d pendingDrop, path string, f func() error) (bool, error) {
	unlock := t.lockSock(d.sock)
	defer unlock()
	if !t.current(d) {
		return false, nil
	}
	if err := f(); err != nil {
		return true, err
	}
	t.setCopy(d.sock, path)
	return true, nil
}

// showNew makes items the block's newest drop and sends them, so a drop still
// waiting on the block shows nothing. kept is the copy the items show, or ""
// when they show something in place; showing them makes the viewer's earlier
// copy obsolete.
func (t *dropTable) showNew(ctx context.Context, block, sock string, items []viewer.Item, kept string) error {
	unlock := t.lockSock(sock)
	defer unlock()
	t.replace(block)
	if _, err := sendViewer(ctx, sock, items, 0); err != nil {
		return err
	}
	t.setCopy(sock, kept)
	return nil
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
	send := func(title string) (*ViewerDropResult, error) {
		ref, err := v.drops.add(pendingDrop{session: t.SessionID, block: t.BlockID, sock: sock, title: title})
		if err != nil {
			return nil, err
		}
		return &ViewerDropResult{Send: []Send{{Item: 0, Ref: ref}}}, nil
	}
	var item viewer.Item
	kept := "" // the copy of content dropped inline, which the viewer shows
	switch it.Kind {
	case "directory":
		if st, err := os.Stat(path); err != nil || !filepath.IsAbs(path) || !st.IsDir() {
			return nil, rex.NewError(rex.CodeRefused, fmt.Sprintf("cannot show %s: a folder from another machine cannot be shown", cmp.Or(name, "Dropped folder")), 403)
		}
		item = viewer.Item{Kind: "directory", Name: name, Path: path}
	case "file":
		// A file is copied unless it is here, whatever data it carries.
		if st, err := os.Stat(path); err != nil || !filepath.IsAbs(path) || !st.Mode().IsRegular() {
			return send(cmp.Or(name, "Dropped file"))
		}
		item = viewer.Item{Kind: "file", Name: name, Path: path}
	default: // data, and any kind Rex does not know
		title := cmp.Or(name, dataTitle(Val(it.Mime)))
		if it.Data == nil {
			return send(title)
		}
		var err error
		kept, err = keepDrop(viewer.DropDir(sock), title, strings.NewReader(string(data[0])))
		if err != nil {
			return nil, rex.NewError(rex.CodeInternal, "keeping the dropped content: "+err.Error(), 500)
		}
		item = viewer.Item{Kind: "file", Name: title, Path: kept}
	}
	if err := v.drops.showNew(ctx, t.BlockID, sock, []viewer.Item{item}, kept); err != nil {
		// Nobody will show the copy, so it goes with the drop.
		if kept != "" {
			forgetCopy(kept)
		}
		return nil, err
	}
	return &ViewerDropResult{}, nil
}

// forgetCopy removes a copy a drop kept. The viewer's folder stays for its
// other drops and the viewer itself, which removes it when it closes; a
// viewer that went before its drop leaves an empty folder for sweepViewerDir.
func forgetCopy(path string) {
	if path != "" {
		os.Remove(path)
	}
}

// tempExt is the extension a copy of dropped content keeps: the one a viewer
// reads a format from, when it is a short run of letters and digits, and
// otherwise none, since the name comes from the client.
func tempExt(title string) string {
	ext := filepath.Ext(title)
	if len(ext) < 2 || len(ext) > 11 {
		return ""
	}
	for _, r := range ext[1:] {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return ""
		}
	}
	return ext
}

// keepDrop copies dropped content into dir, which the viewer removes when it
// closes, in a file with the extension of title, and returns its path.
func keepDrop(dir, title string, r io.Reader) (string, error) {
	return keepDropWith(dir, title, r, os.CreateTemp)
}

// keepDropWith is keepDrop with createTemp making the new file, so a test can
// hold one drop between making its folder and making its copy.
func keepDropWith(dir, title string, r io.Reader, createTemp func(dir, pattern string) (*os.File, error)) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := createTemp(dir, "drop-*"+tempExt(title))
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
		forgetCopy(f.Name())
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
	dir := viewer.DropDir(d.sock)
	path, code, reason := keepDropFrom(ctx, st, dir, d.title)
	if path == "" {
		return code, reason
	}
	shown, err := v.drops.withCurrentCopy(d, path, func() error {
		_, err := sendViewer(ctx, d.sock, []viewer.Item{{Kind: "file", Name: d.title, Path: path}}, 0)
		return err
	})
	if !shown {
		forgetCopy(path)
		return rex.CloseProviderCanceled, "data provider canceled"
	}
	if err != nil {
		forgetCopy(path)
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
	f, err := os.CreateTemp(dir, "drop-*"+tempExt(title))
	if err != nil {
		return "", rex.CloseProviderFailed, ""
	}
	code, reason, ok := common.ReadDropTar(ctx, st, common.LimitWriter(f, maxDropSize))
	if cerr := f.Close(); ok && cerr != nil {
		ok, code, reason = false, rex.CloseProviderFailed, ""
	}
	if !ok {
		forgetCopy(f.Name())
		return "", code, reason
	}
	return f.Name(), rex.CloseNormal, ""
}
