package herdr

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

func rexTestClient(t testing.TB, bk *Backend) (*client.Conn, string) {
	t.Helper()
	server := httptest.NewServer(bk.Handler())
	t.Cleanup(server.Close)
	conn, err := client.Dial(t.Context(), server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, server.URL
}

func TestRexHostIdentityAcrossRestarts(t *testing.T) {
	type identity struct {
		Host     string `json:"host_id"`
		Instance string `json:"instance_id"`
	}
	read := func(socket string) identity {
		t.Helper()
		conn, _ := rexTestClient(t, registered(socket))
		var status identity
		var keymap struct {
			Config identity `json:"config"`
		}
		call(t, conn, "server.status", nil, &status)
		call(t, conn, "client.keymap", nil, &keymap)
		if status.Host == "" || status.Instance == "" || keymap.Config.Instance != status.Instance {
			t.Fatalf("server.status = %+v, client.keymap = %+v", status, keymap)
		}
		return status
	}
	first := read("/tmp/identity-one/herdr.sock")
	restarted := read("/tmp/identity-one/herdr.sock")
	other := read("/tmp/identity-two/herdr.sock")
	if first.Host != restarted.Host || first.Host == other.Host {
		t.Fatalf("host IDs across restart and another socket: %v, %v, %v", first, restarted, other)
	}
	if first.Instance == restarted.Instance || first.Instance == other.Instance || restarted.Instance == other.Instance {
		t.Fatalf("instance IDs across restart and another socket: %v, %v, %v", first, restarted, other)
	}
}

func TestRexHelp(t *testing.T) {
	conn, url := rexTestClient(t, registered("/tmp/hx-no-herdr.sock"))
	type method struct {
		Name       string          `json:"name"`
		ArgsSchema json.RawMessage `json:"args_schema"`
	}
	type document struct {
		Methods    []method `json:"methods"`
		BlockTypes []struct {
			Creator string   `json:"creator"`
			Methods []method `json:"methods"`
		} `json:"block_types"`
		HTTP map[string]string `json:"http"`
	}
	var control, httpHelp document
	if err := conn.Call(t.Context(), "help.all", nil, &control); err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"/api/help", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if err := json.NewDecoder(response.Body).Decode(&httpHelp); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || httpHelp.HTTP["help_path"] != "/api/help" || control.HTTP != nil || len(control.Methods) != len(httpHelp.Methods) {
		t.Fatal("HTTP and control discovery disagree")
	}
	for _, help := range []document{control, httpHelp} {
		if len(help.Methods) != 86 {
			t.Fatalf("got %d control methods, want 86", len(help.Methods))
		}
		for _, want := range []string{
			"help.all", "server.stop", "client.perform", "client.reply", "client.action",
			"client.inspect", "client.set_script", "session.help", "server.config_reload",
			"session.new_block", "session.detach_block", "hosts.put", "hosts.remove",
			"server.apple.privacy_status", "server.pairing.open", "server.pairing.admit",
			"server.focus_history.reverse", "server.tailscale.enable",
		} {
			if !slices.ContainsFunc(help.Methods, func(entry method) bool { return entry.Name == want }) {
				t.Fatalf("discovery missing control method %s", want)
			}
		}
		// The terminal, then the viewer, as Rex lists them.
		if len(help.BlockTypes) != 2 || help.BlockTypes[0].Creator != rex.TerminalCreator || help.BlockTypes[1].Creator != rex.ViewerCreator {
			t.Fatal("discovery did not advertise the terminal and viewer creators")
		}
		methods := help.BlockTypes[0].Methods
		if len(methods) != 22 {
			t.Fatalf("got %d terminal methods, want 22", len(methods))
		}
		for _, want := range []string{
			"upload_begin", "download_begin", "list_dir", "blob_read",
			"clipboard_read", "program_resume_records", "modes", "input_mode",
		} {
			if !slices.ContainsFunc(methods, func(entry method) bool { return entry.Name == want && len(entry.ArgsSchema) > 0 }) {
				t.Fatalf("discovery missing terminal method %s", want)
			}
		}
	}
	llmsReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"/llms.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	llmsResp, err := http.DefaultClient.Do(llmsReq)
	if err != nil {
		t.Fatal(err)
	}
	defer llmsResp.Body.Close()
	llmsBody, err := io.ReadAll(llmsResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if llmsResp.StatusCode != http.StatusOK || !strings.HasPrefix(llmsResp.Header.Get("Content-Type"), "text/") ||
		!strings.Contains(string(llmsBody), "help.all") || !strings.Contains(string(llmsBody), "download_begin") {
		t.Fatalf("/llms.txt (%d %s): %s", llmsResp.StatusCode, llmsResp.Header.Get("Content-Type"), string(llmsBody))
	}
	if binary := os.Getenv("REX_TEST_BIN"); binary != "" {
		output, err := exec.CommandContext(t.Context(), binary, "--autostart=false", "-S", url, "api", "list", "--json").Output()
		var fromCLI document
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(output, &fromCLI); err != nil || len(fromCLI.Methods) != len(control.Methods) {
			t.Fatalf("rex api list returned %d methods, want %d (decode error: %v)", len(fromCLI.Methods), len(control.Methods), err)
		}
	}
}

func TestRexBootstrapAndTerminalArgs(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "hxapi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "api.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	texts := make(chan string, 4)
	go func() {
		for {
			peer, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				defer peer.Close()
				var request struct {
					Method string `json:"method"`
					Params struct {
						Text string `json:"text"`
					} `json:"params"`
				}
				if json.NewDecoder(peer).Decode(&request) != nil {
					return
				}
				var result string
				switch request.Method {
				case "session.snapshot":
					result = `{"type":"session_snapshot","snapshot":{"workspaces":[{"workspace_id":"w1","active_tab_id":"w1:t1"}],"tabs":[{"workspace_id":"w1","tab_id":"w1:t1"}],"panes":[{"workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p1"}]}}`
				case "layout.export":
					result = `{"type":"layout_export","layout":{"focused_pane_id":"w1:p1","root":{"type":"pane","pane_id":"w1:p1"}}}`
				case "pane.send_text":
					texts <- request.Params.Text
					result = `{"type":"pane_text_sent"}`
				default:
					result = `{}`
				}
				fmt.Fprintf(peer, "{\"result\":%s}\n", result)
			}()
		}
	}()
	bridge := registered(socket)
	bridge.Srv.Data = func(ctx context.Context, caller *rexsvr.Client, request rexsvr.DataRequest) (func(context.Context, *rexsvr.DataStream), error) {
		return func(ctx context.Context, stream *rexsvr.DataStream) {
			stream.Send(ctx, []byte(request.BlockID))
		}, nil
	}
	conn, url := rexTestClient(t, bridge)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sessionID := bridge.IDs.Rex("session", "w1")
	blockID := bridge.IDs.Rex("block", "w1:p1")
	request := map[string]any{"creator_name": rex.TerminalCreator, "data_ref_id": "terminal", "subprotocol": rex.DataProtocol}
	args := map[string]any{"event_scope": "session", "data_tickets": []any{request, request}}
	for _, sessions := range [][]string{nil, {"session:unknown", sessionID, sessionID}, {}} {
		delete(args, "attach_session_ids")
		if sessions != nil {
			args["attach_session_ids"] = sessions
		}
		var result struct {
			Tickets []struct {
				rexsvr.DataTicket
				SessionID   string `json:"session_id"`
				BlockID     string `json:"block_id"`
				DataRefID   string `json:"data_ref_id"`
				Subprotocol string `json:"subprotocol"`
			} `json:"data_tickets"`
		}
		if err := conn.Call(ctx, "session.bootstrap", args, &result); err != nil {
			t.Fatal(err)
		}
		if sessions != nil && len(sessions) == 0 {
			if len(result.Tickets) != 0 {
				t.Fatal("explicitly empty attach list received a ticket")
			}
			continue
		}
		if len(result.Tickets) != 1 {
			t.Fatalf("got %d bootstrap tickets, want 1", len(result.Tickets))
		}
		ticket := result.Tickets[0]
		raw, err := base64.RawURLEncoding.DecodeString(ticket.Ticket)
		if err != nil || len(raw) != 16 || ticket.ExpiresInMS <= 0 || ticket.SessionID != sessionID || ticket.BlockID != blockID || ticket.Subprotocol != rex.DataProtocol || ticket.DataRefID != "terminal" {
			t.Fatal("invalid bootstrap ticket")
		}
		if sessions == nil {
			stream, _, err := websocket.Dial(ctx, url+"/api/data", &websocket.DialOptions{Subprotocols: []string{rex.DataProtocol}})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.CloseNow()
			if err := stream.Write(ctx, websocket.MessageBinary, termstream.Hello([16]byte(raw))); err != nil {
				t.Fatal(err)
			}
			_, message, err := stream.Read(ctx)
			if _, _, _, valid := termstream.ParseWelcome(message); err != nil || !valid {
				t.Fatalf("invalid data welcome: %v", err)
			}
			if _, message, err := stream.Read(ctx); err != nil || string(message) != blockID {
				t.Fatalf("ticket did not open the requested stream: %v", err)
			}
		}
	}
	for _, text := range []string{"nested", "flat"} {
		payload := map[string]any{"session_id": sessionID, "block_id": blockID}
		if text == "nested" {
			payload["args"] = map[string]string{"data": text}
		} else {
			payload["data"] = text
		}
		var result struct {
			Bytes int `json:"bytes_written"`
		}
		if err := conn.Call(ctx, rex.TerminalCreator+".write", payload, &result); err != nil {
			t.Fatal(err)
		}
		if result.Bytes != len(text) {
			t.Fatalf("write did not pass %q to Herdr", text)
		}
		select {
		case received := <-texts:
			if received != text {
				t.Fatalf("Herdr received %q, want %q", received, text)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
