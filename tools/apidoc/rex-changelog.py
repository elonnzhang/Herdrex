"""Record the Rex Server entries of Superlogical's public changelog.

Usage:
  python3 -I tools/apidoc/rex-changelog.py [CHANGELOG_HTML] docs/ref

Without CHANGELOG_HTML it downloads https://www.superlogical.com/rex/changelog.
It writes docs/ref/rex-changelog.md with every Rex Server release, newest
first, and prints the releases that are new since the last run. The app
entries (Mac, iOS, Windows) are left out; each says which server it includes.
"""
import html
import os
import re
import sys
import urllib.request
from html.parser import HTMLParser

URL = "https://www.superlogical.com/rex/changelog"


class Notes(HTMLParser):
    """Turns a release's notes into Markdown: list items, bold, code, links."""

    def __init__(self):
        super().__init__(convert_charrefs=True)
        self.out = []
        self.depth = 0

    def handle_starttag(self, tag, attrs):
        if tag == "li":
            self.out.append("\n" + "  " * max(self.depth - 1, 0) + "- ")
        elif tag in ("ul", "ol"):
            self.depth += 1
        elif tag == "strong":
            self.out.append("**")
        elif tag == "code":
            self.out.append("`")
        elif tag == "p":
            self.out.append("\n\n")
        elif tag == "br":
            self.out.append("\n")

    def handle_endtag(self, tag):
        if tag in ("ul", "ol"):
            self.depth -= 1
        elif tag == "strong":
            self.out.append("**")
        elif tag == "code":
            self.out.append("`")

    def handle_data(self, data):
        self.out.append(re.sub(r"\s+", " ", data))

    def text(self):
        s = "".join(self.out)
        s = re.sub(r"[ \t]+\n", "\n", s)
        s = re.sub(r"\n{3,}", "\n\n", s)
        return s.strip()


RELEASE = re.compile(
    r'<li class="release[^"]*" id="(server-[^"]+)">.*?<time[^>]*datetime="([^"]+)"[^>]*>([^<]*)</time>'
    r".*?<h2[^>]*>.*?<a[^>]*>([^<]+)</a>.*?<div class=\"devlog-prose notes[^\"]*\">(.*?)</div></article>",
    re.S,
)


def releases(page):
    out = []
    for anchor, when, day, title, notes in RELEASE.findall(page):
        p = Notes()
        p.feed(notes)
        out.append({"anchor": anchor, "date": when[:10], "day": day.strip(), "title": html.unescape(title.strip()), "notes": p.text()})
    return out


def main():
    if len(sys.argv) not in (2, 3):
        sys.exit(__doc__)
    out_dir = sys.argv[-1]
    if len(sys.argv) == 3:
        page = open(sys.argv[1], encoding="utf-8").read()
    else:
        req = urllib.request.Request(URL, headers={"User-Agent": "Mozilla/5.0"})
        with urllib.request.urlopen(req, timeout=30) as r:
            page = r.read().decode("utf-8")
    rel = releases(page)
    if not rel:
        sys.exit("rex-changelog: found no Rex Server releases; the page's layout may have changed")
    path = os.path.join(out_dir, "rex-changelog.md")
    seen = set()
    if os.path.exists(path):
        seen = set(re.findall(r"^## (Rex Server \S+)", open(path, encoding="utf-8").read(), re.M))
    lines = [
        "# Rex Server changelog(生成)",
        "",
        f"由 `tools/apidoc/rex-changelog.py` 从 <{URL}> 的 Server 条目生成，不要手改。"
        "Mac、iOS、Windows 客户端的条目不收，它们各自写明内含哪个 Server 版本。"
        "API 层面的变化以 `rex-revisions.md` 为准。",
        "",
    ]
    for r in rel:
        lines += [f"## {r['title']}", "", f"{r['date']} · <{URL}#{r['anchor']}>", "", r["notes"], ""]
    with open(path, "w", encoding="utf-8") as f:
        f.write("\n".join(lines).rstrip() + "\n")
    new = [r["title"] for r in rel if r["title"] not in seen]
    if not seen:
        print(f"rex-changelog: recorded {len(rel)} Rex Server releases, newest {rel[0]['title']}")
    elif not new:
        print("rex-changelog: no new Rex Server releases")
    for t in new if seen else []:
        print(f"rex-changelog: new release {t}")


main()
