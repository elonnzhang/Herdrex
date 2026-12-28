package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	rexpkg "github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/util"
)

func newFakeSSHUploads(t *testing.T, banner string) sshUploads {
	t.Helper()
	bin := t.TempDir()
	fake := filepath.Join(bin, "ssh")
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("for a; do last=$a; done\n")
	if banner != "" {
		b.WriteString("printf '%s' ")
		b.WriteString(util.ShellQuote(banner))
		b.WriteByte('\n')
	}
	b.WriteString("exec /bin/sh -c \"$last\"\n")
	if err := os.WriteFile(fake, []byte(b.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	return sshUploads{
		ssh:  fake,
		base: []string{"-o", "ControlPath=/nonexistent"},
		host: "fakehost",
	}
}

func TestSSHUploadsStoreAndHomeDir(t *testing.T) {
	s := newFakeSSHUploads(t, "Welcome to fakehost\nBanner line 2\n")
	tmp := t.TempDir()
	home := filepath.Join(t.TempDir(), "home-dir")
	t.Setenv("TMPDIR", tmp)
	t.Setenv("HOME", home)

	gotHome, err := s.HomeDir(t.Context())
	if err != nil {
		t.Fatalf("HomeDir: %v", err)
	}
	if gotHome != home {
		t.Fatalf("HomeDir = %q, want %q", gotHome, home)
	}

	payload := []byte{0x00, 0x01, 'h', 'i', '\r', '\n', 0xff}
	path, discard, err := s.Store(t.Context(), "upload.bin", payload)
	if err != nil {
		t.Fatalf("Store: %v", err)
	}
	if filepath.Base(path) != "upload.bin" || !strings.HasPrefix(path, tmp) {
		t.Fatalf("Store path = %q, want upload.bin under %s", path, tmp)
	}
	gotData, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", path, err)
	}
	if !bytes.Equal(gotData, payload) {
		t.Fatalf("stored bytes = %x, want %x", gotData, payload)
	}
	discard()
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("after discard, %s: %v; want it gone", filepath.Dir(path), err)
	}
}

// entry is a list_dir entry with the flags that are set.
func entry(name string, symlink, file bool) backend.Entry {
	e := backend.Entry{Name: name}
	if symlink {
		e.Symlink = &symlink
	}
	if file {
		e.File = &file
	}
	return e
}

