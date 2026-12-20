"""Generate the Rex capability interfaces of package internal/backend.

Usage (tools/apidoc/update-rex.sh runs it against a given rex binary):
  python3 -I tools/apidoc/gogen.py --rex-version 1.0.1 --rex-commit COMMIT \\
      --api-revision 31 --api-min-revision 7 \\
      internal/backend/rex-help.json internal/backend

The versions name the Rex server the schema came from (gen.py --bridge-help
from its `rex api list --json`); they are written into api_gen.go with the
schema's SHA-256. Methods added or removed since the last run are printed.

Writes types_gen.go (one Params and one Result type per Rex call),
events_gen.go (one payload type per terminal block event, from the
terminal_creator.json beside the output), api_gen.go (one interface per category, one method per Rex call, and the
Methods table), unsupported_gen.go (Unsupported's methods) and
dispatch_gen.go (the handlers Register installs). Only names,
types and requiredness are copied; descriptions stay in the upstream schema.
Objects of the same shape share one type.
"""
import argparse
import hashlib
import json
import os
import re
import sys

TERMINAL = "com.superlogical.terminal"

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
}

# Rex calls pkg/rex/server answers itself, or dispatches to other methods.
BUILTIN = {
    "server.whoami": "pkg/rex/server",
    "client.set_label": "pkg/rex/server",
    "client.list": "pkg/rex/server",
    "session.detach": "pkg/rex/server",
    "help.all": "pkg/rex/server",
    "data.connect": "pkg/rex/server, then Data",
    "block.method": "dispatched to the Terminal methods of Terminal",
}

# Calls whose schema has no output_schema but that answer with a document,
# kept as raw JSON.
UNTYPED_RESULT = {
    "session.help": "the help.all document",
}

CATEGORIES = [
    ("Server", "reports on and stops the server.", [
        "server.status", "server.version", "server.stop", "server.config_reload"]),
    ("Platform", "is the real Rex server's macOS permissions, pairing and Tailscale management.", [
        "server.apple.privacy_status", "server.apple.grant_file_access",
        "server.pairing.open", "server.pairing.confirm", "server.pairing.reject",
        "server.pairing.remove", "server.pairing.close",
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
        "session.zoom_block", "session.resize_pane"]),
    ("Layer", "manages floating layers.", [
        "session.float_block", "session.new_layer", "session.close_layer",
        "session.resize_layer", "session.raise_layer", "session.lower_layer",
        "session.set_layer_state"]),
    ("Focus", "moves focus between blocks and back through focus history.", [
        "session.focus_block", "session.focus_direction", "session.focus_next_pane",
        "session.focus_previous_pane", "focus_history.reverse"]),
    ("Ownership", "decides which client's size a block follows.", [
        "session.own_block", "session.disown_block"]),
    ("Client", "serves client keys, keymaps, actions and scripts.", [
        "client.key", "client.keymap", "client.action", "client.perform", "client.reply",
        "client.inspect", "client.set_script", "client.undo_close"]),
    ("Hosts", "manages the host list.", ["hosts.list", "hosts.put", "hosts.remove"]),
    ("Target", "resolves and completes target strings.", ["target.resolve", "target.complete"]),
]


