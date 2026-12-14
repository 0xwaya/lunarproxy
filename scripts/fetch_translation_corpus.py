#!/usr/bin/env python3
"""Build a content-controlled style corpus from aligned Bible translations."""
import json
import random
import re
import sys
import urllib.request
from pathlib import Path

TRANSLATIONS = ["KJV", "ASV", "YLT", "Darby", "Geneva1599", "BBE", "BSB", "Webster", "ACV", "Anderson"]
BASE = "https://raw.githubusercontent.com/scrollmapper/bible_databases/master/formats/json"
OUT = Path(sys.argv[1] if len(sys.argv) > 1 else "/tmp/stylebench/dataset-translations.json")
CACHE = OUT.parent / "translations"
CACHE.mkdir(parents=True, exist_ok=True)


def load(name):
    path = CACHE / f"{name}.json"
    if not path.exists():
        req = urllib.request.Request(f"{BASE}/{name}.json", headers={"User-Agent": "Mozilla/5.0"})
        with urllib.request.urlopen(req, timeout=120) as response:
            path.write_bytes(response.read())
    return json.loads(path.read_text())


def norm_book(name):
    return re.sub(r"[^a-z0-9]+", "", name.lower())


def main():
    data = {name: load(name) for name in TRANSLATIONS}
    maps = {}
    for name, doc in data.items():
        entries = {}
        for book in doc["books"]:
            key = norm_book(book["name"])
            for chapter in book["chapters"]:
                for verse in chapter["verses"]:
                    entries[(key, int(chapter["chapter"]), int(verse["verse"]))] = verse["text"].strip()
        maps[name] = entries
    common = set.intersection(*(set(m) for m in maps.values()))
    by_chapter = {}
    for book, chapter, verse in common:
        by_chapter.setdefault((book, chapter), []).append(verse)
    passages = []
    for (book, chapter), verses in by_chapter.items():
        verses.sort()
        run = []
        for verse in verses:
            candidate = run + [verse]
            texts = [maps[name][(book, chapter, v)] for name in TRANSLATIONS for v in candidate]
            if any(len(t) > 900 for t in texts):
                if len(run) >= 1 and all(len(maps[name][(book, chapter, v)]) >= 250 for name in TRANSLATIONS for v in run):
                    passages.append((book, chapter, run))
                run = []
                continue
            run = candidate
            if all(sum(len(maps[name][(book, chapter, v)]) for v in run) >= 250 for name in TRANSLATIONS):
                passages.append((book, chapter, run))
                run = []
        # leftover run is dropped; it is usually too short
    rng = random.Random(20261214)
    rng.shuffle(passages)
    if len(passages) < 25:
        raise SystemExit(f"only {len(passages)} aligned passages")
    selected = passages[:25]
    authors = []
    for name in TRANSLATIONS:
        texts = []
        for book, chapter, verses in selected:
            text = " ".join(maps[name][(book, chapter, verse)] for verse in verses)
            texts.append(re.sub(r"\s+", " ", text).strip())
        authors.append({"name": name, "language": "en", "test": texts[:10], "reference": texts[10:25]})
        print(name, len(texts), file=sys.stderr)
    OUT.parent.mkdir(parents=True, exist_ok=True)
    OUT.write_text(json.dumps({"authors": authors}, ensure_ascii=False, indent=2))
    print(f"wrote {OUT} with {len(passages)} aligned passages", file=sys.stderr)


if __name__ == "__main__":
    main()
