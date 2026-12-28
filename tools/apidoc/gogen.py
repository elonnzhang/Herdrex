"""Generate the Rex API types, client sub-objects, and server interfaces.

Usage (tools/apidoc/update-rex.sh runs it against a given rex binary):
  python3 -I tools/apidoc/gogen.py --rex-version 1.0.1 --rex-commit COMMIT \\
      --api-revision 31 --api-min-revision 7 \\
      pkg/rex/api/rex-help.json pkg/rex --backend-aliases internal/backend

The versions name the Rex server the schema came from (gen.py --bridge-help
from its `rex api list --json`); they are written into pkg/rex/api/methods_gen.go
with the schema's SHA-256. Methods added or removed since the last run are printed.

Writes:
  pkg/rex/api/types_gen.go        (Params, Result, and shared schema structs)
  pkg/rex/api/events_gen.go       (terminal block event payloads + ParseBlockEvent)
  pkg/rex/api/methods_gen.go      (version constants and Methods table)
  pkg/rex/client/api_gen.go       (categorized typed client sub-objects)
  pkg/rex/server/api_gen.go       (category handler interfaces for Backend)
  pkg/rex/server/unsupported_gen.go (Unsupported default methods)
  pkg/rex/server/dispatch_gen.go  (request decoders and dispatch tables)
  <backend-aliases>/aliases_gen.go (optional type aliases into pkg/rex/api)
"""
import argparse
import hashlib
import json
import os
import re
import sys

TERMINAL = "com.superlogical.terminal"
VIEWER = "com.superlogical.viewer"

# The API revision that added a method, as the real server's
# revision_too_low names it. The schema does not carry it. Methods left out
# are at or before the lowest revision served.
SINCE = {
    "session.set_layer_state": 9,
    "focus_history.reverse": 19,
    "client.undo_close": 20,
    "session.transfer_window": 22,
    "server.pairing.open": 30,
    "server.pairing.confirm": 30,
    "server.pairing.reject": 30,
    "server.pairing.remove": 30,
    "server.pairing.close": 30,
    "server.plugin_restart": 44,
    "session.open_items": 59,
    "server.pairing.admit": 66,
    "server.focus_history.reverse": 68,
}

# Rex calls pkg/rex/server answers itself, or dispatches to other methods.
BUILTIN = {
    "server.whoami": "pkg/rex/server",
    "client.set_label": "pkg/rex/server",
    "client.list": "pkg/rex/server",
    "session.detach": "pkg/rex/server",
    "help.all": "pkg/rex/server",
    "data.connect": "pkg/rex/server, then Data",
    "block.method": "dispatched to the Terminal methods of TerminalHandler",
}

# Calls whose schema has no output_schema but that answer with a document,
# kept as raw JSON.
UNTYPED_RESULT = {
    "session.help": "the help.all document",
    "help.all": "the help.all document",
}

# Calls whose real server reports a missing required arg as its input schema
# validation does, rather than with decode's "X is required"
# (docs/ref/rex-viewer.md, Rex 1.1.0-preview.4).
SCHEMA_REQUIRED = {
    VIEWER + ".filter",
    VIEWER + ".show_view",
}

CATEGORIES = [
    ("Server", "reports on and stops the server and restarts its plugins.", [
        "server.status", "server.version", "server.stop", "server.config_reload",
        "server.plugin_restart"]),
    ("Platform", "is the real Rex server's macOS permissions, pairing and Tailscale management.", [
        "server.apple.privacy_status", "server.apple.grant_file_access",
        "server.pairing.open", "server.pairing.confirm", "server.pairing.reject",
        "server.pairing.remove", "server.pairing.close", "server.pairing.admit",
        "server.tailscale.enable", "server.tailscale.disable", "server.tailscale.login",
        "server.tailscale.logout", "server.tailscale.rename"]),
    ("Session", "lists, attaches, creates and arranges sessions.", [
        "session.list", "session.view", "session.attach", "session.attach_all",
        "session.bootstrap", "session.create", "session.destroy", "session.set_label",
        "session.move", "session.help", "session.list_clients"]),
    ("Window", "creates, closes, labels, focuses and moves windows.", [
        "session.new_window", "session.close_window", "session.set_window_label",
        "session.focus_window", "session.focus_next_window", "session.focus_previous_window",
        "session.move_window", "session.transfer_window"]),
    ("Block", "creates, closes, describes and arranges blocks in the tiled layout.", [
        "block_creator.list", "session.new_split", "session.new_block", "block.close",
        "session.set_block_label", "session.describe_block", "session.list_blocks",
        "session.detach_block", "session.move_block", "session.swap_blocks",
        "session.zoom_block", "session.resize_pane", "session.open_items"]),
    ("Layer", "manages floating layers.", [
        "session.float_block", "session.new_layer", "session.close_layer",
        "session.resize_layer", "session.raise_layer", "session.lower_layer",
        "session.set_layer_state"]),
    ("Focus", "moves focus between blocks and back through focus history.", [
        "session.focus_block", "session.focus_direction", "session.focus_next_pane",
        "session.focus_previous_pane", "focus_history.reverse", "server.focus_history.reverse"]),
    ("Ownership", "decides which client's size a block follows.", [
        "session.own_block", "session.disown_block"]),
    ("Client", "serves client keys, keymaps, actions and scripts.", [
        "client.key", "client.keymap", "client.action", "client.perform", "client.reply",
        "client.inspect", "client.set_script", "client.undo_close"]),
    ("Hosts", "manages the host list.", ["hosts.list", "hosts.put", "hosts.remove"]),
    ("Target", "resolves and completes target strings.", ["target.resolve", "target.complete"]),
]