# Names of the hand-written declarations; generated types never take them.
RESERVED = {c for c, _, _ in CATEGORIES} | {
    "Terminal", "Data", "Hooks", "Backend", "BlockTarget", "Method", "Unsupported", "Common"}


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
    ap.add_argument("schema")
    ap.add_argument("out")
    a = ap.parse_args()
    src, out = a.schema, a.out
    raw = open(src, "rb").read()
    d = json.loads(raw)
    for rex, rev in SINCE.items():
        if not a.api_min_revision < rev <= a.api_revision:
            sys.exit(f"gogen: {rex} since revision {rev} is outside {a.api_min_revision}..{a.api_revision}")
    before = previous_methods(os.path.join(out, "api_gen.go"))
    g = Gen()
    calls = []  # (rex, goname, params, result, category)
    required = {}  # rex -> required payload fields
    idempotent = set()
    cat_of = {m: c for c, _, ms in CATEGORIES for m in ms}
    for m in sorted(d["methods"], key=lambda m: m["name"]):
        rex = m["name"]
        goname = camel(rex)
        if rex in BUILTIN:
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
        schema = m.get("input_schema") or {}
        required[rex] = required_fields(schema)
        if "idempotency_key" in schema.get("properties", {}):
            idempotent.add(rex)
    for c, _, ms in CATEGORIES:
        for x in ms:
            if not any(x == call[0] for call in calls):
                sys.exit(f"gogen: {x} was removed from the schema; drop it from CATEGORIES")
    term = next(b for b in d["block_types"] if b["creator"] == TERMINAL)
    tcalls = []
    for m in sorted(term["methods"], key=lambda m: m["name"]):
        goname = "Terminal" + camel(m["name"])
        p = g.top(goname + "Params", m.get("args_schema"))
        r = g.top(goname + "Result", m.get("output_schema"))
        tcalls.append((TERMINAL + "." + m["name"], goname, p, r))
        required[TERMINAL + "." + m["name"]] = required_fields(m.get("args_schema") or {})
    be = next(c for c in calls if c[0] == "block.event")
    creator = json.load(open(os.path.join(out, "terminal_creator.json")))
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

    hdr = "// Code generated by tools/apidoc/gogen.py from rex-help.json. DO NOT EDIT.\n\npackage backend\n\n"
    with open(os.path.join(out, "types_gen.go"), "w") as f:
        f.write(hdr + 'import "encoding/json"\n\nvar _ json.RawMessage\n\n')
        for name in g.order[:method_types]:
            f.write(f"type {name} struct {{\n")
            for fn, ft, tag in g.structs[name]:
                f.write(f"\t{fn} {ft} {tag}\n")
            f.write("}\n\n")
        for name, target in g.aliases:
            f.write(f"type {name} = {target}\n\n")

    with open(os.path.join(out, "events_gen.go"), "w") as f:
        f.write("// Code generated by tools/apidoc/gogen.py from terminal_creator.json. DO NOT EDIT.\n\npackage backend\n\n")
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
            f.write(f'func ({goname}) blockEventName() string {{ return "{ev}" }}\n')
        f.write("\n// BlockEventNames lists the names of the terminal block events.\nvar BlockEventNames = []string{\n")
        for ev, _, _ in events:
            f.write(f'\t"{ev}",\n')
        f.write("}\n")

    def sig(goname, p, r, target=False, named=True):
        args = ["ctx context.Context", "c *server.Client"]
        if target:
            args.append("t BlockTarget")
        if p:
            args.append(f"p *{p}")
        if not named:
            args = [a.split(" ", 1)[1] for a in args]
        res = f"(*{r}, error)" if r else "error"
        return f"{goname}({', '.join(args)}) {res}"

    iface = [(rex, goname, p, r, False) for rex, goname, p, r, cat in calls if cat]
    iface += [(rex, goname, p, r, True) for rex, goname, p, r in tcalls]
    with open(os.path.join(out, "unsupported_gen.go"), "w") as f:
        f.write(hdr + 'import (\n\t"context"\n\n\t"github.com/elonnzhang/herdrex/pkg/rex/server"\n)\n\n')
        for rex, goname, p, r, target in iface:
            ret = f'nil, notSupported("{rex}")' if r else f'notSupported("{rex}")'
            f.write(f"func (Unsupported) {sig(goname, p, r, target, named=False)} {{\n\treturn {ret}\n}}\n\n")

    def call(goname, p, r, target):
        args = "ctx, c" + (", t" if target else "") + (", p" if p else "")
        return f"result(b.{goname}({args}))" if r else f"nil, b.{goname}({args})"

    def decode(rex, p):
        if not p:
            return "\t\tif err := checkObject(raw); err != nil {\n\t\t\treturn nil, err\n\t\t}\n"
        req = "".join(f', "{k}"' for k in required[rex])
        return f"\t\tp := new({p})\n\t\tif err := decode(raw, p{req}); err != nil {{\n\t\t\treturn nil, err\n\t\t}}\n"

    with open(os.path.join(out, "dispatch_gen.go"), "w") as f:
        f.write(hdr + 'import (\n\t"context"\n\t"encoding/json"\n\n\t"github.com/elonnzhang/herdrex/pkg/rex/server"\n)\n\n')
        f.write("// handlers serve each Rex call that a Backend method serves, by Rex name.\n"
                "var handlers = map[string]func(b Backend) server.Handler{\n")
        for rex, goname, p, r, target in iface:
            if target:
                continue
            f.write(f'\t"{rex}": func(b Backend) server.Handler {{\n'
                    f"\t\treturn func(ctx context.Context, c *server.Client, raw json.RawMessage) (any, error) {{\n"
                    f"{decode(rex, p).replace(chr(9)+chr(9), chr(9)*3)}"
                    f"\t\t\treturn {call(goname, p, r, False)}\n\t\t}}\n\t}},\n")
        f.write("}\n\n")
        f.write("// blockMethods serve the terminal block methods, by method name, with the\n"
                "// call's args as raw.\n"
                "var blockMethods = map[string]func(b Backend) blockHandler{\n")
        for rex, goname, p, r, target in iface:
            if not target:
                continue
            f.write(f'\t"{rex[len(TERMINAL) + 1:]}": func(b Backend) blockHandler {{\n'
                    f"\t\treturn func(ctx context.Context, c *server.Client, t BlockTarget, raw json.RawMessage) (any, error) {{\n"
                    f"{decode(rex, p).replace(chr(9)+chr(9), chr(9)*3)}"
                    f"\t\t\treturn {call(goname, p, r, True)}\n\t\t}}\n\t}},\n")
        f.write("}\n")

    with open(os.path.join(out, "api_gen.go"), "w") as f:
        f.write(hdr + 'import (\n\t"context"\n\n\t"github.com/elonnzhang/herdrex/pkg/rex/server"\n)\n\n')
        f.write("// The Rex server this package follows, and the schema it was generated from.\n"
                "const (\n"
                f'\tRexVersion     = "{a.rex_version}"\n'
                f'\tRexCommit      = "{a.rex_commit}"\n'
                f"\tAPIRevision    = {a.api_revision}\n"
                f"\tAPIMinRevision = {a.api_min_revision}\n"
                f'\tSchemaSHA256   = "{hashlib.sha256(raw).hexdigest()}"\n'
                ")\n\n")
        for cat, doc, ms in CATEGORIES:
            f.write(f"// {cat} {doc}\ntype {cat} interface {{\n")
            for x in ms:
                rex, goname, p, r, _ = next(c for c in calls if c[0] == x)
                f.write(f"\t// {rex}\n\t{sig(goname, p, r)}\n")
            f.write("}\n\n")
        f.write("// Terminal serves the block events and block methods of terminal blocks.\n"
                "// block.method calls the Terminal method its method field names.\n"
                "type Terminal interface {\n")
        f.write(f"\t// block.event\n\t{sig(be[1], be[2], be[3])}\n")
        for rex, goname, p, r in tcalls:
            f.write(f"\t// {rex}\n\t{sig(goname, p, r, target=True)}\n")
        f.write("}\n\n")
        f.write("// Methods lists every Rex call and the Go method that serves it.\n"
                "var Methods = []Method{\n")
        for rex, goname, p, r, cat in calls:
            if rex == "block.event":
                cat = "Terminal"
            builtin = BUILTIN.get(rex, "")
            if builtin:
                goname = ""
            since = f", Since: {SINCE[rex]}" if rex in SINCE else ""
            since += ", Idempotent: true" if rex in idempotent else ""
            f.write(f'\t{{Rex: "{rex}", Go: "{goname}", Interface: "{cat}", ServedBy: "{builtin}"{since}}},\n')
        for rex, goname, p, r in tcalls:
            f.write(f'\t{{Rex: "{rex}", Go: "{goname}", Interface: "Terminal", BlockMethod: true}},\n')
        f.write("}\n")

    now = {c[0] for c in calls} | {c[0] for c in tcalls}
    for name in sorted(set(SINCE) - now):
        sys.exit(f"gogen: SINCE names {name}, which the schema lacks")
    if before is not None:
        for name in sorted(now - before):
            print(f"gogen: added {name}", file=sys.stderr)
        for name in sorted(before - now):
            print(f"gogen: removed {name}", file=sys.stderr)


main()