func TestSSHUploadsListDir(t *testing.T) {
	s := newFakeSSHUploads(t, "Welcome banner\n")
	root := t.TempDir()

	// Create directories and tricky filenames.
	subDir := filepath.Join(root, "alpha dir")
	dashDir := filepath.Join(root, "-dashdir")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dashDir, 0o755); err != nil {
		t.Fatal(err)
	}
	specialFiles := []string{
		"line1\nline2",
		"trail\r",
		"a\nherdrex-dir-status:denied",
		"with spaces.txt",
		"-leading-dash",
		".hidden-file",
		"..double-dot",
	}
	for _, name := range specialFiles {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Symlinks: to dir, to file, and broken (which must be omitted).
	if err := os.Symlink(subDir, filepath.Join(root, "link-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "with spaces.txt"), filepath.Join(root, "link-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "does-not-exist"), filepath.Join(root, "broken-link")); err != nil {
		t.Fatal(err)
	}

	t.Run("files_true_tricky_names", func(t *testing.T) {
		res, err := s.ListDir(t.Context(), root, "", 2000, true)
		if err != nil {
			t.Fatalf("ListDir: %v", err)
		}
		if res.Status != "ok" {
			t.Fatalf("status = %q, want ok", res.Status)
		}
		if res.Truncated {
			t.Fatalf("unexpected truncation")
		}
		type flags struct{ File, Symlink bool }
		byName := make(map[string]flags, len(res.Entries))
		for _, e := range res.Entries {
			byName[e.Name] = flags{e.File != nil && *e.File, e.Symlink != nil && *e.Symlink}
		}
		for _, name := range specialFiles {
			ent, ok := byName[name]
			if !ok {
				t.Errorf("missing file %q in entries %+v", name, res.Entries)
				continue
			}
			if !ent.File || ent.Symlink {
				t.Errorf("entry %q = %+v, want File=true Symlink=false", name, ent)
			}
		}
		if ent, ok := byName["alpha dir"]; !ok || ent.File || ent.Symlink {
			t.Errorf("alpha dir = %+v (ok=%v)", ent, ok)
		}
		if ent, ok := byName["-dashdir"]; !ok || ent.File || ent.Symlink {
			t.Errorf("-dashdir = %+v (ok=%v)", ent, ok)
		}
		if ent, ok := byName["link-dir"]; !ok || ent.File || !ent.Symlink {
			t.Errorf("link-dir = %+v (ok=%v), want File=false Symlink=true", ent, ok)
		}
		if ent, ok := byName["link-file"]; !ok || !ent.File || !ent.Symlink {
			t.Errorf("link-file = %+v (ok=%v), want File=true Symlink=true", ent, ok)
		}
		if _, ok := byName["broken-link"]; ok {
			t.Errorf("broken-link must be omitted, got %+v", byName["broken-link"])
		}
	})

	t.Run("files_false_dirs_only", func(t *testing.T) {
		res, err := s.ListDir(t.Context(), root, "", 2000, false)
		if err != nil {
			t.Fatalf("ListDir: %v", err)
		}
		if res.Status != "ok" {
			t.Fatalf("status = %q, want ok", res.Status)
		}
		want := []backend.Entry{
			entry("-dashdir", false, false),
			entry("alpha dir", false, false),
			entry("link-dir", true, false),
		}
		if !reflect.DeepEqual(res.Entries, want) {
			t.Fatalf("entries = %+v, want %+v", res.Entries, want)
		}
	})

	t.Run("prefix_case_insensitive", func(t *testing.T) {
		res, err := s.ListDir(t.Context(), root, "LINK-", 2000, true)
		if err != nil {
			t.Fatalf("ListDir: %v", err)
		}
		want := []backend.Entry{
			entry("link-dir", true, false),
			entry("link-file", true, true),
		}
		if !reflect.DeepEqual(res.Entries, want) {
			t.Fatalf("entries = %+v, want %+v", res.Entries, want)
		}
	})

	t.Run("limit_truncation", func(t *testing.T) {
		res, err := s.ListDir(t.Context(), root, "", 2, true)
		if err != nil {
			t.Fatalf("ListDir: %v", err)
		}
		if res.Status != "ok" || !res.Truncated || len(res.Entries) != 2 {
			t.Fatalf("got status=%q truncated=%v len=%d, want ok/true/2", res.Status, res.Truncated, len(res.Entries))
		}
	})

	t.Run("directory_named_dash", func(t *testing.T) {
		parent := t.TempDir()
		dirNamedDash := filepath.Join(parent, "-")
		if err := os.Mkdir(dirNamedDash, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dirNamedDash, "inside.txt"), []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Invoke with relative "-" from parent with OLDPWD set to another dir so
		// we prove it enters "./-" rather than triggering `cd -` ($OLDPWD).
		t.Setenv("OLDPWD", root)
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(parent); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(wd) })

		res, err := s.ListDir(t.Context(), "-", "", 2000, true)
		if err != nil {
			t.Fatalf("ListDir(-): %v", err)
		}
		want := []backend.Entry{entry("inside.txt", false, true)}
		if res.Status != "ok" || !reflect.DeepEqual(res.Entries, want) {
			t.Fatalf("ListDir(-) = %+v, want ok with %+v", res, want)
		}
	})

	t.Run("error_classifications", func(t *testing.T) {
		// Broken symlink target dir -> missing.
		res, err := s.ListDir(t.Context(), filepath.Join(root, "broken-link"), "", 2000, true)
		if err != nil {
			t.Fatalf("broken symlink: %v", err)
		}
		if res.Status != "missing" {
			t.Errorf("broken symlink status = %q, want missing", res.Status)
		}

		// Regular file -> not_dir.
		regFile := filepath.Join(root, "with spaces.txt")
		res, err = s.ListDir(t.Context(), regFile, "", 2000, true)
		if err != nil {
			t.Fatalf("regular file: %v", err)
		}
		if res.Status != "not_dir" {
			t.Errorf("regular file status = %q, want not_dir", res.Status)
		}

		// Child beneath a regular file (/regular_file/child) -> not_dir.
		res, err = s.ListDir(t.Context(), filepath.Join(regFile, "child"), "", 2000, true)
		if err != nil {
			t.Fatalf("child of regular file: %v", err)
		}
		if res.Status != "not_dir" {
			t.Errorf("/regular_file/child status = %q, want not_dir", res.Status)
		}

		// Missing path under existing searchable dir -> missing.
		res, err = s.ListDir(t.Context(), filepath.Join(root, "no-such-dir", "deep"), "", 2000, true)
		if err != nil {
			t.Fatalf("missing dir: %v", err)
		}
		if res.Status != "missing" {
			t.Errorf("missing dir status = %q, want missing", res.Status)
		}

		// Unsearchable ancestor dir -> denied.
		if os.Geteuid() != 0 {
			locked := filepath.Join(root, "locked")
			if err := os.Mkdir(locked, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(locked, "sub"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(locked, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

			res, err = s.ListDir(t.Context(), filepath.Join(locked, "sub", "deep"), "", 2000, true)
			if err != nil {
				t.Fatalf("unsearchable ancestor: %v", err)
			}
			if res.Status != "denied" {
				t.Errorf("unsearchable ancestor status = %q, want denied", res.Status)
			}
		}
	})
}

func assertRexError(t *testing.T, err error, wantCode string, wantStatus int) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %q (%d), got nil", wantCode, wantStatus)
	}
	var re *rexpkg.Error
	if !errors.As(err, &re) {
		t.Fatalf("expected *rex.Error, got %T (%v)", err, err)
	}
	if re.Code != wantCode || re.Status != wantStatus {
		t.Fatalf("error = (%q, %d, %q), want (%q, %d)", re.Code, re.Status, re.Message, wantCode, wantStatus)
	}
}