# Client categorized sub-objects: (field on Conn, struct name, doc, [(rex_method, go_method_name), ...]).
CLIENT_GROUPS = [
    ("Server", "ServerClient", "calls server status, version, identity, and help methods.", [
        ("server.status", "Status"),
        ("server.version", "Version"),
        ("server.stop", "Stop"),
        ("server.config_reload", "ConfigReload"),
        ("server.plugin_restart", "PluginRestart"),
        ("server.whoami", "Whoami"),
        ("help.all", "HelpAll"),
    ]),
    ("Platform", "PlatformClient", "calls platform permission, pairing, and Tailscale methods.", [
        ("server.apple.privacy_status", "ApplePrivacyStatus"),
        ("server.apple.grant_file_access", "AppleGrantFileAccess"),
        ("server.pairing.open", "PairingOpen"),
        ("server.pairing.confirm", "PairingConfirm"),
        ("server.pairing.reject", "PairingReject"),
        ("server.pairing.remove", "PairingRemove"),
        ("server.pairing.close", "PairingClose"),
        ("server.pairing.admit", "PairingAdmit"),
        ("server.tailscale.enable", "TailscaleEnable"),
        ("server.tailscale.disable", "TailscaleDisable"),
        ("server.tailscale.login", "TailscaleLogin"),
        ("server.tailscale.logout", "TailscaleLogout"),
        ("server.tailscale.rename", "TailscaleRename"),
    ]),
    ("Session", "SessionClient", "calls session lifecycle and view methods.", [
        ("session.list", "List"),
        ("session.view", "View"),
        ("session.attach", "Attach"),
        ("session.attach_all", "AttachAll"),
        ("session.detach", "Detach"),
        ("session.bootstrap", "Bootstrap"),
        ("session.create", "Create"),
        ("session.destroy", "Destroy"),
        ("session.set_label", "SetLabel"),
        ("session.move", "Move"),
        ("session.help", "Help"),
        ("session.list_clients", "ListClients"),
    ]),
    ("Window", "WindowClient", "calls window management methods.", [
        ("session.new_window", "New"),
        ("session.close_window", "Close"),
        ("session.set_window_label", "SetLabel"),
        ("session.focus_window", "Focus"),
        ("session.focus_next_window", "FocusNext"),
        ("session.focus_previous_window", "FocusPrevious"),
        ("session.move_window", "Move"),
        ("session.transfer_window", "Transfer"),
    ]),
    ("Block", "BlockClient", "calls block creation, layout, and metadata methods.", [
        ("block_creator.list", "CreatorList"),
        ("session.new_split", "NewSplit"),
        ("session.new_block", "New"),
        ("block.close", "Close"),
        ("session.set_block_label", "SetLabel"),
        ("session.describe_block", "Describe"),
        ("session.list_blocks", "List"),
        ("session.detach_block", "Detach"),
        ("session.move_block", "Move"),
        ("session.swap_blocks", "Swap"),
        ("session.zoom_block", "Zoom"),
        ("session.resize_pane", "ResizePane"),
        ("session.open_items", "OpenItems"),
        ("block.event", "Event"),
    ]),
    ("Layer", "LayerClient", "calls floating layer management methods.", [
        ("session.float_block", "FloatBlock"),
        ("session.new_layer", "New"),
        ("session.close_layer", "Close"),
        ("session.resize_layer", "Resize"),
        ("session.raise_layer", "Raise"),
        ("session.lower_layer", "Lower"),
        ("session.set_layer_state", "SetState"),
    ]),
    ("Focus", "FocusClient", "calls focus navigation and focus history methods.", [
        ("session.focus_block", "Block"),
        ("session.focus_direction", "Direction"),
        ("session.focus_next_pane", "NextPane"),
        ("session.focus_previous_pane", "PreviousPane"),
        ("focus_history.reverse", "HistoryReverse"),
        ("server.focus_history.reverse", "ServerHistoryReverse"),
    ]),
    ("Ownership", "OwnershipClient", "calls block ownership methods.", [
        ("session.own_block", "OwnBlock"),
        ("session.disown_block", "DisownBlock"),
    ]),
    ("Client", "ClientService", "calls client listing, keymap, action, and script methods.", [
        ("client.list", "List"),
        ("client.set_label", "SetLabel"),
        ("client.key", "Key"),
        ("client.keymap", "Keymap"),
        ("client.action", "Action"),
        ("client.perform", "Perform"),
        ("client.reply", "Reply"),
        ("client.inspect", "Inspect"),
        ("client.set_script", "SetScript"),
        ("client.undo_close", "UndoClose"),
    ]),
    ("Hosts", "HostsClient", "calls host registry methods.", [
        ("hosts.list", "List"),
        ("hosts.put", "Put"),
        ("hosts.remove", "Remove"),
    ]),
    ("Target", "TargetClient", "calls target resolution and completion methods.", [
        ("target.resolve", "Resolve"),
        ("target.complete", "Complete"),
    ]),
]

