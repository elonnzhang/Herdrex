// Command liveprobe probes a running herdrex over Rex: status, a new
// session, a shell command round trip, pwd and list_dir. It destroys the
// session it made; point it only at an isolated bridge.
//
//	liveprobe http://127.0.0.1:7391
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
)

func main() {
	if len(os.Args) != 2 || os.Args[1] == "" {
		fmt.Fprintln(os.Stderr, "usage: liveprobe URL")
		os.Exit(2)
	}
	url := os.Args[1]
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var c *rexcli.Conn
	var err error
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(300 * time.Millisecond) {
		if c, err = rexcli.Dial(ctx, url, &rexcli.Options{Kind: "cli", Name: "liveprobe"}); err == nil {
			break
		}
		if time.Now().After(deadline) {
			fail("dial %s: %v", url, err)
		}
	}
	defer c.Close()
	call := func(method string, p any) map[string]any {
		var out map[string]any
		t0 := time.Now()
		if err := c.Call(ctx, method, p, &out); err != nil {
			fail("%s: %v", method, err)
		}
		fmt.Printf("  %-36s ok (%v)\n", method, time.Since(t0).Round(time.Millisecond))
		return out
	}
	st := call("server.status", nil)
	fmt.Printf("    host_id=%v\n", st["host_id"])
	created := call("session.create", map[string]any{"label": "hxlive", "initial_windows": []map[string]any{{"layout": map[string]any{"block": map[string]any{
		"flavor": "com.superlogical.terminal.shell", "options": map[string]any{"cwd": "/tmp"},
	}}}}})
	sid := created["session_id"].(string)
	bid := created["initial_windows"].([]any)[0].(map[string]any)["block_ids"].([]any)[0].(string)
	defer func() {
		var out map[string]any
		if err := c.Call(context.Background(), "session.destroy", map[string]any{"session_id": sid}, &out); err != nil {
			fmt.Println("  session.destroy:", err)
		} else {
			fmt.Println("  session.destroy                      ok")
		}
	}()
	list := call("session.list", nil)
	b, _ := json.Marshal(list["sessions"])
	if !strings.Contains(string(b), "hxlive") {
		fail("session.list lacks hxlive: %s", b)
	}
	call("session.attach", map[string]any{"session_id": sid})
	stream, err := c.Terminal(ctx, sid, bid)
	if err != nil {
		fail("terminal stream: %v", err)
	}
	defer stream.Close()
	call("com.superlogical.terminal.write", map[string]any{"session_id": sid, "block_id": bid, "data": "echo hxlive_$((20+22)) on $(uname -n)\r"})
	var content string
	t0 := time.Now()
	for time.Since(t0) < 15*time.Second {
		var fm map[string]any
		if err := c.Call(ctx, "com.superlogical.terminal.format", map[string]any{"session_id": sid, "block_id": bid}, &fm); err == nil {
			content, _ = fm["content"].(string)
			if strings.Contains(content, "hxlive_42 on") {
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, line := range strings.Split(content, "\n") {
		if strings.Contains(line, "hxlive_42 on") && !strings.Contains(line, "echo") {
			fmt.Printf("  shell round trip                     ok (%v): %q\n", time.Since(t0).Round(time.Millisecond), strings.TrimSpace(line))
			goto pwd
		}
	}
	fail("shell output not seen; screen:\n%s", content)
pwd:
	pw := call("com.superlogical.terminal.pwd", map[string]any{"session_id": sid, "block_id": bid})
	fmt.Printf("    pwd=%v\n", pw["pwd"])
	ld := call("com.superlogical.terminal.list_dir", map[string]any{"session_id": sid, "block_id": bid, "path": "/etc", "prefix": "os-rel", "files": true})
	fmt.Printf("    list_dir /etc os-rel*: home=%v status=%v entries=%v\n", ld["home"], ld["status"], ld["entries"])
	fmt.Println("PASS")
}

func fail(f string, a ...any) {
	fmt.Printf("FAIL: "+f+"\n", a...)
	os.Exit(1)
}
