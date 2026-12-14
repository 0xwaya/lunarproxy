#!/usr/bin/env python3
"""Build a less-recognizable non-fiction authorship corpus."""
import json
import random
import re
import sys
import urllib.request
from pathlib import Path

BOOKS = {
    "Jane Austen": "https://www.gutenberg.org/cache/epub/42078/pg42078.txt",
    "Mark Twain": "https://www.gutenberg.org/cache/epub/245/pg245.txt",
    "Charles Dickens": "https://www.gutenberg.org/cache/epub/675/pg675.txt",
    "Arthur Conan Doyle": "https://www.gutenberg.org/cache/epub/24951/pg24951.txt",
    "Oscar Wilde": "https://www.gutenberg.org/cache/epub/921/pg921.txt",
    "Edgar Allan Poe": "https://www.gutenberg.org/cache/epub/32037/pg32037.txt",
    "H. G. Wells": "https://www.gutenberg.org/cache/epub/6424/pg6424.txt",
    "Mary Shelley": "https://www.gutenberg.org/cache/epub/74280/pg74280.txt",
    "Lewis Carroll": "https://www.gutenberg.org/cache/epub/28696/pg28696.txt",
    "Bram Stoker": "https://www.gutenberg.org/cache/epub/51391/pg51391.txt",
}

OUT = Path(sys.argv[1] if len(sys.argv) > 1 else "/tmp/stylebench/dataset-nonfiction.json")
RAW = OUT.parent / "raw-nonfiction"
RAW.mkdir(parents=True, exist_ok=True)


def fetch(author, url):
    path = RAW / (re.sub(r"[^a-z0-9]+", "_", author.lower()).strip("_") + ".txt")
    if not path.exists():
        req = urllib.request.Request(url, headers={"User-Agent": "Mozilla/5.0 (style-benchmark)"})
        with urllib.request.urlopen(req, timeout=120) as response:
            path.write_bytes(response.read())
    return path.read_text(encoding="utf-8", errors="replace")


def paragraphs(text):
    start = re.search(r"\*\*\*\s*START OF (?:THE|THIS) PROJECT GUTENBERG EBOOK.*?\*\*\*", text, re.I | re.S)
    end = re.search(r"\*\*\*\s*END OF (?:THE|THIS) PROJECT GUTENBERG EBOOK.*?\*\*\*", text, re.I | re.S)
    if start:
        text = text[start.end():]
    if end:
        text = text[:end.start()]
    result = []
    for block in re.split(r"\n\s*\n", text):
        block = re.sub(r"\s+", " ", block).strip()
        if not (250 <= len(block) <= 900):
            continue
        if re.match(r"(?i)(chapter|contents|illustration|produced by|transcriber|footnotes?|index)", block):
            continue
        letters = sum(c.isalpha() or c.isspace() for c in block)
        if letters / max(1, len(block)) < 0.82:
            continue
        result.append(block)
    return result


def main():
    rng = random.Random(20261214)
    authors = []
    for author, url in BOOKS.items():
        pool = paragraphs(fetch(author, url))
        rng.shuffle(pool)
        if len(pool) < 25:
            raise SystemExit(f"{author}: only {len(pool)} usable paragraphs")
        authors.append({"name": author, "test": pool[:10], "reference": pool[10:25]})
        print(f"{author}: {len(pool)} paragraphs", file=sys.stderr)
    OUT.parent.mkdir(parents=True, exist_ok=True)
    OUT.write_text(json.dumps({"authors": authors}, ensure_ascii=False, indent=2))
    print(f"wrote {OUT}", file=sys.stderr)


if __name__ == "__main__":
    main()