# Built-in methods that also get Params/Result structs in pkg/rex/api for client calls.
CLIENT_BUILTINS = {
    "server.whoami",
    "client.list",
    "client.set_label",
    "session.detach",
    "help.all",
}

# Names of the hand-written declarations; generated types never take them.
RESERVED = {c for c, _, _ in CATEGORIES} | {
    "Terminal", "Data", "Hooks", "Backend", "BlockTarget", "Method", "Unsupported", "Common",
    "SessionEventPayload", "BlockEventPayload", "SessionViewChanged", "BlockCreated",
    "BlockClosed", "BlockEvent", "BlockOwnerChanged", "WindowCreated", "WindowLabelChanged",
    "WindowClosed", "ActiveWindowChanged", "SessionLabelChanged", "SessionCreated",
    "SessionDestroyed", "SessionMoved", "DecodedSessionEvent", "UnknownEvent",
    "UnknownBlockEvent",
}


def camel(s):
    return "".join(p[:1].upper() + p[1:] for p in re.split(r"[._\-]", s) if p)


def singular(s):
    if s.endswith("ies"):
        return s[:-3] + "y"
    if s.endswith(("sses", "xes")):
        return s[:-2]
    if s.endswith("s") and not s.endswith("ss"):
        return s[:-1]
    return s


INITIALISMS = {"Id": "ID", "Ids": "IDs", "Url": "URL", "Pid": "PID", "Px": "Px", "Api": "API", "Ms": "Ms"}


def field_name(key):
    parts = [p[:1].upper() + p[1:] for p in key.split("_") if p]
    return "".join(INITIALISMS.get(p, p) for p in parts) or "X"


def types_of(s):
    t = s.get("type")
    if t is None:
        return [], False
    if isinstance(t, str):
        t = [t]
    return [x for x in t if x != "null"], "null" in t


def nullable(s):
    """Whether a property schema admits JSON null: its type lists null, an
    anyOf or oneOf branch does, or it constrains nothing."""
    if "$ref" in s:
        return False
    alts = s.get("anyOf", []) + s.get("oneOf", [])
    if alts:
        return any(nullable(x) for x in alts)
    if "type" not in s:
        return True
    return types_of(s)[1]


def required_fields(schema):
    """The payload fields decode must find, with ? after those that may be
    null; decode rejects null for the rest."""
    props = schema.get("properties", {})
    return [k + ("?" if nullable(props.get(k, {})) else "") for k in schema.get("required", [])]


def shape(s, anchors):
    """A key for an object's structure, ignoring descriptions."""
    if "$ref" in s:
        return ("ref", s["$ref"])
    ts, null = types_of(s)
    out = [tuple(ts), null]
    if "properties" in s:
        out.append(tuple(sorted((k, shape(v, anchors)) for k, v in s["properties"].items())))
        out.append(tuple(sorted(s.get("required", []))))
    if "items" in s:
        out.append(("items", shape(s["items"], anchors)))
    if isinstance(s.get("additionalProperties"), dict):
        out.append(("addl", shape(s["additionalProperties"], anchors)))
    if "anyOf" in s:
        out.append(("anyOf", len(s["anyOf"])))
    return tuple(out)