func TestSSHUploadsStatRegular(t *testing.T) {
	s := newFakeSSHUploads(t, "Welcome banner\n")
	dir := t.TempDir()

	t.Run("old_regular_file", func(t *testing.T) {
		p := filepath.Join(dir, "old.txt")
		if err := os.WriteFile(p, []byte("hello world!"), 0o644); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-10 * time.Minute).Truncate(time.Second).UTC()
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		meta, err := s.StatRegular(t.Context(), p)
		if err != nil {
			t.Fatalf("StatRegular: %v", err)
		}
		if meta.Size != 12 {
			t.Errorf("Size = %d, want 12", meta.Size)
		}
		if !meta.ModTime.Equal(oldTime) {
			t.Errorf("ModTime = %v, want %v", meta.ModTime, oldTime)
		}
	})

	t.Run("symlink_to_regular_file", func(t *testing.T) {
		target := filepath.Join(dir, "real-target.bin")
		if err := os.WriteFile(target, []byte("12345"), 0o644); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-5 * time.Minute).Truncate(time.Second).UTC()
		if err := os.Chtimes(target, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "sym-target")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		meta, err := s.StatRegular(t.Context(), link)
		if err != nil {
			t.Fatalf("StatRegular(symlink): %v", err)
		}
		if meta.Size != 5 {
			t.Errorf("Size = %d, want 5 (target size, not symlink length)", meta.Size)
		}
		if !meta.ModTime.Equal(oldTime) {
			t.Errorf("ModTime = %v, want %v", meta.ModTime, oldTime)
		}
	})

	t.Run("mtime_zero_epoch", func(t *testing.T) {
		p := filepath.Join(dir, "epoch.txt")
		if err := os.WriteFile(p, []byte("epoch"), 0o644); err != nil {
			t.Fatal(err)
		}
		epoch := time.Unix(0, 0).UTC()
		if err := os.Chtimes(p, epoch, epoch); err != nil {
			t.Fatal(err)
		}
		meta, err := s.StatRegular(t.Context(), p)
		if err != nil {
			t.Fatalf("StatRegular(epoch): %v", err)
		}
		if meta.Size != 5 {
			t.Errorf("Size = %d, want 5", meta.Size)
		}
		if meta.ModTime.IsZero() {
			t.Fatalf("ModTime.IsZero() is true; valid mtime==0 must be 1970-01-01T00:00:00Z, not zero time.Time")
		}
		if !meta.ModTime.Equal(epoch) {
			t.Errorf("ModTime = %v, want %v", meta.ModTime, epoch)
		}
	})

	t.Run("fresh_same_second_file", func(t *testing.T) {
		p := filepath.Join(dir, "fresh.txt")
		if err := os.WriteFile(p, []byte("fresh"), 0o644); err != nil {
			t.Fatal(err)
		}
		meta, err := s.StatRegular(t.Context(), p)
		if err != nil {
			t.Fatalf("StatRegular(fresh): %v", err)
		}
		if meta.Size != 5 {
			t.Errorf("Size = %d, want 5", meta.Size)
		}
		if age := time.Since(meta.ModTime); age >= time.Second || age < -time.Second {
			t.Errorf("time.Since(ModTime) = %v, want < 1s for same-second remote write", age)
		}
	})

	t.Run("non_regular_dir_and_fifo", func(t *testing.T) {
		_, err := s.StatRegular(t.Context(), dir)
		assertRexError(t, err, rexpkg.CodeBadRequest, 400)

		fifo := filepath.Join(dir, "pipe.fifo")
		makeTestFIFO(t, fifo)
		_, err = s.StatRegular(t.Context(), fifo)
		assertRexError(t, err, rexpkg.CodeBadRequest, 400)
	})

	t.Run("missing_and_broken_symlink", func(t *testing.T) {
		_, err := s.StatRegular(t.Context(), filepath.Join(dir, "does-not-exist"))
		assertRexError(t, err, rexpkg.CodeNotFound, 404)

		broken := filepath.Join(dir, "broken-stat-link")
		if err := os.Symlink(filepath.Join(dir, "nowhere"), broken); err != nil {
			t.Fatal(err)
		}
		_, err = s.StatRegular(t.Context(), broken)
		assertRexError(t, err, rexpkg.CodeNotFound, 404)
	})

	t.Run("unreadable_and_unsearchable_ancestor", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("running as root bypasses chmod 000")
		}
		secret := filepath.Join(dir, "secret.txt")
		if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(secret, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(secret, 0o600) })

		_, err := s.StatRegular(t.Context(), secret)
		assertRexError(t, err, rexpkg.CodeRefused, 403)

		locked := filepath.Join(dir, "noexec")
		if err := os.Mkdir(locked, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(locked, "inside.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

		_, err = s.StatRegular(t.Context(), filepath.Join(locked, "inside.txt"))
		assertRexError(t, err, rexpkg.CodeRefused, 403)
	})

	t.Run("stat_unavailable_wc_fallback", func(t *testing.T) {
		// Fake ssh whose PATH shadows `stat` with a failing stub to exercise wc -c fallback.
		stubDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(stubDir, "stat"), []byte("#!/bin/sh\nexit 127\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		fake := filepath.Join(t.TempDir(), "ssh")
		script := "#!/bin/sh\nfor a; do last=$a; done\nPATH=" + util.ShellQuote(stubDir+":"+os.Getenv("PATH")) + " exec /bin/sh -c \"$last\"\n"
		if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		sNoStat := sshUploads{ssh: fake, host: "nostat"}

		p := filepath.Join(dir, "fallback.bin")
		if err := os.WriteFile(p, []byte("abcdefg"), 0o644); err != nil {
			t.Fatal(err)
		}
		meta, err := sNoStat.StatRegular(t.Context(), p)
		if err != nil {
			t.Fatalf("StatRegular fallback: %v", err)
		}
		if meta.Size != 7 {
			t.Errorf("Size = %d, want 7", meta.Size)
		}
		if !meta.ModTime.IsZero() {
			t.Errorf("ModTime = %v, want zero time.Time when stat is unavailable", meta.ModTime)
		}
	})
}

