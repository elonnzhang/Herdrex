package viewer

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A request longer than the limit is refused with bad_request instead of
// being decoded without bound.
func TestListenControlRejectsOversizedRequest(t *testing.T) {
	// Not t.TempDir: socket paths must stay under 104 bytes on macOS.
	dir, err := os.MkdirTemp("", "hxv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "v.sock")
	stop, err := ListenControl(sock,
		func(items []Item, index int) (bool, error) { return false, nil },
		func(method string, args json.RawMessage) (any, func(), error) { return nil, nil, nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	payload := `{"method":"filter","args":{"text":"` + strings.Repeat("a", maxControlRequest) + `"}}` + "\n"
	written := make(chan struct{})
	go func() {
		defer close(written)
		conn.Write([]byte(payload))
	}()
	var r reply
	if err := json.NewDecoder(conn).Decode(&r); err != nil {
		t.Fatalf("decoding reply: %v", err)
	}
	if r.ErrorCode != "bad_request" || !strings.Contains(r.Error, "too large") {
		t.Fatalf("reply = %+v, want bad_request for an oversized request", r)
	}
	select {
	case <-written:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not finish after the server refused the request")
	}
}

// Control requests are handled at most maxControlConns at once: requests over
// the cap wait until a handler finishes, so they cannot pile up goroutines and
// descriptors without bound.
func TestControlConcurrencyLimit(t *testing.T) {
	dir, err := os.MkdirTemp("", "hxv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "v.sock")
	started := make(chan struct{}, maxControlConns+2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseAll()
	var active, peak atomic.Int32
	stop, err := ListenControl(sock,
		func([]Item, int) (bool, error) { return false, nil },
		func(method string, args json.RawMessage) (any, func(), error) {
			n := active.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			started <- struct{}{}
			<-release
			active.Add(-1)
			return nil, nil, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	const total = maxControlConns + 2
	results := make(chan error, total)
	request := func() {
		conn, err := net.Dial("unix", sock)
		if err != nil {
			results <- err
			return
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			results <- err
			return
		}
		if _, err := conn.Write([]byte(`{"method":"filter","args":{"text":"a"}}` + "\n")); err != nil {
			results <- err
			return
		}
		var r reply
		if err := json.NewDecoder(conn).Decode(&r); err != nil {
			results <- err
			return
		}
		if r.Error != "" {
			results <- errors.New(r.Error)
			return
		}
		results <- nil
	}
	for range total {
		go request()
	}
	// The first batch fills every slot.
	for range maxControlConns {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("the control handlers did not start")
		}
	}
	// The rest wait for a slot instead of starting handlers of their own.
	select {
	case <-started:
		t.Fatal("more than maxControlConns control handlers ran at once")
	case <-time.After(200 * time.Millisecond):
	}
	releaseAll()
	for range total {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("a control request failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a control request did not finish after slots freed")
		}
	}
	if got := peak.Load(); got != maxControlConns {
		t.Errorf("peak concurrent handlers = %d, want %d", got, maxControlConns)
	}
}

// done stops the accept loop even when every handler slot is busy.
func TestControlStopWhileBusy(t *testing.T) {
	dir, err := os.MkdirTemp("", "hxv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "v.sock"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	started := make(chan struct{}, maxControlConns)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	go func() {
		defer close(stopped)
		serveControl(ln, done,
			func([]Item, int) (bool, error) { return false, nil },
			func(string, json.RawMessage) (any, func(), error) {
				started <- struct{}{}
				<-release
				return nil, nil, nil
			})
	}()
	defer func() {
		releaseAll()
		ln.Close()
	}()

	var wg sync.WaitGroup
	for range maxControlConns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := net.Dial("unix", ln.Addr().String())
			if err != nil {
				return
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			conn.Write([]byte(`{"method":"filter","args":{"text":"a"}}` + "\n"))
			var r reply
			json.NewDecoder(conn).Decode(&r)
		}()
	}
	for range maxControlConns {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("the control handlers did not start")
		}
	}
	close(done)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("serveControl did not stop after done while handlers were busy")
	}
	releaseAll()
	wg.Wait()
}

// A listener that keeps returning errors backs off instead of spinning.
type errListener struct {
	calls atomic.Int64
	first chan struct{}
	once  sync.Once
}

func (l *errListener) Accept() (net.Conn, error) {
	l.calls.Add(1)
	l.once.Do(func() { close(l.first) })
	return nil, errors.New("accept: too many open files")
}
func (l *errListener) Close() error { return nil }
func (l *errListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "errlistener", Net: "unix"}
}

func TestAcceptErrorBackoff(t *testing.T) {
	l := &errListener{first: make(chan struct{})}
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		serveControl(l, done, func([]Item, int) (bool, error) { return false, nil }, nil)
	}()
	select {
	case <-l.first:
	case <-time.After(time.Second):
		t.Fatal("serveControl never called Accept")
	}
	time.Sleep(100 * time.Millisecond)
	close(done)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("serveControl did not stop after done")
	}
	if n := l.calls.Load(); n < 2 || n > 30 {
		t.Fatalf("Accept called %d times in 100ms of errors, want backoff", n)
	}
}