class Gen:
    def __init__(self):
        self.structs = {}  # name -> (fields)
        self.by_shape = {}  # shape -> name
        self.order = []
        self.anchors = {}  # anchor -> type name
        self.aliases = []  # (name, target)

    def name_for(self, base, parent, s):
        sh = shape(s, self.anchors)
        if sh in self.by_shape:
            return self.by_shape[sh], False
        if base in RESERVED:
            base += "Info"
        name = base
        if name in self.structs and parent:
            name = parent + base
        n = 2
        while name in self.structs:
            name = f"{base}{n}"
            n += 1
        self.by_shape[sh] = name
        self.structs[name] = None
        self.order.append(name)
        return name, True

    def struct(self, hint, s, parent=""):
        """Declares the struct for object schema s and returns its name."""
        if "$anchor" in s and s["$anchor"] in self.anchors:
            return self.anchors[s["$anchor"]]
        name, new = self.name_for(hint, parent, s)
        if "$anchor" in s:
            self.anchors[s["$anchor"]] = name
        if not new:
            return name
        req = set(s.get("required", []))
        fields = []
        for key, sub in s["properties"].items():
            typ = self.go_type(sub, field_name(key), name, required=key in req)
            omit = "" if key in req else ",omitempty"
            fields.append((field_name(key), typ, f'`json:"{key}{omit}"`'))
        self.structs[name] = fields
        return name

    def go_type(self, s, hint, parent, required=True):
        if "$ref" in s:
            ref = s["$ref"].lstrip("#")
            return "*" + self.anchors[ref]
        if "anyOf" in s or "oneOf" in s:
            return "json.RawMessage"
        ts, null = types_of(s)
        if len(ts) != 1:
            return "json.RawMessage"
        t = ts[0]
        ptr = "*" if (null or not required) else ""
        if t == "string":
            return ptr + "string"
        if t == "integer":
            return ptr + "int64"
        if t == "number":
            return ptr + "float64"
        if t == "boolean":
            return ptr + "bool"
        if t == "array":
            items = s.get("items")
            if not items or not (types_of(items)[0] or "$ref" in items):
                return "[]json.RawMessage"
            return "[]" + self.go_type(items, singular(hint), parent).lstrip("*")
        if t == "object":
            if s.get("properties"):
                return ptr + self.struct(hint, s, parent)
            addl = s.get("additionalProperties")
            if isinstance(addl, dict):
                return "map[string]" + self.go_type(addl, hint + "Entry", parent).lstrip("*")
            return "json.RawMessage"
        return "json.RawMessage"

    def top(self, name, s):
        """The Params or Result type of one call, or None when it has no fields.
        It is named after the call, as an alias when its shape has a type."""
        if not s or not s.get("properties"):
            return None
        existing = self.by_shape.get(shape(s, self.anchors))
        if existing:
            self.aliases.append((name, existing))
            return name
        return self.struct(name, s)


def previous_methods(path):
    try:
        return set(re.findall(r'\{Rex: "([^"]+)"', open(path).read()))
    except FileNotFoundError:
        return None