func TestSSHUploadsReadRegular(t *testing.T) {
	s := newFakeSSHUploads(t, "Login banner\nSome motd line\n")
	dir := t.TempDir()

	t.Run("binary_content_and_banner_ignored", func(t *testing.T) {
		want := make([]byte, 0, 512)
		for i := range 256 {
			want = append(want, byte(i))
		}
		want = append(want, []byte("\nherdrex-file-start:\nafter-inner-marker\r\n\x00tail")...)
		p := filepath.Join(dir, "payload.bin")
		if err := os.WriteFile(p, want, 0o644); err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err := s.ReadRegular(t.Context(), p, &got); err != nil {
			t.Fatalf("ReadRegular: %v", err)
		}
		if !bytes.Equal(got.Bytes(), want) {
			t.Fatalf("ReadRegular bytes mismatch: got %d bytes, want %d bytes", got.Len(), len(want))
		}
	})

	t.Run("fifo_rejected_without_hanging", func(t *testing.T) {
		fifo := filepath.Join(dir, "read.fifo")
		makeTestFIFO(t, fifo)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		var got bytes.Buffer
		err := s.ReadRegular(ctx, fifo, &got)
		if err == nil {
			t.Fatalf("ReadRegular(fifo) succeeded, want error")
		}
		if ctx.Err() != nil {
			t.Fatalf("ReadRegular(fifo) hung until timeout: %v", ctx.Err())
		}
		if got.Len() != 0 {
			t.Errorf("ReadRegular(fifo) wrote %d bytes, want 0", got.Len())
		}
	})
}

