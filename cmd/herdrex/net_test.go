package main

import (
	"bytes"
	"context"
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
