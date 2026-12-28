#!/usr/bin/env python3
"""Check the built site: links, page metadata, images, and third-party requests.

`zensical build --strict` checks only the links between Markdown files. This
reads the HTML it wrote, so it also covers the landing page and the theme. It also
checks that llms.txt lists every page and links to nothing that is gone.
"""

import re
import sys
from collections import defaultdict
from html.parser import HTMLParser
from pathlib import Path
from urllib.parse import unquote, urldefrag, urljoin, urlsplit

SITE_URL = "https://filemonk.mrkaran.dev/"
# Pages that llms.txt leaves out: the landing page, the index, and plans.
UNLISTED = {SITE_URL, SITE_URL + "docs/", SITE_URL + "roadmap/"}
# Attributes that make the browser fetch something when the page loads.
LOADED = {"img": ["src"], "script": ["src"], "source": ["src"], "iframe": ["src"], "video": ["src", "poster"]}
LOADED_RELS = {"stylesheet", "icon", "apple-touch-icon", "preload", "modulepreload", "preconnect", "dns-prefetch"}


class Page(HTMLParser):
    def __init__(self, html):
        super().__init__()
        self.ids, self.links, self.loads, self.images = set(), [], [], []
        self.titles, self.meta, self.canonical = [], {}, None
        self.in_title, self.in_svg = False, False
        self.feed(html)

    def handle_starttag(self, tag, attrs):
        a = dict(attrs)
        self.ids.update(v for k in ("id", "name") if (v := a.get(k)))
        self.in_svg = self.in_svg or tag == "svg"
        if tag == "title" and not self.in_svg:
            self.in_title = True
            self.titles.append("")
        elif tag == "meta" and (key := a.get("name") or a.get("property")):
            self.meta[key] = (a.get("content") or "").strip()
        elif tag == "a" and "href" in a:
            self.links.append(a["href"] or "")
        elif tag == "link":
            rels = set((a.get("rel") or "").split())
            if "canonical" in rels:
                self.canonical = a.get("href")
            (self.loads if rels & LOADED_RELS else self.links).append(a.get("href") or "")
        elif tag == "img":
            self.images.append(a)
        self.loads += [a[k] or "" for k in LOADED.get(tag, []) if k in a]
        if tag in ("img", "source") and a.get("srcset"):
            self.loads += [part.split()[0] for part in a["srcset"].split(",")]

    def handle_endtag(self, tag):
        if tag == "title":
            self.in_title = False
        elif tag == "svg":
            self.in_svg = False

    def handle_data(self, data):
        if self.in_title:
            self.titles[-1] += data


def check(site):
    files = sorted(site.rglob("*.html"))
    if not files:
        return [f"no pages in {site}; build the site first"]
    pages = {f: Page(f.read_text(encoding="utf-8")) for f in files}
    problems, seen = [], defaultdict(list)

    for file, page in pages.items():
        name = file.relative_to(site).as_posix()
        url = urljoin(SITE_URL, name.removesuffix("index.html"))
        report = lambda text: problems.append(f"{name}: {text}")  # noqa: B023, E731
        error_page = name == "404.html"

        title = page.titles[0].strip() if page.titles else ""
        for key, value in (("title", title), ("description", page.meta.get("description", ""))):
            if not value:
                report(f"no {key}")
            elif not error_page:
                seen[key, value].append(name)
        if not error_page and page.canonical != url:
            report(f"canonical address is {page.canonical}, expected {url}")

        for image in page.images:
            missing = [k for k in ("alt", "width", "height") if k not in image]
            # The theme's logo has no size, and its CSS sets one.
            if missing and image.get("src", "").rpartition("/")[2] != "favicon.svg":
                report(f"image {image.get('src')} has no {', '.join(missing)}")

        social = [v for k in ("og:image", "twitter:image") if (v := page.meta.get(k))]
        for link in dict.fromkeys(page.links + page.loads + social):
            target, fragment = urldefrag(urljoin(url, link))
            if not target.startswith(SITE_URL):
                if link in page.loads and urlsplit(target).scheme != "data":
                    report(f"loads {link} from another site")
                continue
            path = site / unquote(urlsplit(target).path).lstrip("/")
            path = path / "index.html" if path.is_dir() else path
            if not path.is_file():
                report(f"broken link {link}")
            elif fragment and path in pages and unquote(fragment) not in pages[path].ids:
                report(f"broken anchor {link}")

    listed = set(re.findall(r"\]\((%s[^)]*)\)" % re.escape(SITE_URL), (site / "llms.txt").read_text(encoding="utf-8")))
    built = {page.canonical for page in pages.values() if page.canonical}
    problems += [f"llms.txt: broken link {url}" for url in sorted(listed - built)]
    problems += [f"llms.txt: does not list {url}" for url in sorted(built - listed - UNLISTED)]

    for (key, value), names in seen.items():
        if len(names) > 1:
            problems.append(f"same {key} on {', '.join(names)}: {value}")
    return problems


if __name__ == "__main__":
    found = check(Path(__file__).parent / "site")
    print("\n".join(found) or "site check passed")
    sys.exit(bool(found))