func TestMarkerWriterOneByteChunks(t *testing.T) {
	var dst bytes.Buffer
	mw := &markerWriter{mark: []byte(sshReadMark), dst: &dst}
	// Include a partial false-start of the marker before the real marker.
	stream := append([]byte("Welcome banner\nherdrex-file-start:notyet\n"+sshReadMark), []byte{0x00, 0x01, 'o', 'k', '\r', '\n', 0xff}...)
	for i := range stream {
		n, err := mw.Write(stream[i : i+1])
		if err != nil || n != 1 {
			t.Fatalf("Write byte %d: n=%d err=%v", i, n, err)
		}
	}
	if !mw.found {
		t.Fatalf("marker not found")
	}
	want := []byte{0x00, 0x01, 'o', 'k', '\r', '\n', 0xff}
	if !bytes.Equal(dst.Bytes(), want) {
		t.Fatalf("dst = %x, want %x", dst.Bytes(), want)
	}
}

type stubListener struct {
	addr net.Addr
}

func (l stubListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (l stubListener) Close() error              { return nil }
func (l stubListener) Addr() net.Addr            { return l.addr }

type stubAddr struct {
	network string
	value   string
}

func (a stubAddr) Network() string { return a.network }
func (a stubAddr) String() string  { return a.value }

func TestListenerStatuses(t *testing.T) {
	t.Run("primary_first_and_tcp", func(t *testing.T) {
		lns := []net.Listener{
			stubListener{addr: stubAddr{"tcp", "127.0.0.1:7388"}},
			stubListener{addr: stubAddr{"tcp", "192.168.1.5:7388"}},
		}
		urls := []string{"http://127.0.0.1:7388", "http://192.168.1.5:7388"}
		got := listenerStatuses(lns, urls, "http://192.168.1.5:7388", "")
		if len(got) != 2 {
			t.Fatalf("len = %d, want 2", len(got))
		}
		if got[0]["endpoint"] != "192.168.1.5:7388" || got[0]["transport"] != "tcp" || got[0]["primary"] != true {
			t.Errorf("got[0] = %+v, want primary 192.168.1.5:7388 tcp", got[0])
		}
		if !reflect.DeepEqual(got[0]["addresses"], []string{"192.168.1.5:7388"}) {
			t.Errorf("got[0].addresses = %+v", got[0]["addresses"])
		}
		if got[1]["endpoint"] != "127.0.0.1:7388" || got[1]["transport"] != "tcp" {
			t.Errorf("got[1] = %+v, want 127.0.0.1:7388 tcp", got[1])
		}
		if _, hasPrimary := got[1]["primary"]; hasPrimary {
			t.Errorf("secondary listener should not have primary key: %+v", got[1])
		}
	})

	t.Run("unix_socket", func(t *testing.T) {
		sockPath := "/tmp/herdrex-test/rex.sock"
		u := unixURL(sockPath)
		lns := []net.Listener{
			stubListener{addr: stubAddr{"unix", sockPath}},
		}
		got := listenerStatuses(lns, []string{u}, u, "")
		if len(got) != 1 {
			t.Fatalf("len = %d, want 1", len(got))
		}
		if got[0]["transport"] != "unix" || got[0]["endpoint"] != u || got[0]["primary"] != true {
			t.Errorf("got[0] = %+v, want unix primary %q", got[0], u)
		}
		if !reflect.DeepEqual(got[0]["addresses"], []string{sockPath}) {
			t.Errorf("got[0].addresses = %+v, want [%s]", got[0]["addresses"], sockPath)
		}
	})

	t.Run("tailnet_listener_carries_admission", func(t *testing.T) {
		lns := []net.Listener{
			stubListener{addr: stubAddr{"tcp", "127.0.0.1:7388"}},
			stubListener{addr: stubAddr{"tcp", "100.66.0.1:7388"}},
		}
		urls := []string{"http://127.0.0.1:7388", "http://100.66.0.1:7388"}
		got := listenerStatuses(lns, urls, urls[0], "tailscale_owner")
		if got[0]["transport"] != "tcp" || got[0]["admission"] != "anonymous" {
			t.Errorf("loopback listener = %+v; want tcp anonymous", got[0])
		}
		if got[1]["transport"] != "tailscale" || got[1]["admission"] != "tailscale_owner" {
			t.Errorf("tailnet listener = %+v; want tailscale tailscale_owner", got[1])
		}
	})

	t.Run("expiring_allowFor_keeps_base_listener_primary", func(t *testing.T) {
		lns := []net.Listener{
			stubListener{addr: stubAddr{"tcp", "127.0.0.1:7388"}},
			stubListener{addr: stubAddr{"tcp", "192.168.1.5:7388"}},
		}
		urls := []string{"http://127.0.0.1:7388", "http://192.168.1.5:7388"}
		allowed, err := util.ParseAllow([]string{"192.168.1.0/24"})
		if err != nil {
			t.Fatal(err)
		}
		pub := firstPublic(urls, allowed)
		if pub != "http://192.168.1.5:7388" {
			t.Fatalf("firstPublic = %q, want LAN URL", pub)
		}

		// Without --allow-for: LAN listener is primary.
		noExpiry := listenerStatuses(lns, urls, primaryListenerURL(urls, pub, 0), "")
		if noExpiry[0]["endpoint"] != "192.168.1.5:7388" || noExpiry[0]["primary"] != true {
			t.Errorf("allowFor=0: primary = %+v, want LAN listener", noExpiry[0])
		}

		// With --allow-for > 0: base listener (urls[0]) remains primary.
		withExpiry := listenerStatuses(lns, urls, primaryListenerURL(urls, pub, time.Hour), "")
		if withExpiry[0]["endpoint"] != "127.0.0.1:7388" || withExpiry[0]["primary"] != true {
			t.Errorf("allowFor=1h: primary = %+v, want base loopback listener", withExpiry[0])
		}
		if withExpiry[1]["endpoint"] != "192.168.1.5:7388" {
			t.Errorf("allowFor=1h: secondary = %+v, want LAN listener", withExpiry[1])
		}
		if _, hasPrimary := withExpiry[1]["primary"]; hasPrimary {
			t.Errorf("allowFor=1h: LAN listener must not be marked primary: %+v", withExpiry[1])
		}
	})
}
