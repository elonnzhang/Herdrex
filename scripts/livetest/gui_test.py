#!/usr/bin/env python3
"""Drive Rex.app against a running herdrex bridge, check each step with rex.

    gui_test.py [--url http://127.0.0.1:7399] [--shots DIR] [--remove-host]

Every Rex.app operation goes through LCU (computer use): clicks on its
buttons, its shortcuts, its command palette, and typing. After each one the
rex CLI reads the bridge's state (session.view, rex capture) to check that
the operation reached the backend. A screenshot of each step goes to --shots.

The bridge must already serve --url; nothing here starts or stops it. The
host is added to Rex.app if Rex.app is not connected to it yet. Rex.app's
host filter is narrowed to that host for the run and restored afterwards.
--remove-host removes the host from Rex.app at the end.

Needs: lcu (with Rex allowed: `lcu apps allow Rex`), an unlocked screen,
and the rex CLI (REX, or rex on PATH, or the one inside Rex.app).
"""

import argparse, base64, json, os, re, shutil, subprocess, sys, time
from urllib.parse import urlparse

REX_APP_CLI = os.path.expanduser(
    "~/Library/Application Support/com.superlogical.rex/RexServer/Versions/Current/"
    "Rex Server.app/Contents/MacOS/rex")


class LCU:
    """One `lcu mcp` session; js() runs code in its persistent cua_repl."""

    def __init__(self):
        self.p = subprocess.Popen(["lcu", "mcp"], stdin=subprocess.PIPE,
                                  stdout=subprocess.PIPE, text=True)
        self.n = 0
        self._call("initialize", {"protocolVersion": "2025-06-18",
                                  "capabilities": {"elicitation": {}},
                                  "clientInfo": {"name": "herdrex-gui-test", "version": "0"}})
        self._send({"jsonrpc": "2.0", "method": "notifications/initialized"})

    def _send(self, o):
        self.p.stdin.write(json.dumps(o) + "\n")
        self.p.stdin.flush()

    def _call(self, method, params):
        self.n += 1
        self._send({"jsonrpc": "2.0", "id": self.n, "method": method, "params": params})
        while True:
            line = self.p.stdout.readline()
            if not line:
                raise RuntimeError("lcu mcp exited")
            msg = json.loads(line)
            if msg.get("id") == self.n and "method" not in msg:
                return msg
            if "method" in msg and "id" in msg:  # elicitation: approve
                self._send({"jsonrpc": "2.0", "id": msg["id"],
                            "result": {"action": "accept", "content": {}}})

    def js(self, code, title="Operating Rex", timeout_ms=60000):
        r = self._call("tools/call", {"name": "js", "arguments":
                                      {"title": title, "code": code, "timeout_ms": timeout_ms}})
        if "error" in r:
            raise RuntimeError(json.dumps(r["error"]))
        text = "\n".join(c.get("text", "") for c in r["result"].get("content", [])
                         if c["type"] == "text")
        if r["result"].get("isError"):
            raise RuntimeError(text[-2000:])
        return text

    def close(self):
        self.p.stdin.close()
        self.p.wait(5)


