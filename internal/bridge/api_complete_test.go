package bridge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/herdr/term"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

func TestCreateMultiWindowAndOptions(t *testing.T) {
	f := newFakeHerdr(t)
	b := New(f.api)
	c, _ := rexTestClient(t, b)

	// Unsupported options (command as string, command as array, shell) fail with not_supported and create no workspace.
	for name, opts := range map[string]map[string]any{
		"command_string": {"command": "htop"},
		"command_array":  {"command": []any{"htop"}},
		"shell":          {"shell": "/bin/zsh"},
	} {
		var re *rex.Error
		err := c.Call(t.Context(), "session.create", map[string]any{
			"label": "bad-" + name,
			"initial_windows": []any{
				map[string]any{
					"window_label": "w",
					"layout": map[string]any{
						"block": map[string]any{"flavor": rex.ShellFlavor, "options": opts},
					},
				},
			},
		}, nil)
		if !errors.As(err, &re) || re.Code != rex.CodeNotSupported {
			t.Fatalf("%s: err=%v, want not_supported", name, err)
		}
	}
	f.edit(func(s *fakeState) {
		if len(s.snap.Workspaces) != 0 {
			t.Fatalf("failed session.create created %d workspaces", len(s.snap.Workspaces))
		}
	})

	// Multi-window session.create with labels, split, cwd, env, path_prepend, theme, initial_input.
	var created struct {
		SessionID      string `json:"session_id"`
		InitialWindows []struct {
			WindowID string   `json:"window_id"`
			BlockIDs []string `json:"block_ids"`
			Revision int      `json:"revision"`
		} `json:"initial_windows"`
	}
	call(t, c, "session.create", map[string]any{
		"label": "dev",
		"initial_windows": []any{
			map[string]any{
				"window_label": "editor",
				"layout": map[string]any{
					"split": map[string]any{
						"direction": "horizontal",
						"ratio":     0.6,
						"before": map[string]any{
							"block": map[string]any{
								"flavor": rex.ShellFlavor,
								"options": map[string]any{
									"cwd":           "/tmp/a",
									"env":           map[string]any{"FOO": "bar"},
									"path_prepend":  []any{"/opt/bin"},
									"theme":         map[string]any{"foreground": "#ffffff"},
									"initial_input": "echo hi\n",
								},
							},
						},
						"after": map[string]any{
							"block": map[string]any{
								"flavor":  rex.ShellFlavor,
								"options": map[string]any{"cwd": "/tmp/b"},
							},
						},
					},
				},
			},
			map[string]any{
				"window_label": "logs",
				"layout": map[string]any{
					"block": map[string]any{
						"flavor":  rex.ShellFlavor,
						"options": map[string]any{"cwd": "/var/log"},
					},
				},
			},
		},
	}, &created)

	if len(created.InitialWindows) != 2 {
		t.Fatalf("got %d initial_windows, want 2", len(created.InitialWindows))
	}
	if len(created.InitialWindows[0].BlockIDs) != 2 || len(created.InitialWindows[1].BlockIDs) != 1 {
		t.Fatalf("unexpected block_ids: %+v", created.InitialWindows)
	}
	if th := b.theme(created.InitialWindows[0].BlockIDs[0]); th["foreground"] != "#ffffff" {
		t.Fatalf("theme not recorded: %v", th)
	}
	f.edit(func(s *fakeState) {
		if len(s.wsCreates) != 1 || s.wsCreates[0]["cwd"] != "/tmp/a" {
			t.Fatalf("wsCreates = %+v", s.wsCreates)
		}
		env, _ := s.wsCreates[0]["env"].(map[string]any)
		if env["FOO"] != "bar" || !strings.HasPrefix(env["PATH"].(string), "/opt/bin:") {
			t.Fatalf("env = %+v", env)
		}
		if len(s.sentTexts) != 1 || s.sentTexts[0]["text"] != "echo hi\n" {
			t.Fatalf("sentTexts = %+v", s.sentTexts)
		}
		if len(s.tabCreates) != 1 || s.tabCreates[0]["label"] != "logs" || s.tabCreates[0]["cwd"] != "/var/log" {
			t.Fatalf("tabCreates = %+v", s.tabCreates)
		}
	})
}

