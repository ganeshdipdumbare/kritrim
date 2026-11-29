#!/usr/bin/env python3
"""Checks docs/site.html: every in-page link resolves, every page is in NAV
(docs/assets/site.js) exactly once, and every NAV entry is a page.

    python3 docs/check.py
"""
import re, sys, os
from html.parser import HTMLParser

here = os.path.dirname(os.path.abspath(__file__))
html = open(os.path.join(here, "site.html"), encoding="utf-8").read()
js = open(os.path.join(here, "assets", "site.js"), encoding="utf-8").read()

class P(HTMLParser):
    def __init__(self):
        super().__init__()
        self.ids, self.pages, self.hrefs, self.dups = set(), [], [], []
        self.page = None
    def handle_starttag(self, tag, attrs):
        a = dict(attrs)
        if "id" in a:
            if a["id"] in self.ids:
                self.dups.append(a["id"])
            self.ids.add(a["id"])
        if tag == "section" and "page" in (a.get("class") or "").split():
            self.pages.append(a["id"])
            self.page = a["id"]
        if tag == "a" and (a.get("href") or "").startswith("#"):
            self.hrefs.append((self.page, a["href"][1:]))

p = P()
p.feed(html)
nav_src = js[js.index("var NAV = ["):js.index("];", js.index("var NAV = ["))]
nav = [m for m in re.findall(r'"([a-z0-9-]+)"', nav_src)]
alias = dict(re.findall(r'"?([a-z0-9-]+)"?: "([a-z0-9-]+)"', js[js.index("var ALIAS"):js.index("};", js.index("var ALIAS"))]))

errors = []
for d in p.dups:
    errors.append("duplicate id: " + d)
for page, h in p.hrefs:
    if h and h not in p.ids:
        errors.append("broken link #%s on page %s" % (h, page))
for pg in p.pages:
    n = nav.count(pg)
    if n != 1:
        errors.append("page %s appears %d times in NAV" % (pg, n))
for n in nav:
    if n not in p.pages:
        errors.append("NAV entry %s is not a page" % n)
for old, new in alias.items():
    if new not in p.pages:
        errors.append("alias %s -> %s points nowhere" % (old, new))
    if old in p.ids:
        errors.append("alias %s shadows a real id" % old)
for e in errors:
    print(e)
print("%d pages, %d in-page links, %d problems" % (len(p.pages), len(p.hrefs), len(errors)))
sys.exit(1 if errors else 0)