HELPERS = r"""
globalThis.app = await cua.getApp("com.superlogical.rex");
globalThis.ax = async () => await app.getAXState({emit: false, disableDiffing: true});
globalThis.idxOf = (s, re) => {
  for (const l of s.split("\n")) {
    const m = l.match(/^\s*(\d+) (.*)$/);
    if (m && re.test(m[2])) return +m[1];
  }
  return -1;
};
globalThis.findAll = async (re) => {
  const out = [];
  for (const l of (await ax()).split("\n")) {
    const m = l.match(/^\s*(\d+) (.*)$/);
    if (m && re.test(m[2])) out.push([+m[1], m[2]]);
  }
  return out;
};
globalThis.clickOn = async (re) => {
  const all = await findAll(re);
  if (!all.length) throw new Error("no element matches " + re);
  await app.click(all[0][0]);
  return all[0][1];
};
globalThis.escapeRe = (t) => t.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
// Escape does not close Rex's menus; their Cancel action does.
globalThis.closeMenus = async () => {
  for (let i = 0; i < 4; i++) {
    const s = await ax();
    const k = idxOf(s, /Secondary Actions: Cancel, Pick$/);
    if (k < 0) return s;
    await app.performSecondaryAction(k, "Cancel");
  }
  throw new Error("a menu stays open");
};
// menu("View", "Restore Pane|Zoom Pane") clicks the first enabled item of
// those names; Rex renames some items with the state and the tab layout.
globalThis.menu = async (top, item) => {
  let s = await closeMenus();
  const t = idxOf(s, new RegExp("^" + top + "$"));
  if (t < 0) throw new Error("no menu " + top);
  await app.click(t);
  s = await ax();
  const names = item.split("|").map(escapeRe).join("|");
  const k = idxOf(s, new RegExp("^(" + names + "), ID: performManagedItem"));
  if (k < 0) {
    await closeMenus();
    throw new Error(top + " > " + item + " is missing or disabled");
  }
  await app.click(k);
};
// menuWhenEnabled focuses the next pane until top > item is enabled, then
// clicks it: Move Pane Left is disabled on the leftmost pane, and so on.
globalThis.menuWhenEnabled = async (top, item, tries = 8) => {
  for (let i = 0; i < tries; i++) {
    try {
      return await menu(top, item);
    } catch (e) {
      if (!/missing or disabled/.test(e.message)) throw e;
    }
    await menu("View", "Focus Next Pane");
  }
  throw new Error(top + " > " + item + " stays disabled on every pane");
};
// settle closes menus and popovers left open. The host filter popover only
// takes Escape once it is key, so it is clicked first; the palette is key
// already, and a click inside it could run a command.
globalThis.settle = async () => {
  let s = await closeMenus();
  for (let i = 0; i < 4; i++) {
    const d = idxOf(s, /^system dialog/);
    if (d < 0) break;
    if (new RegExp("^\\s*" + (d + 1) + " container\\s*$", "m").test(s)) await app.click(d + 1);
    await app.pressKey("Escape");
    s = await ax();
  }
  if (idxOf(s, /^system dialog/) >= 0) throw new Error("a dialog stays open");
  return s;
};
globalThis.palette = async (title) => {
  await closeMenus();
  await app.pressKey("super+shift+p");
  await app.typeText(title);
  await app.pressKey("Return");
};
globalThis.answer = async (text) => {
  await app.pressKey("super+a");
  await app.typeText(text);
  await app.pressKey("Return");
};
// removeHost removes only the host named name: Remove Host lists every host
// with the first one selected, so Return is pressed only once the selected
// row is that host, and a confirmation is accepted only if it names it.
globalThis.removeHost = async (name) => {
  await palette("Remove Host");
  await app.typeText(name);
  let s = await ax();
  const want = "row (selected) Remove " + name + "…";
  if (!s.split("\n").some(l => l.trim().replace(/^\d+ /, "") === want)) {
    await settle();
    throw new Error("Remove Host does not select " + name + "; nothing removed");
  }
  await app.pressKey("Return");
  s = await ax();
  const k = idxOf(s, /^button (Remove|Delete)\b/);
  if (k >= 0) {
    if (!s.includes(name)) {
      await settle();
      throw new Error("the confirmation does not name " + name + "; nothing removed");
    }
    await app.click(k);
  }
  return await settle();
};
globalThis.title = async () => (await ax()).match(/^Window: "(.*)", App/m)?.[1] ?? "";
"""


class Unsupported(Exception):
    """The backend answers not_supported: a documented limit, not a failure."""