func TestNewSplitBlockCloseAndBlockEvent(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1")
	})
	b := New(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := rexTestClient(t, b)
	sid := b.IDs.Rex("session", "w1")
	w1 := b.IDs.Rex("window", "w1:t1")
	b1 := b.IDs.Rex("block", "w1:p1")

	// session.new_split with split: anchor -> not_supported.
	var re *rex.Error
	if err := c.Call(t.Context(), "session.new_split", map[string]any{
		"session_id": sid, "anchor_id": "split:abc", "direction": "horizontal", "side": "after",
		"layout": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotSupported {
		t.Fatalf("new_split split anchor: err=%v, want not_supported", err)
	}

	// block.close with keep_last: true on sole pane -> conflict (409).
	if err := c.Call(t.Context(), "block.close", map[string]any{
		"session_id": sid, "block_id": b1, "keep_last": true,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeConflict || re.Status != 409 {
		t.Fatalf("block.close keep_last on sole pane: err=%v, want conflict(409)", err)
	}

	// block.close with both block_id and window_id -> bad_request.
	if err := c.Call(t.Context(), "block.close", map[string]any{
		"session_id": sid, "block_id": b1, "window_id": w1,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest {
		t.Fatalf("block.close with both ids: err=%v, want bad_request", err)
	}

	// session.new_split returns real non-empty split_ids.
	var spRes struct {
		BlockIDs []string `json:"block_ids"`
		SplitIDs []string `json:"split_ids"`
	}
	call(t, c, "session.new_split", map[string]any{
		"session_id": sid, "anchor_id": b1, "direction": "horizontal", "side": "after",
		"layout": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, &spRes)
	if len(spRes.BlockIDs) != 1 || len(spRes.SplitIDs) == 0 || !strings.HasPrefix(spRes.SplitIDs[0], "split:") {
		t.Fatalf("new_split = %+v, want real split_ids", spRes)
	}

	// Now block.close with keep_last: true succeeds because 2 panes exist.
	call(t, c, "block.close", map[string]any{
		"session_id": sid, "block_id": spRes.BlockIDs[0], "keep_last": true,
	}, nil)

	// block.event unknown type -> bad_request.
	if err := c.Call(t.Context(), "block.event", map[string]any{
		"session_id": sid, "block_id": b1,
		"event": map[string]any{"type": "bogus_event", "payload": map[string]any{}},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest {
		t.Fatalf("block.event unknown type: err=%v, want bad_request", err)
	}
}

func TestOwnBlockDefaultModeAndRequestHandover(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1")
	})
	b := New(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)

	c1 := dialSecondClient(t, srv)
	c2 := dialSecondClient(t, srv)
	sid := b.IDs.Rex("session", "w1")
	b1 := b.IDs.Rex("block", "w1:p1")

	call(t, c1, "session.attach", map[string]any{"session_id": sid}, nil)
	call(t, c2, "session.attach", map[string]any{"session_id": sid}, nil)

	// Omitted mode defaults to "take".
	type ownReply struct {
		Blocks []struct {
			BlockID string `json:"block_id"`
			Owner   string `json:"owner"`
		} `json:"blocks"`
	}
	var own1 ownReply
	call(t, c1, "session.own_block", map[string]any{"session_id": sid, "block_ids": []string{b1}}, &own1)
	if len(own1.Blocks) != 1 || own1.Blocks[0].Owner != c1.Welcome.Client.ID {
		t.Fatalf("own1 = %+v, want %s", own1, c1.Welcome.Client.ID)
	}

	// c2 requests ownership while c1 owns it -> c1 remains owner, c2 is queued.
	var own2 ownReply
	call(t, c2, "session.own_block", map[string]any{"session_id": sid, "block_ids": []string{b1}, "mode": "request"}, &own2)
	if len(own2.Blocks) != 1 || own2.Blocks[0].Owner != c1.Welcome.Client.ID {
		t.Fatalf("own2 = %+v, want %s while c1 holds ownership", own2, c1.Welcome.Client.ID)
	}

	// c1 disowns -> queued waiter c2 automatically becomes owner.
	call(t, c1, "session.disown_block", map[string]any{"session_id": sid, "block_ids": []string{b1}}, nil)
	var sz struct {
		Owner string `json:"owner"`
	}
	call(t, c2, rex.TerminalCreator+".size", map[string]any{"session_id": sid, "block_id": b1}, &sz)
	if sz.Owner != c2.Welcome.Client.ID {
		t.Fatalf("after c1 disown, owner = %q, want %q", sz.Owner, c2.Welcome.Client.ID)
	}

	// c1 queues a request, then c2 detaches -> ownership hands over to c1.
	call(t, c1, "session.own_block", map[string]any{"session_id": sid, "block_ids": []string{b1}, "mode": "request"}, nil)
	call(t, c2, "session.detach", map[string]any{"session_id": sid}, nil)
	call(t, c1, rex.TerminalCreator+".size", map[string]any{"session_id": sid, "block_id": b1}, &sz)
	if sz.Owner != c1.Welcome.Client.ID {
		t.Fatalf("after c2 detach, owner = %q, want %q", sz.Owner, c1.Welcome.Client.ID)
	}
}

func TestTerminalFormatBlobAndClipboardRead(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.screens["w1:p1"] = &fakeScreen{
			height: 2,
			rows:   []string{"\x1b[31mhello\x1b[0m   ", "world & <tag>  "},
		}
	})
	b := New(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := rexTestClient(t, b)
	sid := b.IDs.Rex("session", "w1")
	b1 := b.IDs.Rex("block", "w1:p1")

	// format=html with trim=true
	var htmlRes map[string]any
	call(t, c, rex.TerminalCreator+".format", map[string]any{
		"session_id": sid, "block_id": b1, "format": "html", "trim": true,
	}, &htmlRes)
	if _, hasFmt := htmlRes["format"]; hasFmt {
		t.Fatalf("unexpected non-schema format field in reply: %v", htmlRes)
	}
	htmlStr, _ := htmlRes["content"].(string)
	if !strings.HasPrefix(htmlStr, "<pre>") || !strings.Contains(htmlStr, `color:#cd0000`) || !strings.Contains(htmlStr, `&amp; &lt;tag&gt;`) {
		t.Fatalf("html format = %q", htmlStr)
	}

	// format=text with max_bytes pagination + blob_read
	var page1 struct {
		Content string `json:"content"`
		ID      int    `json:"id"`
		Total   int    `json:"total"`
		EOF     bool   `json:"eof"`
	}
	call(t, c, rex.TerminalCreator+".format", map[string]any{
		"session_id": sid, "block_id": b1, "format": "text", "trim": true, "max_bytes": 10,
	}, &page1)
	if page1.EOF || page1.ID == 0 || page1.Total <= len(page1.Content) {
		t.Fatalf("page1 = %+v", page1)
	}
	var assembled strings.Builder
	assembled.WriteString(page1.Content)
	offset := len(page1.Content)
	for {
		var br struct {
			ID    int    `json:"id"`
			Data  string `json:"data"`
			Total int    `json:"total"`
			EOF   bool   `json:"eof"`
		}
		call(t, c, rex.TerminalCreator+".blob_read", map[string]any{
			"session_id": sid, "block_id": b1, "id": page1.ID, "offset": offset, "max_bytes": 10,
		}, &br)
		assembled.WriteString(br.Data)
		offset += len(br.Data)
		if br.EOF {
			break
		}
	}
	if !strings.Contains(assembled.String(), "hello") || !strings.Contains(assembled.String(), "world & <tag>") {
		t.Fatalf("reassembled blob = %q", assembled.String())
	}

	// clipboard_read after OSC 52 copy (including oversized > 64 KiB)
	big := strings.Repeat("A", maxClipboardText+128)
	b.paneClipboard("w1:p1", base64.StdEncoding.EncodeToString([]byte(big)))
	var clip struct {
		ID    int    `json:"id"`
		Data  string `json:"data"`
		Total int    `json:"total"`
		EOF   bool   `json:"eof"`
	}
	call(t, c, rex.TerminalCreator+".clipboard_read", map[string]any{
		"session_id": sid, "block_id": b1, "max_bytes": maxBlobReadBytes,
	}, &clip)
	if clip.Total != len(big) || clip.Data != big || !clip.EOF {
		t.Fatalf("clipboard_read total=%d len=%d eof=%v", clip.Total, len(clip.Data), clip.EOF)
	}
}

func TestTerminalListDirAndDownloadBegin(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "Beta"), 0o755); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(dir, "hello.txt")
	wantBytes := []byte("download payload 12345\n")
	if err := os.WriteFile(filePath, wantBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	// Backdate mtime by 5s so version/etag is emitted.
	oldTime := time.Now().Add(-5 * time.Second)
	if err := os.Chtimes(filePath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.snap.Panes[0].CWD = dir
	})
	b := New(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, url := rexTestClient(t, b)
	sid := b.IDs.Rex("session", "w1")
	b1 := b.IDs.Rex("block", "w1:p1")
	call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

	// list_dir dirs only with prefix
	var ld struct {
		Status  string     `json:"status"`
		Entries []DirEntry `json:"entries"`
	}
	call(t, c, rex.TerminalCreator+".list_dir", map[string]any{
		"session_id": sid, "block_id": b1, "path": "", "prefix": "b",
	}, &ld)
	if ld.Status != "ok" || len(ld.Entries) != 1 || ld.Entries[0].Name != "Beta" || ld.Entries[0].File {
		t.Fatalf("list_dir(prefix=b) = %+v", ld)
	}

	// list_dir with files: true
	call(t, c, rex.TerminalCreator+".list_dir", map[string]any{
		"session_id": sid, "block_id": b1, "files": true,
	}, &ld)
	foundFile := false
	for _, e := range ld.Entries {
		if e.Name == "hello.txt" && e.File {
			foundFile = true
		}
	}
	if !foundFile {
		t.Fatalf("list_dir(files=true) missing hello.txt: %+v", ld.Entries)
	}

	// list_dir missing path
	call(t, c, rex.TerminalCreator+".list_dir", map[string]any{
		"session_id": sid, "block_id": b1, "path": filepath.Join(dir, "nope"),
	}, &ld)
	if ld.Status != "missing" {
		t.Fatalf("list_dir missing status = %q", ld.Status)
	}

	// download_begin + rex.data.bytes.v1 WebSocket read
	var dl struct {
		Path        string `json:"path"`
		Name        string `json:"name"`
		Size        int64  `json:"size"`
		Version     string `json:"version"`
		Ticket      string `json:"ticket"`
		ExpiresInMS int    `json:"expires_in_ms"`
		NotModified bool   `json:"not_modified"`
	}
	call(t, c, rex.TerminalCreator+".download_begin", map[string]any{
		"session_id": sid, "block_id": b1,
		"ref":  "download:11111111-1111-4111-8111-111111111111",
		"path": "hello.txt",
	}, &dl)
	if dl.Name != "hello.txt" || dl.Size != int64(len(wantBytes)) || dl.Ticket == "" || dl.Version == "" {
		t.Fatalf("download_begin = %+v", dl)
	}
	rawTicket, err := base64.RawURLEncoding.DecodeString(dl.Ticket)
	if err != nil || len(rawTicket) != 16 {
		t.Fatalf("bad ticket %q: %v", dl.Ticket, err)
	}
	ws, _, err := websocket.Dial(t.Context(), url+"/api/data", &websocket.DialOptions{Subprotocols: []string{rex.DataBytesProtocol}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if err := ws.Write(t.Context(), websocket.MessageBinary, termstream.Hello([16]byte(rawTicket))); err != nil {
		t.Fatal(err)
	}
	_, welcome, err := ws.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := termstream.ParseWelcome(welcome); !ok {
		t.Fatalf("bad welcome %x", welcome)
	}
	var got []byte
	for {
		_, chunk, err := ws.Read(t.Context())
		if err != nil {
			break
		}
		got = append(got, chunk...)
	}
	if string(got) != string(wantBytes) {
		t.Fatalf("downloaded %q, want %q", string(got), string(wantBytes))
	}

	// if_none_match returns not_modified: true with no ticket.
	var dl2 struct {
		NotModified bool   `json:"not_modified"`
		Ticket      string `json:"ticket"`
	}
	call(t, c, rex.TerminalCreator+".download_begin", map[string]any{
		"session_id": sid, "block_id": b1,
		"ref":           "download:22222222-2222-4222-8222-222222222222",
		"path":          "hello.txt",
		"if_none_match": dl.Version,
	}, &dl2)
	if !dl2.NotModified || dl2.Ticket != "" {
		t.Fatalf("if_none_match reply = %+v", dl2)
	}
}

func TestClientOpsHelpConfigAndUnsupportedMethods(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1")
	})
	b := New(f.api)
	b.Listeners = []map[string]any{{"endpoint": "127.0.0.1:7388", "transport": "tcp", "primary": true}}
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)

	c1 := dialSecondClient(t, srv)
	c2 := dialSecondClient(t, srv)
	sid := b.IDs.Rex("session", "w1")
	b1 := b.IDs.Rex("block", "w1:p1")

	// server.status includes pid, config.generation, listeners
	var st struct {
		PID       int              `json:"pid"`
		Config    map[string]any   `json:"config"`
		Listeners []map[string]any `json:"listeners"`
	}
	call(t, c1, "server.status", nil, &st)
	if st.PID <= 0 || st.Config["generation"] != float64(1) || len(st.Listeners) != 1 {
		t.Fatalf("server.status = %+v", st)
	}

	// client.keymap stores client actions and filters server_actions
	var kmAll, kmNone struct {
		Actions []map[string]any `json:"actions"`
	}
	call(t, c1, "client.keymap", map[string]any{
		"actions": []any{map[string]any{"name": "app.open", "title": "Open"}},
	}, &kmAll)
	call(t, c1, "client.keymap", map[string]any{"server_actions": "none"}, &kmNone)
	if len(kmAll.Actions) == 0 || len(kmNone.Actions) != 0 {
		t.Fatalf("keymap actions all=%d none=%d", len(kmAll.Actions), len(kmNone.Actions))
	}

	// client.inspect returns c1's stored actions
	var insp struct {
		Actions []map[string]any `json:"actions"`
	}
	call(t, c2, "client.inspect", map[string]any{"client_id": c1.Welcome.Client.ID}, &insp)
	if len(insp.Actions) != 1 || insp.Actions[0]["name"] != "app.open" {
		t.Fatalf("client.inspect = %+v", insp)
	}

	// client.perform -> c1 receives client_perform_requested -> replies via client.reply -> c2 gets result
	go func() {
		for ev := range c1.Events() {
			if ev.Type != "client_perform_requested" {
				continue
			}
			var req struct {
				CallID string `json:"call_id"`
				Action string `json:"action"`
			}
			_ = json.Unmarshal(ev.Payload, &req)
			_ = c1.Call(context.Background(), "client.reply", map[string]any{
				"call_id": req.CallID,
				"result":  map[string]any{"ok": true, "echo": req.Action},
			}, nil)
			return
		}
	}()
	var perf struct {
		PerformedBy string         `json:"performed_by"`
		Result      map[string]any `json:"result"`
	}
	call(t, c2, "client.perform", map[string]any{
		"client_id": c1.Welcome.Client.ID, "action": "app.open", "timeout_ms": 3000,
	}, &perf)
	if perf.PerformedBy != c1.Welcome.Client.ID || perf.Result["echo"] != "app.open" {
		t.Fatalf("client.perform = %+v", perf)
	}

	// client.action for terminal clear
	var actRes struct {
		ClientActions []any `json:"client_actions"`
	}
	call(t, c1, "client.action", map[string]any{
		"action": rex.TerminalCreator + ".clear", "session_id": sid, "block_id": b1,
	}, &actRes)

	// session.help returns the API help document for a valid session and session_not_found for an unknown one.
	var sh struct {
		Methods    []map[string]any `json:"methods"`
		BlockTypes []map[string]any `json:"block_types"`
	}
	call(t, c1, "session.help", map[string]any{"session_id": sid}, &sh)
	if len(sh.Methods) != 82 || len(sh.BlockTypes) != 1 {
		t.Fatalf("session.help = methods:%d block_types:%d", len(sh.Methods), len(sh.BlockTypes))
	}

	// server.config_reload increments generation
	var reload struct {
		Generation int `json:"generation"`
	}
	call(t, c1, "server.config_reload", nil, &reload)
	if reload.Generation != 2 {
		t.Fatalf("config_reload generation = %d, want 2", reload.Generation)
	}

	// terminal.program_resume_records returns empty array
	var prr struct {
		Records []any `json:"records"`
	}
	call(t, c1, rex.TerminalCreator+".program_resume_records", map[string]any{"session_id": sid, "block_id": b1}, &prr)
	if prr.Records == nil || len(prr.Records) != 0 {
		t.Fatalf("program_resume_records = %+v", prr)
	}

	// client.set_script empty succeeds, non-empty returns not_supported
	call(t, c1, "client.set_script", map[string]any{"scripts": []any{}}, nil)
	var re *rex.Error
	if err := c1.Call(t.Context(), "client.set_script", map[string]any{
		"scripts": []any{map[string]any{"name": "x.lua", "source": "return 1"}},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotSupported {
		t.Fatalf("client.set_script non-empty: err=%v, want not_supported", err)
	}

	// server.stop with if_idle: true returns conflict when active, without if_idle returns not_supported
	if err := c1.Call(t.Context(), "server.stop", map[string]any{"if_idle": true}, nil); !errors.As(err, &re) || re.Code != rex.CodeConflict {
		t.Fatalf("server.stop(if_idle): err=%v, want conflict", err)
	}
	if err := c1.Call(t.Context(), "server.stop", map[string]any{}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotSupported {
		t.Fatalf("server.stop: err=%v, want not_supported", err)
	}

	// session.new_block: known/superlogical -> not_supported, unknown -> not_found
	if err := c1.Call(t.Context(), "session.new_block", map[string]any{"session_id": sid, "flavor": rex.ShellFlavor}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotSupported {
		t.Fatalf("session.new_block(shell): err=%v, want not_supported", err)
	}
	if err := c1.Call(t.Context(), "session.new_block", map[string]any{"session_id": sid, "flavor": "com.example.unknown"}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotFound {
		t.Fatalf("session.new_block(unknown): err=%v, want not_found", err)
	}

	// All remaining Herdr-restricted / unsupported methods return not_supported.
	unsupportedCalls := []struct {
		method string
		params map[string]any
	}{
		{"session.detach_block", map[string]any{"session_id": sid, "block_id": b1}},
		{rex.TerminalCreator + ".modes", map[string]any{"session_id": sid, "block_id": b1}},
		{rex.TerminalCreator + ".input_mode", map[string]any{"session_id": sid, "block_id": b1}},
		{"hosts.put", map[string]any{"host": map[string]any{"id": "h1"}}},
		{"hosts.remove", map[string]any{"id": "h1"}},
		{"server.apple.privacy_status", nil},
		{"server.apple.grant_file_access", nil},
		{"server.pairing.open", nil},
		{"server.pairing.confirm", nil},
		{"server.pairing.reject", nil},
		{"server.pairing.remove", nil},
		{"server.pairing.close", nil},
		{"server.tailscale.enable", nil},
		{"server.tailscale.disable", nil},
		{"server.tailscale.login", nil},
		{"server.tailscale.logout", nil},
		{"server.tailscale.rename", nil},
	}
	for _, tc := range unsupportedCalls {
		if err := c1.Call(t.Context(), tc.method, tc.params, nil); !errors.As(err, &re) || re.Code != rex.CodeNotSupported {
			t.Fatalf("%s: err=%v, want not_supported", tc.method, err)
		}
	}

	// server.pairing.* at negotiated revision 29 returns revision_too_low.
	c29, err := client.Dial(t.Context(), srv.URL, &client.Options{APIRevision: 29})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c29.Close() })
	if err := c29.Call(t.Context(), "server.pairing.open", nil, nil); !errors.As(err, &re) || re.Code != rex.CodeRevisionTooLow {
		t.Fatalf("server.pairing.open at rev 29: err=%v, want revision_too_low", err)
	}
}

func TestSessionCreateMultiWindowRollback(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.failMethod = func(method string, p map[string]any) string {
			if method == "tab.create" {
				return "internal_error"
			}
			return ""
		}
	})
	b := New(f.api)
	c, _ := rexTestClient(t, b)

	err := c.Call(t.Context(), "session.create", map[string]any{
		"label": "rollback-test",
		"initial_windows": []any{
			map[string]any{
				"window_label": "win1",
				"layout": map[string]any{
					"block": map[string]any{
						"flavor": rex.ShellFlavor,
						"options": map[string]any{
							"theme": map[string]any{"foreground": "#112233"},
							"size":  map[string]any{"columns": 90, "rows": 30},
						},
					},
				},
			},
			map[string]any{
				"window_label": "win2",
				"layout": map[string]any{
					"block": map[string]any{"flavor": rex.ShellFlavor},
				},
			},
		},
	}, nil)
	if err == nil {
		t.Fatal("expected session.create to fail when 2nd window tab.create fails")
	}
	f.edit(func(s *fakeState) {
		if len(s.snap.Workspaces) != 0 || len(s.snap.Tabs) != 0 || len(s.snap.Panes) != 0 {
			t.Fatalf("rollback left Herdr state: ws=%d tabs=%d panes=%d", len(s.snap.Workspaces), len(s.snap.Tabs), len(s.snap.Panes))
		}
	})
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.themes) != 0 || len(b.desired) != 0 || len(b.owners) != 0 || len(b.blockWS) != 0 {
		t.Fatalf("rollback left bridge state: themes=%d desired=%d owners=%d blockWS=%d",
			len(b.themes), len(b.desired), len(b.owners), len(b.blockWS))
	}
}

func TestCutJSONStringAndSGRSubparams(t *testing.T) {
	// cutJSONString with max_bytes=2 on "<pre>" must advance past '<' (which JSON-escapes to 6 bytes) without looping.
	input := "<pre>hello</pre>"
	var assembled strings.Builder
	for off := 0; off < len(input); {
		chunk := cutJSONString(input[off:], 2)
		if chunk == "" {
			t.Fatalf("cutJSONString stalled at offset %d on %q", off, input[off:])
		}
		assembled.WriteString(chunk)
		off += len(chunk)
	}
	if assembled.String() != input {
		t.Fatalf("reassembled = %q, want %q", assembled.String(), input)
	}

	// ansiToHTML supports colon-separated SGR subparameters (38:2, 38:5, 4:3, 4:0).
	got := ansiToHTML("\x1b[38:2::255:128:0;4:3mhi\x1b[4:0;38:5:196m!\x1b[0m")
	if !strings.Contains(got, "color:#ff8000") || !strings.Contains(got, "text-decoration:underline") || !strings.Contains(got, "color:#ff0000") {
		t.Fatalf("ansiToHTML colon SGR = %q", got)
	}
}

func TestNonUTF8ClipboardAndEmptyOSC52(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1")
	})
	b := New(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := rexTestClient(t, b)
	sid := b.IDs.Rex("session", "w1")
	b1 := b.IDs.Rex("block", "w1:p1")
	call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)
	call(t, c, "session.attach_all", map[string]any{"event_scope": "all"}, nil)
	drain(t, c)

	// Non-UTF-8 OSC 52 payload must be sanitized with U+FFFD so clipboard_read never fails with invalid UTF-8.
	badBytes := []byte{'a', 0xff, 0xfe, 'b'}
	b.paneClipboard("w1:p1", base64.StdEncoding.EncodeToString(badBytes))
	var clip1 struct {
		ID    int    `json:"id"`
		Data  string `json:"data"`
		Total int    `json:"total"`
		EOF   bool   `json:"eof"`
	}
	call(t, c, rex.TerminalCreator+".clipboard_read", map[string]any{
		"session_id": sid, "block_id": b1,
	}, &clip1)
	wantSanitized := "a\uFFFDb"
	if clip1.Data != wantSanitized || clip1.Total != len(wantSanitized) || !clip1.EOF {
		t.Fatalf("non-UTF-8 clipboard_read = %+v, want %q", clip1, wantSanitized)
	}
	drain(t, c)

	// Empty OSC 52 stores "" in b.clipboards and omits "bytes" from clipboard_written.
	b.paneClipboard("w1:p1", "")
	evs := drain(t, c)
	foundEmpty := false
	for _, ev := range evs {
		if ev.Name != "block_event/clipboard_written" {
			continue
		}
		var payload map[string]any
		if json.Unmarshal(ev.Payload, &payload) == nil {
			if _, hasBytes := payload["bytes"]; hasBytes {
				t.Fatalf("empty OSC 52 included bytes field: %+v", payload)
			}
			if _, hasText := payload["text"]; hasText {
				t.Fatalf("empty OSC 52 included text field: %+v", payload)
			}
			foundEmpty = true
		}
	}
	if !foundEmpty {
		t.Fatalf("missing clipboard_written event for empty OSC 52; got %v", names(evs))
	}
	var clip2 struct {
		ID    int    `json:"id"`
		Data  string `json:"data"`
		Total int    `json:"total"`
		EOF   bool   `json:"eof"`
	}
	call(t, c, rex.TerminalCreator+".clipboard_read", map[string]any{
		"session_id": sid, "block_id": b1,
	}, &clip2)
	if clip2.ID <= clip1.ID || clip2.Data != "" || clip2.Total != 0 || !clip2.EOF {
		t.Fatalf("empty OSC 52 clipboard_read = %+v, want id>%d data=\"\" total=0 eof=true", clip2, clip1.ID)
	}
}

func TestSizeChangedOwnerObject(t *testing.T) {
	conn, _ := recordingTerminal(t)
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1")
	})
	b := New(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.hubs["w1:p1"] = &hub{
		b: b, pane: "w1:p1", conn: conn, control: true, done: make(chan struct{}),
		subs: map[*sub]struct{}{}, size: term.Size{Cols: 80, Rows: 24, CellWidthPx: 8, CellHeightPx: 16},
	}
	c, _ := rexTestClient(t, b)
	sid := b.IDs.Rex("session", "w1")
	b1 := b.IDs.Rex("block", "w1:p1")
	call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)
	call(t, c, "session.attach_all", map[string]any{"event_scope": "all"}, nil)
	drain(t, c)

	call(t, c, rex.TerminalCreator+".resize", map[string]any{
		"session_id": sid, "block_id": b1, "columns": 100, "rows": 32,
	}, nil)
	evs := drain(t, c)
	found := false
	for _, ev := range evs {
		if ev.Name != "block_event/size_changed" {
			continue
		}
		var payload map[string]any
		if json.Unmarshal(ev.Payload, &payload) == nil {
			ownerObj, ok := payload["owner"].(map[string]any)
			if !ok || len(ownerObj) != 0 {
				t.Fatalf("size_changed.owner = %#v (%T), want empty object {}", payload["owner"], payload["owner"])
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("size_changed event not emitted; got %v", names(evs))
	}
}

func TestCrossSessionMembershipAndSessionHelp404(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.addWorkspace("w2", "two")
		s.addTab("w2", "w2:t1", "w2:p1")
	})
	b := New(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := rexTestClient(t, b)
	s1 := b.IDs.Rex("session", "w1")
	b2 := b.IDs.Rex("block", "w2:p1")
	call(t, c, "session.attach", map[string]any{"session_id": s1}, nil)

	var re *rex.Error
	// session.help with unknown session -> session_not_found (404).
	if err := c.Call(t.Context(), "session.help", map[string]any{"session_id": "session:nope"}, nil); !errors.As(err, &re) || re.Code != rex.CodeSessionNotFound || re.Status != 404 {
		t.Fatalf("session.help unknown: err=%v, want session_not_found(404)", err)
	}

	// Cross-session block_id rejected with 404 not_found on block/session operations.
	crossCalls := []struct {
		method string
		params map[string]any
	}{
		{"session.focus_block", map[string]any{"session_id": s1, "block_id": b2}},
		{"session.zoom_block", map[string]any{"session_id": s1, "block_id": b2, "zoom": true}},
		{"block.close", map[string]any{"session_id": s1, "block_id": b2}},
		{"block.method", map[string]any{"session_id": s1, "block_id": b2, "method": "title"}},
		{"block.event", map[string]any{"session_id": s1, "block_id": b2, "event": map[string]any{"type": "focus", "payload": map[string]any{}}}},
		{"client.key", map[string]any{"session_id": s1, "block_id": b2, "key": map[string]any{"key": "key_a", "text": "a", "action": "press"}}},
		{rex.TerminalCreator + ".download_begin", map[string]any{
			"session_id": s1, "block_id": b2,
			"ref": "download:11111111-1111-4111-8111-111111111111", "path": "/etc/hosts",
		}},
		{rex.TerminalCreator + ".upload_begin", map[string]any{
			"session_id": s1, "block_id": b2,
			"ref": "upload:11111111-1111-4111-8111-111111111111", "name": "a.txt", "size": 1,
		}},
	}
	for _, tc := range crossCalls {
		if err := c.Call(t.Context(), tc.method, tc.params, nil); !errors.As(err, &re) || re.Code != rex.CodeNotFound || re.Status != 404 {
			t.Fatalf("%s cross-session block_id: err=%v, want not_found(404)", tc.method, err)
		}
	}

	// session.disown_block with cross-session block_id -> 400 bad_request.
	if err := c.Call(t.Context(), "session.disown_block", map[string]any{
		"session_id": s1, "block_ids": []string{b2},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Status != 400 {
		t.Fatalf("session.disown_block cross-session: err=%v, want bad_request(400)", err)
	}
}

func TestClientKeyStringPrefixAndKeymapEmptyActions(t *testing.T) {
	f := newRecordHerdr(t, nil)
	b, conn := f.connect(t)
	block := b.IDs.Rex("block", "w1:p1")

	call(t, conn, "client.key", map[string]any{
		"block_id": block,
		"prefix":   []any{"ctrl+b", "escape", "arrow_up", "delete"},
		"key":      map[string]any{"key": "key_x", "text": "x", "action": "press"},
	}, nil)
	got := f.inputs(0)
	if len(got) != 5 {
		t.Fatalf("got %d Herdr calls, want 5: %+v", len(got), got)
	}
	checkKeys := func(i int, wantMethod, wantVal string) {
		t.Helper()
		if got[i].Method != wantMethod {
			t.Fatalf("call[%d].Method = %q, want %q", i, got[i].Method, wantMethod)
		}
		if wantMethod == "pane.send_keys" {
			ks, _ := got[i].Params["keys"].([]any)
			if len(ks) != 1 || ks[0] != wantVal {
				t.Fatalf("call[%d].keys = %v, want [%q]", i, ks, wantVal)
			}
		} else if got[i].Params["text"] != wantVal {
			t.Fatalf("call[%d].text = %q, want %q", i, got[i].Params["text"], wantVal)
		}
	}
	checkKeys(0, "pane.send_keys", "ctrl+b")
	checkKeys(1, "pane.send_keys", "esc")
	checkKeys(2, "pane.send_keys", "up")
	checkKeys(3, "pane.send_text", "\x1b[3~")
	checkKeys(4, "pane.send_text", "x")

	// client.keymap with actions: [] clears previous actions, and server_actions: "none" omits "actions" key.
	call(t, conn, "client.keymap", map[string]any{
		"actions": []any{map[string]any{"name": "app.one"}},
	}, nil)
	var kmRaw map[string]any
	call(t, conn, "client.keymap", map[string]any{
		"actions":        []any{},
		"server_actions": "none",
	}, &kmRaw)
	if _, hasActions := kmRaw["actions"]; hasActions {
		t.Fatalf("keymap with server_actions=none should omit actions key: %+v", kmRaw)
	}
	var insp map[string]any
	call(t, conn, "client.inspect", map[string]any{"client_id": conn.Welcome.Client.ID}, &insp)
	if _, hasActions := insp["actions"]; hasActions {
		t.Fatalf("empty actions: [] did not clear stored actions: %+v", insp)
	}
}

func TestResolveTerminalPathAndFIFOWaiters(t *testing.T) {
	// file:// host stripping without percent-decoding, and ~ fallback when home == "".
	if got := resolveTerminalPath("file://myhost/tmp/a%20b.txt", "/work", "/home/u"); got != "/tmp/a%20b.txt" {
		t.Fatalf("resolveTerminalPath(file://) = %q, want /tmp/a%%20b.txt", got)
	}
	if got := resolveTerminalPath("~", "/work", ""); got != "/work" {
		t.Fatalf("resolveTerminalPath(~, no home) = %q, want /work", got)
	}
	if got := resolveTerminalPath("~/sub", "", ""); got != "/sub" {
		t.Fatalf("resolveTerminalPath(~/sub, no home/base) = %q, want /sub", got)
	}

	// FIFO ownership waiters: c2 requests before c3 -> when c1 disowns, c2 wins, then c3.
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1")
	})
	b := New(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)
	c1 := dialSecondClient(t, srv)
	c2 := dialSecondClient(t, srv)
	c3 := dialSecondClient(t, srv)
	sid := b.IDs.Rex("session", "w1")
	b1 := b.IDs.Rex("block", "w1:p1")
	for _, cl := range []*client.Conn{c1, c2, c3} {
		call(t, cl, "session.attach", map[string]any{"session_id": sid}, nil)
	}
	call(t, c1, "session.own_block", map[string]any{"session_id": sid, "block_ids": []string{b1}}, nil)
	call(t, c2, "session.own_block", map[string]any{"session_id": sid, "block_ids": []string{b1}, "mode": "request"}, nil)
	call(t, c3, "session.own_block", map[string]any{"session_id": sid, "block_ids": []string{b1}, "mode": "request"}, nil)
	call(t, c1, "session.disown_block", map[string]any{"session_id": sid, "block_ids": []string{b1}}, nil)
	if got := b.owner(b1); got != c2.Welcome.Client.ID {
		t.Fatalf("FIFO handover 1: owner = %q, want c2 (%q)", got, c2.Welcome.Client.ID)
	}
	call(t, c2, "session.disown_block", map[string]any{"session_id": sid, "block_ids": []string{b1}}, nil)
	if got := b.owner(b1); got != c3.Welcome.Client.ID {
		t.Fatalf("FIFO handover 2: owner = %q, want c3 (%q)", got, c3.Welcome.Client.ID)
	}
}

func TestNewSplitFloatingAnchorAndSideBeforeFocus(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2")
		s.addTab("w1", "w1:t2", "w1:p3")
	})
	b := New(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := rexTestClient(t, b)
	sid := b.IDs.Rex("session", "w1")
	w2 := b.IDs.Rex("window", "w1:t2")
	b1 := b.IDs.Rex("block", "w1:p1")
	b2 := b.IDs.Rex("block", "w1:p2")
	b3 := b.IDs.Rex("block", "w1:p3")
	call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

	// Floating anchor is rejected with not_supported.
	call(t, c, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b2, "bounds": []float64{0.1, 0.1, 0.4, 0.4},
	}, nil)
	var re *rex.Error
	if err := c.Call(t.Context(), "session.new_split", map[string]any{
		"session_id": sid, "anchor_id": b2, "direction": "horizontal", "side": "after",
		"layout": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotSupported {
		t.Fatalf("new_split on floating anchor: err=%v, want not_supported", err)
	}

	// side: "before", focus: false preserves prior focus on b1 (even when splitting b1 vs another pane).
	call(t, c, "session.focus_block", map[string]any{"session_id": sid, "block_id": b1}, nil)
	var spBeforeNoFocus struct {
		BlockIDs []string `json:"block_ids"`
		SplitIDs []string `json:"split_ids"`
	}
	call(t, c, "session.new_split", map[string]any{
		"session_id": sid, "anchor_id": b1, "direction": "vertical", "side": "before", "focus": false,
		"layout": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, &spBeforeNoFocus)
	if len(spBeforeNoFocus.SplitIDs) != 1 {
		t.Fatalf("side=before split_ids = %v, want 1", spBeforeNoFocus.SplitIDs)
	}
	var v rex.View
	call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
	if !strPtrEq(v.Windows[0].FocusedBlockID, b1) {
		t.Fatalf("side=before focus=false: focused=%v, want %s", v.Windows[0].FocusedBlockID, b1)
	}

	// side: "before", focus: true on inactive window w2 activates w2 and focuses the new block.
	var spBeforeFocus struct {
		BlockIDs []string `json:"block_ids"`
		SplitIDs []string `json:"split_ids"`
	}
	call(t, c, "session.new_split", map[string]any{
		"session_id": sid, "anchor_id": b3, "direction": "horizontal", "side": "before", "focus": true,
		"layout": map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor}},
	}, &spBeforeFocus)
	call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
	if !strPtrEq(v.ActiveWindowID, w2) {
		t.Fatalf("side=before focus=true on inactive tab: active_window=%v, want %s", v.ActiveWindowID, w2)
	}
	if !strPtrEq(v.Windows[1].FocusedBlockID, spBeforeFocus.BlockIDs[0]) {
		t.Fatalf("side=before focus=true: focused=%v, want new block %s", v.Windows[1].FocusedBlockID, spBeforeFocus.BlockIDs[0])
	}
}

