package hc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClientRPCAndConstraints(t *testing.T) {
	fs, err := NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	fs.AddMachine(Machine{Name: "gpu", Connected: true})

	c := NewSocketClient(fs.Socket())
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	h, err := c.Hello(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.Core.ID != fs.CoreID() || !h.HasFeature("resize_notifications") {
		t.Fatalf("unexpected hello: %+v", h)
	}

	// Slashes in --name must be rejected just like real hc.
	if _, err := c.Run(ctx, RunParams{Name: "projA/shell", NoParent: true}); err == nil {
		t.Fatal("expected slash in name to fail")
	}

	r1, err := c.Run(ctx, RunParams{Name: "worker", CWD: "/srv/app", NoParent: true, Labels: map[string]string{"rex.session": "app"}})
	if err != nil {
		t.Fatal(err)
	}
	// Duplicate live name must fail with name_taken.
	if _, err := c.Run(ctx, RunParams{Name: "worker", NoParent: true}); err == nil {
		t.Fatal("expected duplicate live name to fail")
	}

	// Remote terminal run.
	r2, err := c.Run(ctx, RunParams{On: "gpu", CWD: "/data/train", NoParent: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(r2.Address, "gpu/") {
		t.Fatalf("remote address = %q, want gpu/ prefix", r2.Address)
	}

	// Labels and Put.
	if err := c.SetLabels(ctx, r1.Address, "rex.label=main"); err != nil {
		t.Fatal(err)
	}
	got, err := c.Get(ctx, r1.Address)
	if err != nil {
		t.Fatal(err)
	}
	if got.Labels["rex.label"] != "main" {
		t.Fatalf("labels = %+v", got.Labels)
	}
	path, err := c.Put(ctx, r2.Address, "img.png", []byte("PNGDATA"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(path, "/remote/gpu/") {
		t.Fatalf("remote put path = %q", path)
	}
	if !bytes.Equal(fs.PutFiles()[r2.Address+":img.png"], []byte("PNGDATA")) {
		t.Fatal("put file bytes mismatch")
	}

	// Docs CAS round-trip.
	d0, err := c.DocGet(ctx, "herdrex", "")
	if err != nil || d0.Version != 0 {
		t.Fatalf("DocGet initial = %+v, %v", d0, err)
	}
	d1, err := c.DocSet(ctx, DocSetParams{Name: "herdrex", Version: 0, Value: map[string]int{"x": 1}})
	if err != nil || d1.Version != 1 {
		t.Fatalf("DocSet = %+v, %v", d1, err)
	}
	if _, err := c.DocSet(ctx, DocSetParams{Name: "herdrex", Version: 0, Value: map[string]int{"x": 2}}); err == nil {
		t.Fatal("expected stale DocSet version to fail")
	}
}

func TestAttachEarlyPaintCreditAndSubscribe(t *testing.T) {
	fs, err := NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	// Verify frames arriving on channel N BEFORE channel 0 RPC reply are buffered, never dropped.
	fs.EarlyPaintBeforeReply = true

	addr := fs.AddTerminal(Terminal{CWD: "/tmp/demo"})
	fs.SetHistory(addr, []string{"hist-1", "hist-2"})
	fs.SetScreen(addr, []byte("FIRST-PAINT"))

	c := NewSocketClient(fs.Socket())
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sub, err := c.Subscribe(ctx, SubscribeParams{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	st, err := c.Attach(ctx, AttachParams{
		Terminal:            addr,
		Cols:                100,
		Rows:                30,
		ResizeNotifications: true,
		History:             10,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ev1, err := st.Next(ctx)
	if err != nil || ev1.Kind != KindResize || ev1.Cols != 100 || ev1.Rows != 30 {
		t.Fatalf("ev1 = %+v, err=%v", ev1, err)
	}
	ev2, err := st.Next(ctx)
	if err != nil || ev2.Kind != KindData || !strings.Contains(string(ev2.Data), "hist-1") || !strings.Contains(string(ev2.Data), "FIRST-PAINT") {
		t.Fatalf("ev2 = %+v, err=%v", ev2, err)
	}

	// Send > 2 MiB output to verify credit replenishment runs automatically.
	chunk := bytes.Repeat([]byte("A"), 128<<10)
	go func() {
		for range 18 {
			fs.WriteOutput(addr, chunk)
		}
	}()
	total := 0
	for total < 18*(128<<10) {
		ev, err := st.Next(ctx)
		if err != nil {
			t.Fatalf("Next during large stream: %v", err)
		}
		if ev.Kind == KindData {
			total += len(ev.Data)
		}
	}
	if !DrainUntil(time.Second, func() bool { return fs.TotalCredits(addr) > int64(initialCredit) }) {
		t.Fatalf("expected credit replenishment > %d, got %d", initialCredit, fs.TotalCredits(addr))
	}

	// Interactive input & resize.
	if err := st.WriteData([]byte("echo hi\r")); err != nil {
		t.Fatal(err)
	}
	if !DrainUntil(time.Second, func() bool { return string(fs.Input(addr)) == "echo hi\r" }) {
		t.Fatalf("input = %q", string(fs.Input(addr)))
	}

	// Subscribe receives events when a new terminal appears.
	addr2 := fs.AddTerminal(Terminal{CWD: "/tmp/demo"})
	ev, err := sub.Next(ctx)
	if err != nil || ev.Terminal != addr2 {
		t.Fatalf("sub.Next = %+v, %v (want terminal %s)", ev, err, addr2)
	}
}

func TestDialConnRejectsOversizedHelloLine(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c2.Close()
	go func() {
		buf := make([]byte, 512)
		_, _ = c2.Read(buf)
		chunk := bytes.Repeat([]byte("x"), 64<<10)
		for range (maxHelloLine / len(chunk)) + 2 {
			if _, err := c2.Write(chunk); err != nil {
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := DialConn(ctx, func(context.Context) (io.ReadWriteCloser, error) { return c1, nil })
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("DialConn oversized hello: err=%v, want ErrFrameTooLarge", err)
	}
}

func TestConnIgnoresUnsolicitedAndClosedChannelFrames(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c2.Close()
	go func() {
		buf := make([]byte, 512)
		_, _ = c2.Read(buf)
		_, _ = c2.Write([]byte(`{"jsonrpc":"2.0","id":0,"result":{"core":{"id":"c1"}}}` + "\n"))
		// Unsolicited frame on channel 99 when opening == 0 must not allocate a slot.
		_ = WriteFrame(c2, Frame{Channel: 99, Kind: KindData, Payload: []byte("noise")})
		// Keep reading until closed.
		_, _ = io.Copy(io.Discard, c2)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := DialConn(ctx, func(context.Context) (io.ReadWriteCloser, error) { return c1, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Claim and immediately release channel 5, then verify frames on channel 5 are ignored.
	if _, err := conn.claimSlot(5); err != nil {
		t.Fatal(err)
	}
	conn.releaseSlot(5)
	_ = WriteFrame(c2, Frame{Channel: 5, Kind: KindData, Payload: []byte("late")})
	_ = WriteFrame(c2, Frame{Channel: 5, Kind: KindClose})

	time.Sleep(50 * time.Millisecond)
	conn.mu.Lock()
	nStreams := len(conn.streams)
	_, stillTombstoned := conn.closedCh[5]
	conn.mu.Unlock()
	if nStreams != 0 {
		t.Fatalf("expected 0 leaked stream slots, got %d", nStreams)
	}
	if stillTombstoned {
		t.Fatal("expected KindClose to clear channel 5 tombstone")
	}
}

func TestCommandDialerCloseWhileReading(t *testing.T) {
	// Spawn a real blocking script (`exec cat`) via CommandDialer and verify
	// Read stays blocked until Close() is called, then unblocks cleanly under -race.
	script := filepath.Join(t.TempDir(), "fake-hc.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec cat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := CommandDialer(script, "")
	rwc, err := d(context.Background())
	if err != nil {
		t.Fatalf("CommandDialer: %v", err)
	}
	readDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 16)
		_, rerr := rwc.Read(buf)
		readDone <- rerr
	}()
	select {
	case rerr := <-readDone:
		t.Fatalf("cmdPipe Read returned prematurely before Close: %v", rerr)
	case <-time.After(60 * time.Millisecond):
	}
	_ = rwc.Close()
	select {
	case <-readDone:
	case <-time.After(3 * time.Second):
		t.Fatal("cmdPipe Read did not unblock on Close")
	}
}

func TestEventStreamLargeLineCreditReplenishment(t *testing.T) {
	cSide, sSide := net.Pipe()
	defer cSide.Close()
	defer sSide.Close()

	// Construct a single JSON event line larger than initialCredit (1 MiB).
	bigPad := strings.Repeat("x", (1<<20)+(512<<10))
	rawLine := []byte(`{"seq":42,"event":"terminal.output","data":"` + bigPad + `"}` + "\n")

	serverErr := make(chan error, 1)
	go func() {
		defer sSide.Close()
		br := bufio.NewReader(sSide)
		if _, err := br.ReadString('\n'); err != nil {
			serverErr <- err
			return
		}
		if _, err := sSide.Write([]byte(`{"jsonrpc":"2.0","id":0,"result":{"core":{"id":"c1"}}}` + "\n")); err != nil {
			serverErr <- err
			return
		}
		// Read events.subscribe RPC on channel 0.
		f, err := ReadFrame(br)
		if err != nil {
			serverErr <- err
			return
		}
		var req rpcRequest
		if err := json.Unmarshal(f.Payload, &req); err != nil {
			serverErr <- err
			return
		}
		reply, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  map[string]any{"channel": 7, "seq": 1},
		})
		if err := WriteFrame(sSide, Frame{Channel: 0, Kind: KindData, Payload: reply}); err != nil {
			serverErr <- err
			return
		}
		// Expect initial KindCredit(1 MiB) before streaming, then enforce credit strictly.
		credit := int(0)
		creditCh := make(chan uint32, 16)
		go func() {
			for {
				cf, cerr := ReadFrame(br)
				if cerr != nil {
					close(creditCh)
					return
				}
				if cf.Channel == 7 && cf.Kind == KindCredit {
					if g, ok := DecodeCredit(cf.Payload); ok {
						creditCh <- g
					}
				}
			}
		}()
		if g, ok := <-creditCh; ok {
			credit += int(g)
		}
		const chunk = 64 << 10
		for off := 0; off < len(rawLine); {
			for credit == 0 {
				g, ok := <-creditCh
				if !ok {
					serverErr <- io.ErrClosedPipe
					return
				}
				credit += int(g)
			}
			n := min(chunk, len(rawLine)-off, credit)
			if err := WriteFrame(sSide, Frame{Channel: 7, Kind: KindData, Payload: rawLine[off : off+n]}); err != nil {
				serverErr <- err
				return
			}
			off += n
			credit -= n
		}
		serverErr <- nil
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := DialConn(ctx, func(context.Context) (io.ReadWriteCloser, error) { return cSide, nil })
	if err != nil {
		t.Fatalf("DialConn: %v", err)
	}
	defer conn.Close()

	c := &Client{Dial: func(context.Context) (io.ReadWriteCloser, error) { return nil, errors.New("unused") }, conn: conn}
	sub, err := c.Subscribe(ctx, SubscribeParams{})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()

	ev, err := sub.Next(ctx)
	if err != nil {
		t.Fatalf("EventStream.Next deadlocked/failed on >1MiB line: %v", err)
	}
	if ev.Seq != 42 || ev.Event != "terminal.output" {
		t.Fatalf("unexpected event: seq=%d event=%q", ev.Seq, ev.Event)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("server error: %v", err)
	}
}

func TestStreamSlotCoalescesSmallDataChunks(t *testing.T) {
	s := newStreamSlot()
	chunk := bytes.Repeat([]byte("a"), 64)
	const count = 6000 // > maxSlotFrames (4096), total 384 KiB << maxSlotBytes (4 MiB)
	for range count {
		s.push(Frame{Channel: 1, Kind: KindData, Payload: chunk})
	}
	s.push(Frame{Channel: 1, Kind: KindClose})

	ctx := context.Background()
	total := 0
	for {
		f, err := s.pop(ctx)
		if err != nil {
			t.Fatalf("unexpected error after %d bytes: %v", total, err)
		}
		if f.Kind == KindClose {
			break
		}
		total += len(f.Payload)
	}
	if want := count * len(chunk); total != want {
		t.Fatalf("got %d bytes, want %d", total, want)
	}
}

func TestClientPingReconnectsDeadCachedConn(t *testing.T) {
	fs, err := NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()

	c := NewSocketClient(fs.Socket())
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	h1, err := c.Ping(ctx)
	if err != nil || h1.Core.ID == "" {
		t.Fatalf("first Ping: %+v, %v", h1, err)
	}
	// Close the underlying cached transport directly to simulate silent drop.
	c.mu.Lock()
	old := c.conn
	c.mu.Unlock()
	_ = old.Close()

	h2, err := c.Ping(ctx)
	if err != nil || h2.Core.ID != h1.Core.ID {
		t.Fatalf("second Ping after drop: %+v, %v", h2, err)
	}
}

func TestClientMachineExec(t *testing.T) {
	fs, err := NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	fs.AddMachine(Machine{Name: "vps", Connected: true})

	c := NewSocketClient(fs.Socket())
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Argv with binary/NUL stdout on remote machine.
	res, err := c.Exec(ctx, ExecParams{
		On:   "vps",
		Argv: []string{"/bin/sh", "-c", `printf 'a\0b'`},
	})
	if err != nil {
		t.Fatalf("Exec argv: %v", err)
	}
	if res.Code == nil || *res.Code != 0 || !bytes.Equal(res.Stdout, []byte{'a', 0, 'b'}) || res.Truncated || res.TimedOut {
		t.Fatalf("unexpected argv result: %+v stdout=%x", res, res.Stdout)
	}

	// Line with CWD, Env, base64 Input, stderr, and non-zero exit code.
	workDir := t.TempDir()
	realWorkDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		realWorkDir = workDir
	}
	res2, err := c.Exec(ctx, ExecParams{
		Line:  `printf '%s|%s|' "$PWD" "$FOO"; cat; printf 'err-msg' >&2; exit 7`,
		CWD:   workDir,
		Env:   map[string]string{"FOO": "bar"},
		Input: base64.StdEncoding.EncodeToString([]byte("stdin-data")),
	})
	if err != nil {
		t.Fatalf("Exec line: %v", err)
	}
	if res2.Code == nil || *res2.Code != 7 {
		t.Fatalf("exit code = %v, want 7", res2.Code)
	}
	wantOut := realWorkDir + "|bar|stdin-data"
	if string(res2.Stdout) != wantOut {
		t.Fatalf("stdout = %q, want %q", string(res2.Stdout), wantOut)
	}
	if string(res2.Stderr) != "err-msg" {
		t.Fatalf("stderr = %q, want err-msg", string(res2.Stderr))
	}

	// Unknown remote machine -> RPCError machine_unknown.
	var re *RPCError
	if _, err := c.Exec(ctx, ExecParams{On: "nope", Argv: []string{"true"}}); !errors.As(err, &re) || re.Kind != "machine_unknown" {
		t.Fatalf("unknown machine err = %v, want machine_unknown", err)
	}

	// Invalid params (missing argv & line).
	if _, err := c.Exec(ctx, ExecParams{}); !errors.As(err, &re) || re.Kind != "invalid_params" {
		t.Fatalf("empty exec err = %v, want invalid_params", err)
	}

	// Timeout.
	resTO, err := c.Exec(ctx, ExecParams{
		Line:    "sleep 5",
		Timeout: 0.15,
	})
	if err != nil {
		t.Fatalf("Exec timeout: %v", err)
	}
	if !resTO.TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v", resTO)
	}

	// 8 MiB stdout truncation cap.
	resBig, err := c.Exec(ctx, ExecParams{
		Argv: []string{"/bin/sh", "-c", "dd if=/dev/zero bs=65536 count=130 2>/dev/null"},
	})
	if err != nil {
		t.Fatalf("Exec big: %v", err)
	}
	if !resBig.Truncated || len(resBig.Stdout) != maxFakeExecStdout {
		t.Fatalf("big exec: truncated=%v len=%d, want true and %d", resBig.Truncated, len(resBig.Stdout), maxFakeExecStdout)
	}
}

func TestSignalStringUnmarshal(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		initial SignalString
		want    SignalString
	}{
		{`{"signal":15}`, "", "15"},
		{`{"signal":"SIGTERM"}`, "", "SIGTERM"},
		{`{"signal":null}`, "SIGTERM", ""},
		{`{"signal":""}`, "SIGTERM", ""},
		{`{"signal":0}`, "SIGTERM", ""},
		{`{}`, "", ""},
	} {
		term := Terminal{Signal: tc.initial}
		if err := json.Unmarshal([]byte(tc.raw), &term); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.raw, err)
		}
		if term.Signal != tc.want {
			t.Errorf("unmarshal %s (initial=%q): signal = %q, want %q", tc.raw, tc.initial, term.Signal, tc.want)
		}
	}

	for _, raw := range []string{
		`{"signal":-1}`,
		`{"signal":3000000000}`,
		`{"signal":1.5}`,
		`{"signal":true}`,
		`{"signal":{}}`,
	} {
		var term Terminal
		if err := json.Unmarshal([]byte(raw), &term); err == nil {
			t.Errorf("unmarshal %s: expected error, got signal=%q", raw, term.Signal)
		}
	}
}

func TestClientListFilterHiddenFinishedAndRemove(t *testing.T) {
	fs, err := NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()

	liveAddr := fs.AddTerminal(Terminal{Name: "live-one", CWD: "/tmp/a", Labels: Labels{"env": "dev"}})
	done1 := fs.AddTerminal(Terminal{Name: "done-one", CWD: "/tmp/b", Labels: Labels{"env": "dev"}})
	done2 := fs.AddTerminal(Terminal{Name: "done-two", CWD: "/tmp/c", Labels: Labels{"env": "prod"}})
	fs.ExitTerminal(done1, 0, "")
	fs.ExitTerminal(done2, 0, "SIGTERM")

	c := NewSocketClient(fs.Socket())
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Live list reports hidden_finished.
	liveRes, err := c.List(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(liveRes.Terminals) != 1 || liveRes.Terminals[0].Address != liveAddr || liveRes.HiddenFinished != 2 {
		t.Fatalf("List(false) = %+v, want 1 live (%s) and 2 hidden_finished", liveRes, liveAddr)
	}

	// Label filter with All:false reports hidden_finished matching the label filter.
	devLive, err := c.ListWithParams(ctx, ListParams{All: false, Labels: map[string]string{"env": "dev"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(devLive.Terminals) != 1 || devLive.Terminals[0].Address != liveAddr || devLive.HiddenFinished != 1 {
		t.Fatalf("ListWithParams(dev, all=false) = %+v, want 1 live (%s) and 1 hidden_finished", devLive, liveAddr)
	}

	// Label filter with All:true.
	devAll, err := c.ListWithParams(ctx, ListParams{All: true, Labels: map[string]string{"env": "dev"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(devAll.Terminals) != 2 {
		t.Fatalf("ListWithParams(dev, all) = %d terminals, want 2", len(devAll.Terminals))
	}

	// Add two finished terminals with duplicate name and no "env" label.
	dup1 := fs.AddTerminal(Terminal{Name: "dup", CWD: "/tmp/d1"})
	dup2 := fs.AddTerminal(Terminal{Name: "dup", CWD: "/tmp/d2"})
	fs.ExitTerminal(dup1, 0, "")
	fs.ExitTerminal(dup2, 0, "")

	// Empty label value filter must not match missing keys and returns non-nil empty slice.
	emptyVal, err := c.ListWithParams(ctx, ListParams{All: true, Labels: map[string]string{"env": ""}})
	if err != nil {
		t.Fatal(err)
	}
	if emptyVal.Terminals == nil || len(emptyVal.Terminals) != 0 {
		t.Fatalf("ListWithParams(env='', all) = %#v, want non-nil empty slice", emptyVal.Terminals)
	}

	// Removing a live terminal fails with kind=running.
	var re *RPCError
	if _, err := c.Remove(ctx, liveAddr); !errors.As(err, &re) || re.Kind != "running" {
		t.Fatalf("Remove live = %v, want RPCError kind=running", err)
	}

	// Removing an empty target fails with kind=invalid_params.
	if _, err := c.Remove(ctx, ""); !errors.As(err, &re) || re.Kind != "invalid_params" {
		t.Fatalf("Remove empty = %v, want RPCError kind=invalid_params", err)
	}
	if _, err := c.Remove(ctx, "   "); !errors.As(err, &re) || re.Kind != "invalid_params" {
		t.Fatalf("Remove whitespace = %v, want RPCError kind=invalid_params", err)
	}

	// Removing a duplicate finished name fails with kind=ambiguous.
	if _, err := c.Remove(ctx, "dup"); !errors.As(err, &re) || re.Kind != "ambiguous" {
		t.Fatalf("Remove duplicate name = %v, want RPCError kind=ambiguous", err)
	}

	// Removing an unknown terminal fails with kind=not_found.
	if _, err := c.Remove(ctx, "t999"); !errors.As(err, &re) || !IsNotFound(err) {
		t.Fatalf("Remove missing = %v, want not_found", err)
	}

	// Remove finished terminals by address and by unique name.
	removed, err := c.Remove(ctx, done1)
	if err != nil || removed != done1 {
		t.Fatalf("Remove(%s) = (%q, %v), want (%q, nil)", done1, removed, err, done1)
	}
	removed2, err := c.Remove(ctx, "done-two")
	if err != nil || removed2 != done2 {
		t.Fatalf("Remove(done-two) = (%q, %v), want (%q, nil)", removed2, err, done2)
	}
	for _, dup := range []string{dup1, dup2} {
		if got, err := c.Remove(ctx, dup); err != nil || got != dup {
			t.Fatalf("Remove(%s) = (%q, %v), want (%q, nil)", dup, got, err, dup)
		}
	}

	after, err := c.List(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Terminals) != 1 || after.Terminals[0].Address != liveAddr {
		t.Fatalf("after removes = %+v, want only %s", after.Terminals, liveAddr)
	}
}
