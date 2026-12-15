#!/usr/bin/env python3
"""Balanced modern corpus: HN and Stack Overflow speakers, paired by language."""
import json
import random
import sys
import time
from pathlib import Path

from fetch_modern_corpus import get_json, hn_chunks, make_chunks, usable

OUT = Path(sys.argv[1] if len(sys.argv) > 1 else "/tmp/stylebench-modern/dataset.json")
HN = [("tptacek", "en"), ("simonw", "en")]
SO = [
    ("stackoverflow", 22656, "Jon Skeet", "en"),
    ("stackoverflow", 6309, "VonC", "en"),
    ("pt.stackoverflow", 101, "Maniero", "pt"),
    ("pt.stackoverflow", 129, "Sergio", "pt"),
    ("es.stackoverflow", 95, "Jorgesys", "es"),
    ("es.stackoverflow", 29967, "A. Cedano", "es"),
    ("ja.stackoverflow", 4236, "sayuri", "ja"),
    ("ja.stackoverflow", 19110, "nekketsuuu", "ja"),
]


def so_user_chunks(site, user_id):
    url = (f"https://api.stackexchange.com/2.3/users/{user_id}/answers"
           f"?order=desc&sort=votes&site={site}&pagesize=100&filter=withbody")
    data = get_json(url)
    return usable(make_chunks([item.get("body", "") for item in data.get("items", [])]))


def main():
    rng = random.Random(20261214)
    authors = []
    for user, language in HN:
        chunks = hn_chunks(user)
        if len(chunks) < 25:
            raise SystemExit(f"HN {user}: only {len(chunks)} chunks")
        rng.shuffle(chunks)
        authors.append({"name": f"hn:{user}", "language": language, "test": chunks[:10], "reference": chunks[10:25]})
        print(f"hn:{user}: {len(chunks)} chunks", file=sys.stderr)
    for site, user_id, display, language in SO:
        chunks = so_user_chunks(site, user_id)
        if len(chunks) < 25:
            raise SystemExit(f"{site}:{display}: only {len(chunks)} chunks")
        rng.shuffle(chunks)
        authors.append({"name": f"{site}:{display}", "language": language, "test": chunks[:10], "reference": chunks[10:25]})
        print(f"{site}:{display}: {len(chunks)} chunks", file=sys.stderr)
        time.sleep(1)
    OUT.parent.mkdir(parents=True, exist_ok=True)
    OUT.write_text(json.dumps({"authors": authors}, ensure_ascii=False, indent=2))
    print(f"wrote {OUT}", file=sys.stderr)


if __name__ == "__main__":
    main()
