"""Record the Rex API revision history that the Rex app carries.

Usage:
  python3 -I tools/apidoc/rex-revisions.py REX_APP_BIN docs/ref

REX_APP_BIN is the app's executable, such as
/Applications/Rex.app/Contents/MacOS/Rex. The Rex server binary does not
carry the history. The script writes docs/ref/rex-revisions.json, the
history as the app has it, and docs/ref/rex-revisions.md, one row per
revision, and prints the revisions that are new since the last run.
"""
import json
import os
import sys

MARK = b'"doc": "first documented revision"'


def extract(path):
    data = open(path, "rb").read()
    i = data.find(MARK)
    if i < 0:
        sys.exit(f"rex-revisions: {path} carries no revision history")
    start = data.rfind(b"\x00", 0, i) + 1
    end = data.find(b"\x00", i)
    doc = json.loads(data[start:end])
    if not isinstance(doc.get("revisions"), list) or "current" not in doc:
        sys.exit(f"rex-revisions: the history in {path} has no revisions")
    return doc


def cell(s):
    return s.replace("|", "\\|").replace("\n", " ")


def changes(r):
    """The fields a revision added, as names with their paths, and its rewrites."""
    out = []
    for c in r.get("changes", []):
        kind, name = c.get("kind", ""), c.get("name", "")
        if kind == "hide":
            out.append(f"`{name}` " + ", ".join(f"`{p}`" for p in c.get("paths", [])))
        elif kind == "rename":
            out.append(f"`{name}` `{c.get('from', '')}` → `{c.get('to', '')}`")
        elif kind == "rewrite":
            names = ", ".join(f"`{n}`" for n in c.get("names", []))
            out.append(f"改写 {names}: {cell(c.get('doc', ''))}")
        elif kind:
            out.append(f"{kind} `{name}`" if name else kind)
    return "<br>".join(out)


def markdown(doc, version):
    lines = [
        "# Rex API revision 历史(生成)",
        "",
        f"由 `tools/apidoc/rex-revisions.py` 从 Rex.app {version} 内置的变更表生成,不要手改。"
        f"当前 revision {doc['current']},最低 {doc.get('min', 0)}。每个 revision 的完整说明在 "
        "`rex-revisions.json` 的 `notes`。",
        "",
        "新增字段一栏是 Rex 对更低 revision 的连接隐藏的字段(`hide`),路径里的 `-` 表示数组的每一项。",
        "",
        "| revision | 说明 | 新增方法与事件 | 新增字段与改写 |",
        "|---:|---|---|---|",
    ]
    for r in doc["revisions"]:
        added = ", ".join(f"`{a}`" for a in r.get("added", []))
        lines.append(f"| {r['at']} | {cell(r.get('doc', ''))} | {added} | {changes(r)} |")
    return "\n".join(lines) + "\n"


def app_version(binary):
    plist = os.path.join(os.path.dirname(os.path.dirname(binary)), "Info.plist")
    try:
        import plistlib

        with open(plist, "rb") as f:
            return plistlib.load(f).get("CFBundleShortVersionString", "?")
    except (OSError, ValueError):
        return "?"


def main():
    if len(sys.argv) != 3:
        sys.exit(__doc__)
    binary, out_dir = sys.argv[1], sys.argv[2]
    doc = extract(binary)
    json_path = os.path.join(out_dir, "rex-revisions.json")
    seen = -1
    if os.path.exists(json_path):
        seen = max((r["at"] for r in json.load(open(json_path))["revisions"]), default=-1)
    with open(json_path, "w") as f:
        json.dump(doc, f, indent=1, ensure_ascii=False)
        f.write("\n")
    with open(os.path.join(out_dir, "rex-revisions.md"), "w") as f:
        f.write(markdown(doc, app_version(binary)))
    new = [r for r in doc["revisions"] if r["at"] > seen]
    if seen < 0:
        print(f"rex-revisions: recorded revisions 0..{doc['current']}")
    elif not new:
        print(f"rex-revisions: no revisions after {seen}")
    for r in new if seen >= 0 else []:
        print(f"rex-revisions: new revision {r['at']}: {r.get('doc', '')}")


main()