func TestDetachRevokesDownloadTicketAndEmptyActionsRejectsPerform(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(filePath, []byte("top-secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.snap.Panes[0].CWD = dir
	})
	b := New(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)

	c1 := dialSecondClient(t, srv)
	c2 := dialSecondClient(t, srv)
	sid := b.IDs.Rex("session", "w1")
	b1 := b.IDs.Rex("block", "w1:p1")
	call(t, c1, "session.attach", map[string]any{"session_id": sid}, nil)

	// 1. download_begin ticket is revoked on session.detach.
	var dl struct {
		Ticket string `json:"ticket"`
	}
	call(t, c1, rex.TerminalCreator+".download_begin", map[string]any{
		"session_id": sid, "block_id": b1,
		"ref":  "download:33333333-3333-4333-8333-333333333333",
		"path": "secret.txt",
	}, &dl)
	call(t, c1, "session.detach", map[string]any{"session_id": sid}, nil)

	rawTicket, err := base64.RawURLEncoding.DecodeString(dl.Ticket)
	if err != nil || len(rawTicket) != 16 {
		t.Fatalf("bad ticket %q: %v", dl.Ticket, err)
	}
	ws, _, err := websocket.Dial(t.Context(), srv.URL+"/api/data", &websocket.DialOptions{Subprotocols: []string{rex.DataBytesProtocol}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if err := ws.Write(t.Context(), websocket.MessageBinary, termstream.Hello([16]byte(rawTicket))); err != nil {
		t.Fatal(err)
	}
	_, msg, err := ws.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if reason, ok := termstream.ParseReject(msg); !ok || reason != termstream.RejectUnknownTicket {
		t.Fatalf("post-detach ticket reply = %x (reason=%v ok=%v), want RejectUnknownTicket", msg, reason, ok)
	}

	// 2. Client declaring actions: [] causes client.perform to reject unknown actions with not_supported.
	call(t, c1, "client.keymap", map[string]any{"actions": []any{}}, nil)
	var re *rex.Error
	if err := c2.Call(t.Context(), "client.perform", map[string]any{
		"client_id": c1.Welcome.Client.ID, "action": "app.anything", "timeout_ms": 1000,
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotSupported {
		t.Fatalf("perform on client with actions=[]: err=%v, want not_supported", err)
	}
}