class Test:
    def __init__(self, a):
        self.url = a.url.rstrip("/")
        self.server = urlparse(self.url).netloc
        self.host = urlparse(self.url).hostname
        self.shots = a.shots
        os.makedirs(self.shots, exist_ok=True)
        self.rex_bin = os.environ.get("REX") or shutil.which("rex") or REX_APP_CLI
        self.lcu = LCU()
        self.n = 0
        self.failed = []
        self.skipped = []
        self.sid = None

    # rex CLI against the bridge, with no local Rex server involved.
    def rex(self, *args, check=True):
        env = {k: v for k, v in os.environ.items() if not k.startswith("REX_")}
        r = subprocess.run([self.rex_bin, "--autostart=false", "--color=never", "-S", self.server, *args],
                           capture_output=True, text=True, env=env, timeout=30)
        if check and r.returncode:
            msg = f"rex {' '.join(args)}: {r.stderr.strip() or r.stdout.strip()}"
            unsupported = "code=not_supported" in msg or "no creator provides flavor" in msg
            raise (Unsupported if unsupported else RuntimeError)(msg)
        return r.stdout

    def sessions(self):
        return {s["session_id"]: s.get("label", "") for s in json.loads(self.rex("ls", "--json"))["sessions"]}

    def view(self):
        return json.loads(self.rex("api", "call", "session.view", "-s", self.sid))

    def blocks(self, w=None):
        w = w or self.window()
        return [b for l in w["layers"] for b in l["blocks"]]

    def window(self):
        v = self.view()
        return next(w for w in v["windows"] if w["window_id"] == v["active_window_id"])

    def app_connected(self):
        return any(" app " in l for l in self.rex("client", "ls").splitlines()[1:])

    def shot(self, name):
        f = os.path.join(self.shots, f"{self.n:02d}-{name}.png")
        raw = os.path.join(self.shots, "raw.png")
        if subprocess.run(["screencapture", "-x", raw]).returncode == 0:
            subprocess.run(["sips", "-Z", "1600", raw, "--out", f], capture_output=True)
            os.remove(raw)
        return f

    def step(self, name, js, check, timeout=15, title=None):
        """Run js through LCU, then poll check() until it returns a truthy
        description of the state it saw, or timeout."""
        self.n += 1
        err, seen = None, None
        try:
            if js:
                self.lcu.js(js, title or name)
            deadline = time.time() + timeout
            while True:
                try:
                    seen = check()
                    err = None
                except Unsupported:
                    raise
                except Exception as e:  # state not there yet
                    seen, err = None, e
                if seen or time.time() > deadline:
                    break
                time.sleep(0.4)
        except Unsupported as e:
            print(f"  skip {name}: {str(e).splitlines()[-1][-160:]}")
            self.skipped.append(name)
            return None
        except Exception as e:
            err = e
        f = self.shot(re.sub(r"\W+", "-", name.lower()).strip("-"))
        if seen:
            print(f"  ok   {name}: {seen}")
        else:
            print(f"  FAIL {name}: {err or 'state did not change'}  [{f}]")
            self.failed.append(name)
        return seen

    # ---- host filter -------------------------------------------------
    def read_filter(self):
        """Opens the host filter and returns {host: shown}."""
        self.lcu.js('await settle(); await clickOn(/^button Filter Hosts$/);', "Opening host filter")
        state = self.lcu.js('nodeRepl.write(JSON.stringify(await findAll(/Description: Show [^O].*Value: (On|Off)/)));',
                            "Reading host filter")
        shown = {}
        for _, desc in json.loads(state[state.index("["):]):
            m = re.search(r"Description: Show (.*), Value: (On|Off)", desc)
            shown[m.group(1)] = m.group(2) == "On"
        return shown

    def show_only(self, host):
        self.lcu.js(f'await clickOn(new RegExp("Description: Show Only " + {json.dumps(re.escape(host))} + "(,|$)")); '
                    'await settle();', f"Showing only {host}")

    def restore_filter(self, saved):
        now = self.read_filter()
        for h, on in now.items():
            if h in saved and saved[h] != on:
                self.lcu.js(f'await clickOn(new RegExp("Description: Show " + {json.dumps(re.escape(h))} + ", Value"));',
                            f"Restoring {h} in host filter")
        self.lcu.js('await settle();', "Closing host filter")

    # ---- the run -----------------------------------------------------
    def title(self):
        out = self.lcu.js('nodeRepl.write("TITLE=" + await title());', "Reading the window title")
        return out[out.index("TITLE=") + 6:].strip()

    def layout(self):
        return json.dumps(next(l for l in self.window()["layers"] if l["kind"] == "tiled")["layout"], sort_keys=True)

    def floating(self):
        return [l for l in self.window()["layers"] if l["kind"] != "tiled"]

    def run(self, remove_host):
        print(f"== Rex.app vs {self.url} (screenshots in {self.shots})")
        self.lcu.js(HELPERS, "Opening Rex")
        self.lcu.js("await settle();", "Closing menus and popovers")
        before = self.sessions()
        J = json.dumps

        # Host. Rex.app reconnects by itself to a host it knows, as when the
        # bridge behind the address was restarted.
        deadline = time.time() + 20
        while not self.app_connected() and time.time() < deadline:
            time.sleep(1)
        if not self.app_connected():
            self.step("add remote host (sidebar button)",
                      f'await clickOn(/^button Add Remote Host$/); await app.typeText({J(self.url)}); '
                      'await app.pressKey("Return");',
                      lambda: self.app_connected() and "Rex.app connected", timeout=30)
        else:
            print("  --   Rex.app already connected; not adding the host")
        saved = self.read_filter()
        self.show_only(self.host)
        try:
            self.steps(before)
        finally:
            self.finish(saved, remove_host)
        return not self.failed

    def steps(self, before):
        J = json.dumps
        count = lambda n: (lambda: len(self.blocks()) == n and f"{n} blocks")
        tabs = lambda n: (lambda: len(self.view()["windows"]) == n and f"{n} tabs")

        # Sessions
        def new_session(known):
            new = set(self.sessions()) - set(known)
            if len(new) == 1:
                self.sid = new.pop()
                return f"session {self.sid[-12:]}"
        self.step("new session (sidebar button)",
                  f'await clickOn(new RegExp("button Description: New Session, Help: Create a session on " + escapeRe({J(self.host)})));',
                  lambda: new_session(before))
        if not self.sid:
            return
        first_sid = self.sid
        label = "hx-gui-renamed"
        self.step("rename session (palette)", f'await palette("Rename Session"); await answer({J(label)});',
                  lambda: self.sessions().get(self.sid) == label and f"label {label}")
        known = self.sessions()
        self.step("new session (File menu)", 'await menu("File", "New Session");', lambda: new_session(known))
        second, here = self.sid, self.title()
        self.step("previous session (Window menu)", 'await menu("Window", "Previous Session");',
                  lambda: self.title() != here and f"window shows {self.title()!r}")
        self.step("next session (Window menu)", 'await menu("Window", "Next Session");',
                  lambda: self.title() == here and f"window shows {self.title()!r}")
        self.step("close session (File menu)", 'await menu("File", "Close Session");',
                  lambda: second not in self.sessions() and "session gone")
        self.sid = first_sid
        self.step("go back to the renamed session (Window menu)",
                  f'for (let i = 0; i < 6 && !(await title()).includes({J(label)}); i++) await menu("Window", "Next Session");',
                  lambda: label in self.title() and f"window shows {self.title()!r}")

        # Terminal
        first = self.blocks()[0]["block_id"]
        cmd = "echo gui_$((6*7)) on $(uname -n)"
        self.step("type a command", f'await app.typeText({J(cmd)}); await app.pressKey("Return");',
                  lambda: next((l.strip() for l in self.rex("capture", "-s", self.sid, "-b", first, "--trim").splitlines()
                                if "gui_42 on" in l and "echo" not in l), None))
        up = os.path.join(self.shots, "upload.txt")
        with open(up, "w") as f:
            f.write("uploaded by gui_test\n")
        back = up + ".back"

        def roundtrip():
            remote = ":/tmp/herdrex-gui-upload.txt"
            self.rex("cp", up, remote)
            self.rex("cp", remote, back)
            return open(back).read() == open(up).read() and "uploaded and read back"
        self.step("upload and download a file (rex cp)", None, roundtrip)

        # Splits
        self.step("split right (pane header button)", 'await clickOn(/^button Description: Split Right/);', count(2))
        self.step("split down (shift+cmd+D)", 'await app.pressKey("super+shift+d");', count(3))
        self.step("split left (View menu)", 'await menu("View", "Split Left");', count(4))
        self.step("split up (View menu)", 'await menu("View", "Split Up");', count(5))
        self.step("split best fit (View menu)", 'await menu("View", "Split Best Fit");', count(6))

        # Focus
        for item in ["Focus Left", "Focus Right", "Focus Up", "Focus Down", "Focus Previous Pane", "Focus Next Pane"]:
            f0 = self.window()["focused_block_id"]
            self.step(f"{item.lower()} (View menu)", f'await menu("View", {J(item)});',
                      lambda f0=f0: self.window()["focused_block_id"] != f0 and "focus moved")

        # Moves, each from a pane that has a neighbor that way.
        for d in ["Left", "Right", "Up", "Down"]:
            tree = self.layout()
            self.step(f"move pane {d.lower()} (View menu)", f'await menuWhenEnabled("View", "Move Pane {d}");',
                      lambda tree=tree: self.layout() != tree and "layout changed")

        # Zoom
        self.step("zoom pane (View menu)", 'await menu("View", "Zoom Pane");',
                  lambda: self.window().get("zoomed_block_id") and "zoomed")
        self.step("restore zoomed pane (View menu)", 'await menu("View", "Restore Pane");',
                  lambda: not self.window().get("zoomed_block_id") and "unzoomed")

        # Floating
        self.step("float pane (alt+cmd+Return)", 'await app.pressKey("super+alt+Return");',
                  lambda: len(self.floating()) == 1 and "1 floating layer")
        self.step("new floating pane (View menu)", 'await menu("View", "New Floating Pane");',
                  lambda: len(self.floating()) == 2 and "2 floating layers")
        self.step("minimize floating window (View menu)", 'await menu("View", "Minimize Floating Window");',
                  lambda: any(l.get("state") == "minimized" for l in self.floating()) and "minimized")

        # Close panes
        n = len(self.blocks())
        self.step("close pane (cmd+W)", 'await app.pressKey("super+w");', count(n - 1))
        n -= 1
        self.step("close pane (File menu > Close)", 'await menu("File", "Close");', count(n - 1))

        # Tabs
        nwin = len(self.view()["windows"])
        self.step("new tab (cmd+T)", 'await app.pressKey("super+t");', tabs(nwin + 1))
        self.step("new tab (File menu)", 'await menu("File", "New Tab");', tabs(nwin + 2))
        tab = "hx-tab"
        self.step("rename tab (palette)", f'await palette("Rename Tab"); await answer({J(tab)});',
                  lambda: self.window()["label"] == tab and f"tab {tab}")
        for item in ["Show Previous Tab", "Show Next Tab"]:
            active = self.view()["active_window_id"]
            self.step(f"{item.lower()} (Window menu)", f'await menu("Window", {J(item)});',
                      lambda active=active: self.view()["active_window_id"] != active and "active tab changed")
        for item in ["Move Tab Up|Move Tab Backward", "Move Tab Down|Move Tab Forward"]:
            order = [w["window_id"] for w in self.view()["windows"]]
            self.step(f"{item.split('|')[0].lower()} (Window menu)", f'await menu("Window", {J(item)});',
                      lambda order=order: [w["window_id"] for w in self.view()["windows"]] != order and "tab order changed")
        self.step("close tab (File menu)", 'await menu("File", "Close Tab");', tabs(nwin + 1))

        self.step("refresh sessions (View menu)", 'await menu("View", "Refresh Sessions");',
                  lambda: self.sid in self.sessions() and "session still listed")
        self.step("close session (palette)", 'await palette("Close Session");',
                  lambda: self.sid not in self.sessions() and "session gone")

    def finish(self, saved, remove_host):
        try:
            self.restore_filter(saved)
            print("  --   host filter restored")
        except Exception as e:
            print(f"  FAIL restoring the host filter: {e}")
            self.failed.append("restore filter")
        if remove_host:
            self.step("remove host (palette)", f'await removeHost({json.dumps(self.host)});',
                      lambda: self.host not in self.read_filter() and "host gone from Rex.app", timeout=20)
            self.lcu.js("await settle();", "Closing host filter")
        self.lcu.close()
        if self.skipped:
            print(f"  skipped (backend does not support): {', '.join(self.skipped)}")
        print("  PASS" if not self.failed else f"  FAILED: {', '.join(self.failed)}")


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--url", default="http://127.0.0.1:7399")
    ap.add_argument("--shots", default=os.path.join(os.environ.get("TMPDIR", "/tmp"), "herdrex-gui-shots"))
    ap.add_argument("--remove-host", action="store_true")
    a = ap.parse_args()
    sys.exit(0 if Test(a).run(a.remove_host) else 1)


if __name__ == "__main__":
    main()
