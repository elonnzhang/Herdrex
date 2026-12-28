package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/elonnzhang/herdrex/pkg/util"
)

func TestResolveAddr(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		want    string
		wantErr bool
	}{
		{args: nil, want: "127.0.0.1:7388"},
		{args: []string{"--port", "1234"}, want: "127.0.0.1:1234"},
		{args: []string{"--lan", "--port", "1234"}, want: "127.0.0.1:1234"},
		{args: []string{"--ip", "192.168.1.5", "--lan"}, want: "192.168.1.5:7388"},
		{args: []string{"--ip", "100.64.0.9"}, want: "100.64.0.9:7388"},
		{args: []string{"--listen", "100.64.0.9:7392"}, want: "100.64.0.9:7392"},
		{args: []string{"--listen", "100.64.0.9:7392", "--port", "1"}, wantErr: true},
		{args: []string{"--listen", "100.64.0.9:7392", "--ip", "1.2.3.4"}, wantErr: true},
		{args: []string{"--listen", "nonsense"}, wantErr: true},
		{args: []string{"--port", "70000"}, wantErr: true},
		{args: []string{"--ip", "nonsense"}, wantErr: true},
	} {
		cmd := command()
		cmd.SetArgs(normalizeLANArgs(tc.args))
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		var got netip.AddrPort
		var err error
		cmd.RunE = func(cmd *cobra.Command, _ []string) error {
			o := options{}
			o.ip, _ = cmd.Flags().GetString("ip")
			o.listen, _ = cmd.Flags().GetString("listen")
			o.port, _ = cmd.Flags().GetInt("port")
			got, err = resolveAddr(cmd, o)
			return nil
		}
		if e := cmd.Execute(); e != nil {
			t.Fatalf("%v: %v", tc.args, e)
		}
		if (err != nil) != tc.wantErr {
			t.Errorf("%v: %v (error %v), want error %v", tc.args, got, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && got.String() != tc.want {
			t.Errorf("%v: %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestDefaultPorts(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want int
	}{
		{nil, 7388},
		{[]string{"herdr"}, 7388},
		{[]string{"hc"}, 7389},
		{[]string{"tmux"}, 7390},
		{[]string{"--remote", "ssh://host"}, 17388},
		{[]string{"herdr", "--remote", "ssh://host"}, 17388},
		{[]string{"hc", "--remote", "ssh://host"}, 17389},
		{[]string{"tmux", "--remote", "ssh://host"}, 17390},
	} {
		h, _, err := parseHost(tc.args...)
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if got := h.opts().port; got != tc.want || !h.opts().autoPort {
			t.Errorf("%v: port %d auto %v, want %d auto", tc.args, got, h.opts().autoPort, tc.want)
		}
	}
}

func TestCandidatePorts(t *testing.T) {
	for _, tc := range []struct {
		port   int
		auto   bool
		remote bool
		want   []uint16
	}{
		{7389, true, false, []uint16{7389, 7395, 7396, 7397, 7398, 7399, 7400}},
		{17390, true, true, []uint16{17390, 17395, 17396, 17397, 17398, 17399, 17400}},
		{7396, false, false, []uint16{7396}},
		{7396, true, false, []uint16{7396, 7395, 7397, 7398, 7399, 7400}},
	} {
		o := &options{port: tc.port, autoPort: tc.auto}
		if got := candidatePorts(o, tc.remote); !slices.Equal(got, tc.want) {
			t.Errorf("candidatePorts(%d, auto %v, remote %v) = %v, want %v", tc.port, tc.auto, tc.remote, got, tc.want)
		}
	}
}

func TestRewriteLAN(t *testing.T) {
	for _, tc := range []struct{ in, want []string }{
		{nil, []string{}},
		{[]string{"--lan"}, []string{"--lan=bare"}},
		{[]string{"--lan", "192"}, []string{"--lan=192"}},
		{[]string{"--lan", "--port", "1"}, []string{"--lan=bare", "--port", "1"}},
		{[]string{"--lan", "10", "--lan", "ipv6"}, []string{"--lan=10", "--lan=ipv6"}},
		{[]string{"--lan", "10.0.0.0/8", "--allow", "all"}, []string{"--lan=10.0.0.0/8", "--allow", "all"}},
		{[]string{"--lan=192", "--lan"}, []string{"--lan=192", "--lan=bare"}},
		{[]string{"--", "--lan", "192"}, []string{"--", "--lan", "192"}}, // after -- nothing is a flag
	} {
		if got := rewriteLAN(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("rewriteLAN(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// --ts admits only what tailscaled says. Startup fails when tailscaled is
// installed but unusable, tagged, or not signed in; it serves unidentified
// only when no tailscaled socket was found at all.
func TestTailnetGateChoice(t *testing.T) {
	oldGate := newTailnetGate
	t.Cleanup(func() { newTailnetGate = oldGate })
	oldOut, oldFlags := log.Writer(), log.Flags()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(oldOut); log.SetFlags(oldFlags) })

	tailnet := netip.MustParseAddrPort("100.64.0.9:7389")
	loopback := netip.MustParseAddrPort("127.0.0.1:7389")
	gate := &util.TailnetGate{}
	for _, tc := range []struct {
		name            string
		addrs           []netip.AddrPort
		socket          string
		allowIdentified bool
		err             error
		wantGate        bool
		wantErr         string // a substring of the error, or ""
		wantCalls       int
		wantLog         string
	}{
		{name: "no tailnet address", addrs: []netip.AddrPort{loopback}},
		{name: "socket flag without --ts", addrs: []netip.AddrPort{loopback}, socket: "/tmp/x.sock", wantErr: "--tailscaled-socket needs a Tailscale address"},
		{name: "identified flag without --ts", addrs: []netip.AddrPort{loopback}, allowIdentified: true, wantErr: "--tailnet-allow-identified needs a Tailscale address"},
		{
			name: "not installed", addrs: []netip.AddrPort{tailnet}, err: &util.TailscaledNotFoundError{},
			wantCalls: 1, wantLog: "every tailnet device that can reach this machine may connect",
		},
		{
			name: "not installed with a socket", addrs: []netip.AddrPort{tailnet}, socket: "/tmp/x.sock",
			err: &util.TailscaledNotFoundError{}, wantErr: "no socket found", wantCalls: 1,
		},
		{
			name: "socket does not answer", addrs: []netip.AddrPort{tailnet}, socket: "/tmp/x.sock",
			err: &util.TailscaledUnavailableError{Socket: "/tmp/x.sock", Err: errors.New("boom")}, wantErr: "boom", wantCalls: 1,
		},
		{
			name: "tagged host", addrs: []netip.AddrPort{tailnet},
			err: &util.TaggedHostError{Tags: []string{"tag:ci"}}, wantErr: "this host is tagged", wantCalls: 1,
		},
		{
			name: "unsigned host", addrs: []netip.AddrPort{tailnet},
			err: &util.TailscaledSignedOutError{Socket: "/tmp/x.sock"}, wantErr: "is not signed in", wantCalls: 1,
		},
		{name: "owner", addrs: []netip.AddrPort{tailnet}, err: nil, wantGate: true, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf.Reset()
			calls := 0
			newTailnetGate = func(_ context.Context, socket string, allowIdentified bool) (*util.TailnetGate, error) {
				calls++
				if socket != tc.socket || allowIdentified != tc.allowIdentified {
					t.Errorf("newTailnetGate(%q, %v); want (%q, %v)", socket, allowIdentified, tc.socket, tc.allowIdentified)
				}
				if tc.err != nil {
					return nil, tc.err
				}
				return gate, nil
			}
			o := &options{tsSocket: tc.socket, tsAllowIdentified: tc.allowIdentified}
			g, err := tailnetGate(context.Background(), "hx", tc.addrs, o)
			if calls != tc.wantCalls {
				t.Errorf("newTailnetGate calls = %d; want %d", calls, tc.wantCalls)
			}
			switch {
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v; want it to contain %q", err, tc.wantErr)
				}
				if g != nil {
					t.Errorf("gate = %v; want nil", g)
				}
			case err != nil:
				t.Fatalf("err = %v", err)
			case tc.wantGate && g == nil:
				t.Fatal("gate = nil; want one")
			case !tc.wantGate && g != nil:
				t.Fatalf("gate = %v; want nil", g)
			}
			if tc.wantLog != "" && !strings.Contains(buf.String(), tc.wantLog) {
				t.Errorf("log:\n%s\nwant it to mention %q", buf.String(), tc.wantLog)
			}
		})
	}
}

func TestLogListeningAndAdmission(t *testing.T) {
	oldName, oldColor := util.TailscaleName, colorOK
	t.Cleanup(func() { util.TailscaleName, colorOK = oldName, oldColor })
	colorOK = func() bool { return false }
	util.TailscaleName = func(_ context.Context, a netip.Addr) string {
		if a == netip.MustParseAddr("100.66.0.1") {
			return "mac.tail.ts.net"
		}
		return ""
	}
	urls := []string{"http://127.0.0.1:7395", "http://100.66.0.1:7395", "http://100.66.0.2:7395"}
	var buf bytes.Buffer
	log.SetOutput(&buf)
	log.SetFlags(log.LstdFlags)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	logListening("hx", urls, tailscaleNames(context.Background(), urls), "hc: sock")
	var addrs []netip.AddrPort
	for _, u := range urls {
		ap, _ := urlAddr(u)
		addrs = append(addrs, ap)
	}
	logAdmission("hx", addrs, util.AllowList{}, "")
	indent := strings.Repeat(" ", len("2006/01/02 15:04:05 "))
	var got []string
	for line := range strings.Lines(buf.String()) {
		if !strings.HasPrefix(line, " ") {
			line = line[len(indent):]
		}
		got = append(got, line)
	}
	want := []string{
		"hx listening on http://127.0.0.1:7395\n",
		indent + "(hc: sock)\n",
		"hx listening on http://mac.tail.ts.net:7395\n",
		indent + "(100.66.0.1; hc: sock)\n",
		"hx listening on http://100.66.0.2:7395\n",
		indent + "(hc: sock)\n",
		"hx: no authentication on 100.66.0.1, 100.66.0.2; every tailnet device that can reach them can use every pane\n",
	}
	if !slices.Equal(got, want) {
		t.Errorf("log:\n%s\nwant:\n%s", strings.Join(got, ""), strings.Join(want, ""))
	}
}
