#!/usr/bin/env python3
"""Build a modern, multilingual corpus from HN comments and Stack Overflow answers."""
import gzip
import html
import json
import random
import re
import sys
import time
import urllib.request
from pathlib import Path

OUT = Path(sys.argv[1] if len(sys.argv) > 1 else "/tmp/stylebench/dataset-modern.json")
HN_USERS = ["tptacek", "patio11", "jacquesm", "simonw", "rachelbythebay"]
SO_SITES = ["stackoverflow", "pt.stackoverflow", "es.stackoverflow", "ru.stackoverflow", "ja.stackoverflow"]


def get_json(url):
    req = urllib.request.Request(url, headers={"User-Agent": "Mozilla/5.0 (style-benchmark)", "Accept-Encoding": "gzip"})
    with urllib.request.urlopen(req, timeout=60) as response:
        raw = response.read()
        if response.headers.get("Content-Encoding") == "gzip":
            raw = gzip.decompress(raw)
        return json.loads(raw)


def clean_html(value):
    value = re.sub(r"<pre\b[^>]*>.*?</pre>", " ", value or "", flags=re.I | re.S)
    value = re.sub(r"<code\b[^>]*>.*?</code>", " ", value, flags=re.I | re.S)
    value = re.sub(r"<(?:p|br|div|li|blockquote)\b[^>]*>", "\n", value, flags=re.I)
    value = re.sub(r"<[^>]+>", "", value)
    return re.sub(r"\s+", " ", html.unescape(value)).strip()


def make_chunks(texts):
    chunks = []
    buf = ""
    for text in texts:
        text = clean_html(text)
        if not text:
            continue
        pieces = re.split(r"(?<=[.!?。！？])\s+", text) if len(text) > 900 else [text]
        for piece in pieces:
            if len(buf) + len(piece) + 1 > 900:
                if len(buf) >= 250:
                    chunks.append(buf)
                buf = ""
            buf = (buf + " " + piece).strip()
            while len(buf) > 900:
                chunks.append(buf[:900])
                buf = buf[900:].strip()
        if len(buf) >= 400:
            chunks.append(buf)
            buf = ""
    if len(buf) >= 250:
        chunks.append(buf)
    return chunks


def usable(chunks):
    out = []
    for chunk in chunks:
        if not (250 <= len(chunk) <= 900):
            continue
        letters = sum(c.isalpha() or c.isspace() for c in chunk)
        if letters / max(1, len(chunk)) < 0.78:
            continue
        out.append(chunk)
    return out


def hn_chunks(user):
    texts = []
    for page in range(2):
        url = f"https://hn.algolia.com/api/v1/search?tags=comment,author_{user}&hitsPerPage=1000&page={page}"
        data = get_json(url)
        texts.extend(hit.get("comment_text", "") for hit in data.get("hits", []))
        if len(data.get("hits", [])) < 1000:
            break
    return usable(make_chunks(texts))


def so_chunks(site):
    users = get_json(f"https://api.stackexchange.com/2.3/users?order=desc&sort=reputation&site={site}&pagesize=8")["items"]
    for user in users:
        url = (f"https://api.stackexchange.com/2.3/users/{user['user_id']}/answers"
               f"?order=desc&sort=votes&site={site}&pagesize=100&filter=withbody")
        data = get_json(url)
        texts = [item.get("body", "") for item in data.get("items", [])]
        chunks = usable(make_chunks(texts))
        if len(chunks) >= 25:
            return user["display_name"], chunks
        time.sleep(1)
    raise RuntimeError(f"no {site} user with enough prose answers")


def main():
    rng = random.Random(20261214)
    authors = []
    for user in HN_USERS:
        chunks = hn_chunks(user)
        rng.shuffle(chunks)
        if len(chunks) < 25:
            raise SystemExit(f"HN {user}: only {len(chunks)} chunks")
        authors.append({"name": f"hn:{user}", "test": chunks[:10], "reference": chunks[10:25]})
        print(f"hn:{user}: {len(chunks)} chunks", file=sys.stderr)
    for site in SO_SITES:
        display, chunks = so_chunks(site)
        rng.shuffle(chunks)
        authors.append({"name": f"{site}:{display}", "test": chunks[:10], "reference": chunks[10:25]})
        print(f"{site}:{display}: {len(chunks)} chunks", file=sys.stderr)
        time.sleep(1)
    OUT.parent.mkdir(parents=True, exist_ok=True)
    OUT.write_text(json.dumps({"authors": authors}, ensure_ascii=False, indent=2))
    print(f"wrote {OUT}", file=sys.stderr)


if __name__ == "__main__":
    main()