def main():
    ap = argparse.ArgumentParser(usage=__doc__)
    ap.add_argument("--rex-version", required=True)
    ap.add_argument("--rex-commit", default="")
    ap.add_argument("--api-revision", type=int, required=True)
    ap.add_argument("--api-min-revision", type=int, required=True)
    ap.add_argument("--backend-aliases", default="")
    ap.add_argument("schema")
    ap.add_argument("rex_root")
    a = ap.parse_args()

    src = a.schema
    api_dir = os.path.join(a.rex_root, "api")
    client_dir = os.path.join(a.rex_root, "client")
    server_dir = os.path.join(a.rex_root, "server")
    os.makedirs(api_dir, exist_ok=True)
    os.makedirs(client_dir, exist_ok=True)
    os.makedirs(server_dir, exist_ok=True)

    raw = open(src, "rb").read()
    d = json.loads(raw)
    for rex, rev in SINCE.items():
        if not a.api_min_revision < rev <= a.api_revision:
            sys.exit(f"gogen: {rex} since revision {rev} is outside {a.api_min_revision}..{a.api_revision}")
    before = previous_methods(os.path.join(api_dir, "methods_gen.go"))

    g = Gen()
    calls = []  # (rex, goname, params, result, category)
    client_calls = {}  # rex -> (params, result)
    required = {}  # rex -> required payload fields
    idempotent = set()
    cat_of = {m: c for c, _, ms in CATEGORIES for m in ms}
    for m in sorted(d["methods"], key=lambda m: m["name"]):
        rex = m["name"]
        goname = camel(rex)
        if rex in BUILTIN:
            if rex in CLIENT_BUILTINS:
                p = g.top(goname + "Params", m.get("input_schema"))
                r = g.top(goname + "Result", m.get("output_schema"))
                if rex in UNTYPED_RESULT:
                    if m.get("output_schema"):
                        sys.exit(f"gogen: {rex} now has an output_schema; drop it from UNTYPED_RESULT")
                    r = goname + "Result"
                    g.aliases.append((r, "json.RawMessage"))
                client_calls[rex] = (p, r)
            calls.append((rex, goname, None, None, ""))
            continue
        if rex == "block.event":
            cat_of[rex] = "Terminal"
        if rex not in cat_of:
            sys.exit(f"gogen: {rex} is new in the schema; add it to a CATEGORIES entry (and SINCE)")
        p = g.top(goname + "Params", m.get("input_schema"))
        r = g.top(goname + "Result", m.get("output_schema"))
        if rex in UNTYPED_RESULT:
            if m.get("output_schema"):
                sys.exit(f"gogen: {rex} now has an output_schema; drop it from UNTYPED_RESULT")
            r = goname + "Result"
            g.aliases.append((r, "json.RawMessage"))
        calls.append((rex, goname, p, r, cat_of[rex]))
        client_calls[rex] = (p, r)
        schema = m.get("input_schema") or {}
        required[rex] = required_fields(schema)
        if rex == "server.pairing.admit":
            # The real server checks forwarded_for and session/block before
            # device_id, and reports a missing device_id itself.
            required[rex] = []
        if "idempotency_key" in schema.get("properties", {}):
            idempotent.add(rex)
    for c, _, ms in CATEGORIES:
        for x in ms:
            if not any(x == call[0] for call in calls):
                sys.exit(f"gogen: {x} was removed from the schema; drop it from CATEGORIES")

    # Verify CLIENT_GROUPS covers every non-data/block.method call exactly once.
    grouped_methods = []
    for _, _, _, ms in CLIENT_GROUPS:
        for rex, _ in ms:
            grouped_methods.append(rex)
    expected_client = set(client_calls.keys())
    if set(grouped_methods) != expected_client or len(grouped_methods) != len(expected_client):
        missing = sorted(expected_client - set(grouped_methods))
        extra = sorted(set(grouped_methods) - expected_client)
        sys.exit(f"gogen: CLIENT_GROUPS mismatch: missing={missing} extra={extra}")

    term = next(b for b in d["block_types"] if b["creator"] == TERMINAL)
    tcalls = []
    for m in sorted(term["methods"], key=lambda m: m["name"]):
        short = m["name"]
        goname = "Terminal" + camel(short)
        client_name = camel(short)
        p = g.top(goname + "Params", m.get("args_schema"))
        r = g.top(goname + "Result", m.get("output_schema"))
        tcalls.append((TERMINAL + "." + short, short, goname, client_name, p, r))
        required[TERMINAL + "." + short] = required_fields(m.get("args_schema") or {})
    # The viewer's own methods. A viewer block also answers the terminal
    # methods that pkg/rex/server's viewerTerminalMethods names.
    viewer = next(b for b in d["block_types"] if b["creator"] == VIEWER)
    vcalls = []
    for m in sorted(viewer["methods"], key=lambda m: m["name"]):
        short = m["name"]
        goname = "Viewer" + camel(short)
        p = g.top(goname + "Params", m.get("args_schema"))
        r = g.top(goname + "Result", m.get("output_schema"))
        vcalls.append((VIEWER + "." + short, short, goname, camel(short), p, r))
        required[VIEWER + "." + short] = required_fields(m.get("args_schema") or {})
    be = next(c for c in calls if c[0] == "block.event")

    creator = json.load(open(os.path.join(api_dir, "terminal_creator.json")))
    events = []  # (rex name, Go type, its underlying type)
    method_types = len(g.order)
    for ev, sch in sorted(creator["api"]["events"].items()):
        goname = camel(ev)
        if goname in g.structs or goname in RESERVED:
            sys.exit(f"gogen: block event {ev} names the type {goname}, which is taken")
        if not sch.get("properties"):
            events.append((ev, goname, "struct{}"))
            continue
        same = g.by_shape.get(shape(sch, g.anchors))
        if same:  # a type of its own, with the fields of the type of that shape
            events.append((ev, goname, same))
        else:
            g.struct(goname, sch)
            events.append((ev, goname, None))

    mod = "github.com/elonnzhang/herdrex/pkg/rex"

    # 1. pkg/rex/api/types_gen.go
    api_hdr = "// Code generated by tools/apidoc/gogen.py from rex-help.json. DO NOT EDIT.\n\npackage api\n\n"
    with open(os.path.join(api_dir, "types_gen.go"), "w") as f:
        f.write(api_hdr + 'import "encoding/json"\n\nvar _ json.RawMessage\n\n')
        for name in g.order[:method_types]:
            f.write(f"type {name} struct {{\n")
            for fn, ft, tag in g.structs[name]:
                f.write(f"\t{fn} {ft} {tag}\n")
            f.write("}\n\n")
        for name, target in g.aliases:
            f.write(f"type {name} = {target}\n\n")

    # 2. pkg/rex/api/events_gen.go
    with open(os.path.join(api_dir, "events_gen.go"), "w") as f:
        f.write("// Code generated by tools/apidoc/gogen.py from terminal_creator.json. DO NOT EDIT.\n\npackage api\n\n")
        f.write('import "encoding/json"\n\nvar _ json.RawMessage\n\n')
        f.write("// The payloads of the terminal block events, each a type of its own that\n"
                "// names its event. A payload with the shape of another type has its fields.\n")
        for ev, goname, under in events:
            if under:
                f.write(f"\n// {goname} is the payload of the {ev} block event.\ntype {goname} {under}\n")
        for name in g.order[method_types:]:
            ev = next((e for e, n, u in events if n == name), None)
            if ev:
                f.write(f"\n// {name} is the payload of the {ev} block event.")
            f.write(f"\ntype {name} struct {{\n")
            for fn, ft, tag in g.structs[name]:
                f.write(f"\t{fn} {ft} {tag}\n")
            f.write("}\n")
        f.write("\n")
        for ev, goname, under in events:
            f.write(f'func ({goname}) BlockEventName() string {{ return "{ev}" }}\n')
            f.write(f"func ({goname}) blockEventMarker() {{}}\n")
        f.write("\n// BlockEventNames lists the names of the terminal block events.\nvar BlockEventNames = []string{\n")
        for ev, _, _ in events:
            f.write(f'\t"{ev}",\n')
        f.write("}\n\n")
        f.write("// ParseBlockEvent decodes a terminal block event payload by its event name.\n"
                "// Unknown event names are returned as UnknownBlockEvent.\n"
                "func ParseBlockEvent(name string, raw json.RawMessage) (BlockEventPayload, error) {\n"
                "\tswitch name {\n")
        for ev, goname, under in events:
            f.write(f'\tcase "{ev}":\n')
            if under == "struct{}":
                f.write(f"\t\treturn {goname}{{}}, nil\n")
            else:
                f.write(f"\t\tvar p {goname}\n"
                        f"\t\tif len(raw) > 0 {{\n"
                        f"\t\t\tif err := json.Unmarshal(raw, &p); err != nil {{\n"
                        f"\t\t\t\treturn nil, err\n"
                        f"\t\t\t}}\n"
                        f"\t\t}}\n"
                        f"\t\treturn p, nil\n")
        f.write("\tdefault:\n"
                "\t\treturn UnknownBlockEvent{EventName: name, Raw: raw}, nil\n"
                "\t}\n"
                "}\n")

    # 3. pkg/rex/api/methods_gen.go
    with open(os.path.join(api_dir, "methods_gen.go"), "w") as f:
        f.write(api_hdr)
        f.write("// The Rex server this package follows, and the schema it was generated from.\n"
                "const (\n"
                f'\tRexVersion     = "{a.rex_version}"\n'
                f'\tRexCommit      = "{a.rex_commit}"\n'
                f"\tAPIRevision    = {a.api_revision}\n"
                f"\tAPIMinRevision = {a.api_min_revision}\n"
                f'\tSchemaSHA256   = "{hashlib.sha256(raw).hexdigest()}"\n'
                ")\n\n")
        f.write("// Methods lists every Rex call and the Go method that serves it.\n"
                "var Methods = []Method{\n")
        for rex, goname, p, r, cat in calls:
            if rex == "block.event":
                cat = "Terminal"
            builtin = BUILTIN.get(rex, "")
            if builtin:
                goname = ""
                iface_name = ""
            else:
                iface_name = cat + "Handler"
            since = f", Since: {SINCE[rex]}" if rex in SINCE else ""
            since += ", Idempotent: true" if rex in idempotent else ""
            f.write(f'\t{{Rex: "{rex}", Go: "{goname}", Interface: "{iface_name}", ServedBy: "{builtin}"{since}}},\n')
        for rex, short, goname, client_name, p, r in tcalls:
            f.write(f'\t{{Rex: "{rex}", Go: "{goname}", Interface: "TerminalHandler", BlockMethod: true, Creator: "{TERMINAL}"}},\n')
        for rex, short, goname, client_name, p, r in vcalls:
            f.write(f'\t{{Rex: "{rex}", Go: "{goname}", Interface: "ViewerHandler", BlockMethod: true, Creator: "{VIEWER}"}},\n')
        f.write("}\n")

    # 4. pkg/rex/client/api_gen.go
    client_hdr = "// Code generated by tools/apidoc/gogen.py from rex-help.json. DO NOT EDIT.\n\npackage client\n\n"
    with open(os.path.join(client_dir, "api_gen.go"), "w") as f:
        f.write(client_hdr + f'import (\n\t"context"\n\n\t"{mod}/api"\n)\n\n')
        f.write("func (c *Conn) initServices() {\n")
        for field, typ, _, _ in CLIENT_GROUPS:
            f.write(f"\tc.{field} = {typ}{{c: c}}\n")
        f.write("\tc.Terminals = TerminalClient{c: c}\n")
        f.write("\tc.Viewers = ViewerClient{c: c}\n")
        f.write("}\n\n")
        for field, typ, doc, ms in CLIENT_GROUPS:
            f.write(f"// {typ} {doc}\ntype {typ} struct {{ c *Conn }}\n\n")
            for rex, mname in ms:
                p, r = client_calls[rex]
                args = ["ctx context.Context"]
                if p:
                    args.append(f"p *api.{p}")
                res = f"(*api.{r}, error)" if r else "error"
                f.write(f"// {mname} calls {rex}.\n")
                f.write(f"func (s {typ}) {mname}({', '.join(args)}) {res} {{\n")
                if p:
                    f.write("\tvar payload any\n"
                            "\tif p != nil {\n"
                            "\t\tpayload = p\n"
                            "\t}\n")
                    payload_arg = "payload"
                else:
                    payload_arg = "nil"
                if r:
                    f.write(f"\tvar out api.{r}\n"
                            f'\tif err := s.c.Call(ctx, "{rex}", {payload_arg}, &out); err != nil {{\n'
                            f"\t\treturn nil, err\n"
                            f"\t}}\n"
                            f"\treturn &out, nil\n")
                else:
                    f.write(f'\treturn s.c.Call(ctx, "{rex}", {payload_arg}, nil)\n')
                f.write("}\n\n")

        f.write("// TerminalClient calls terminal block methods via block.method.\n"
                "type TerminalClient struct { c *Conn }\n\n")
        f.write("// ViewerClient calls viewer block methods via block.method.\n"
                "type ViewerClient struct { c *Conn }\n\n")
        for typ, (rex, short, goname, client_name, p, r) in [("TerminalClient", c) for c in tcalls] + [("ViewerClient", c) for c in vcalls]:
            args = ["ctx context.Context", "t api.BlockTarget"]
            if p:
                args.append(f"p *api.{p}")
            res = f"(*api.{r}, error)" if r else "error"
            f.write(f"// {client_name} calls {rex} via block.method.\n")
            f.write(f"func (s {typ}) {client_name}({', '.join(args)}) {res} {{\n")
            if p:
                f.write("\tvar args any = p\n"
                        "\tif p == nil {\n"
                        "\t\targs = map[string]any{}\n"
                        "\t}\n")
            else:
                f.write("\targs := map[string]any{}\n")
            f.write('\treq := map[string]any{"session_id": t.SessionID, "block_id": t.BlockID, "method": ' + f'"{short}"' + ', "args": args}\n')
            if r:
                f.write(f"\tvar out api.{r}\n"
                        '\tif err := s.c.Call(ctx, "block.method", req, &out); err != nil {\n'
                        "\t\treturn nil, err\n"
                        "\t}\n"
                        "\treturn &out, nil\n")
            else:
                f.write('\treturn s.c.Call(ctx, "block.method", req, nil)\n')
            f.write("}\n\n")

    # 5. pkg/rex/server/{api_gen.go, unsupported_gen.go, dispatch_gen.go}
    def sig(goname, p, r, target=False, named=True):
        args = ["ctx context.Context", "c *Client"]
        if target:
            args.append("t api.BlockTarget")
        if p:
            args.append(f"p *api.{p}")
        if not named:
            args = [x.split(" ", 1)[1] for x in args]
        res = f"(*api.{r}, error)" if r else "error"
        return f"{goname}({', '.join(args)}) {res}"

    srv_hdr = "// Code generated by tools/apidoc/gogen.py from rex-help.json. DO NOT EDIT.\n\npackage server\n\n"
    iface = [(rex, goname, p, r, False) for rex, goname, p, r, cat in calls if cat]
    iface += [(rex, goname, p, r, True) for rex, short, goname, client_name, p, r in tcalls]
    viface = [(rex, goname, p, r, True) for rex, short, goname, client_name, p, r in vcalls]

    with open(os.path.join(server_dir, "api_gen.go"), "w") as f:
        f.write(srv_hdr + f'import (\n\t"context"\n\n\t"{mod}/api"\n)\n\n')
        for cat, doc, ms in CATEGORIES:
            f.write(f"// {cat}Handler {doc}\ntype {cat}Handler interface {{\n")
            for x in ms:
                rex, goname, p, r, _ = next(c for c in calls if c[0] == x)
                f.write(f"\t// {rex}\n\t{sig(goname, p, r)}\n")
            f.write("}\n\n")
        f.write("// TerminalHandler serves the block events and block methods of terminal blocks.\n"
                "// block.method calls the TerminalHandler method its method field names.\n"
                "type TerminalHandler interface {\n")
        f.write(f"\t// block.event\n\t{sig(be[1], be[2], be[3])}\n")
        for rex, short, goname, client_name, p, r in tcalls:
            f.write(f"\t// {rex}\n\t{sig(goname, p, r, target=True)}\n")
        f.write("}\n\n")
        f.write("// ViewerHandler serves the block methods of viewer blocks that are the\n"
                "// viewer's own. A viewer block's terminal methods go to TerminalHandler.\n"
                "type ViewerHandler interface {\n")
        for rex, short, goname, client_name, p, r in vcalls:
            f.write(f"\t// {rex}\n\t{sig(goname, p, r, target=True)}\n")
        f.write("}\n")

    with open(os.path.join(server_dir, "unsupported_gen.go"), "w") as f:
        f.write(srv_hdr + f'import (\n\t"context"\n\n\t"{mod}/api"\n)\n\n')
        for rex, goname, p, r, target in iface + viface:
            ret = f'nil, notSupported("{rex}")' if r else f'notSupported("{rex}")'
            f.write(f"func (Unsupported) {sig(goname, p, r, target, named=False)} {{\n\treturn {ret}\n}}\n\n")

    def call_expr(goname, p, r, target):
        args = "ctx, c" + (", t" if target else "") + (", p" if p else "")
        return f"result(b.{goname}({args}))" if r else f"nil, b.{goname}({args})"

    def decode_expr(rex, p):
        if not p:
            return "\t\tif err := checkObject(raw); err != nil {\n\t\t\treturn nil, err\n\t\t}\n"
        req = "".join(f', "{k}"' for k in required[rex])
        dec = "decodeSchema" if rex in SCHEMA_REQUIRED else "decode"
        return f"\t\tp := new(api.{p})\n\t\tif err := {dec}(raw, p{req}); err != nil {{\n\t\t\treturn nil, err\n\t\t}}\n"

    with open(os.path.join(server_dir, "dispatch_gen.go"), "w") as f:
        f.write(srv_hdr + f'import (\n\t"context"\n\t"encoding/json"\n\n\t"{mod}/api"\n)\n\n')
        f.write("// handlers serve each Rex call that a Backend method serves, by Rex name.\n"
                "var handlers = map[string]func(b Backend) Handler{\n")
        for rex, goname, p, r, target in iface:
            if target:
                continue
            f.write(f'\t"{rex}": func(b Backend) Handler {{\n'
                    f"\t\treturn func(ctx context.Context, c *Client, raw json.RawMessage) (any, error) {{\n"
                    f"{decode_expr(rex, p).replace(chr(9)+chr(9), chr(9)*3)}"
                    f"\t\t\treturn {call_expr(goname, p, r, False)}\n\t\t}}\n\t}},\n")
        f.write("}\n\n")
        f.write("// blockMethods serve the terminal block methods, by method name, with the\n"
                "// call's args as raw.\n"
                "var blockMethods = map[string]func(b Backend) blockHandler{\n")
        for rex, goname, p, r, target in iface:
            if not target:
                continue
            f.write(f'\t"{rex[len(TERMINAL) + 1:]}": func(b Backend) blockHandler {{\n'
                    f"\t\treturn func(ctx context.Context, c *Client, t api.BlockTarget, raw json.RawMessage) (any, error) {{\n"
                    f"{decode_expr(rex, p).replace(chr(9)+chr(9), chr(9)*3)}"
                    f"\t\t\treturn {call_expr(goname, p, r, True)}\n\t\t}}\n\t}},\n")
        f.write("}\n\n")
        f.write("// viewerMethods serve the viewer's own block methods, by method name, with\n"
                "// the call's args as raw.\n"
                "var viewerMethods = map[string]func(b Backend) blockHandler{\n")
        for rex, goname, p, r, target in viface:
            f.write(f'\t"{rex[len(VIEWER) + 1:]}": func(b Backend) blockHandler {{\n'
                    f"\t\treturn func(ctx context.Context, c *Client, t api.BlockTarget, raw json.RawMessage) (any, error) {{\n"
                    f"{decode_expr(rex, p).replace(chr(9)+chr(9), chr(9)*3)}"
                    f"\t\t\treturn {call_expr(goname, p, r, True)}\n\t\t}}\n\t}},\n")
        f.write("}\n")

    # 6. Optional internal/backend/aliases_gen.go
    if a.backend_aliases:
        with open(os.path.join(a.backend_aliases, "aliases_gen.go"), "w") as f:
            f.write("// Code generated by tools/apidoc/gogen.py from rex-help.json. DO NOT EDIT.\n\n"
                    "package backend\n\n"
                    f'import "{mod}/api"\n\n')
            for name in g.order[:method_types]:
                f.write(f"type {name} = api.{name}\n")
            for name, _ in g.aliases:
                f.write(f"type {name} = api.{name}\n")
            f.write("\n")
            for _, goname, under in events:
                if under:
                    f.write(f"type {goname} = api.{goname}\n")
            for name in g.order[method_types:]:
                f.write(f"type {name} = api.{name}\n")

    now = {c[0] for c in calls} | {c[0] for c in tcalls} | {c[0] for c in vcalls}
    for name in sorted(set(SINCE) - now):
        sys.exit(f"gogen: SINCE names {name}, which the schema lacks")
    if before is not None:
        for name in sorted(now - before):
            print(f"gogen: added {name}", file=sys.stderr)
        for name in sorted(before - now):
            print(f"gogen: removed {name}", file=sys.stderr)


main()
