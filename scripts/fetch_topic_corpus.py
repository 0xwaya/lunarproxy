#!/usr/bin/env python3
"""Topic-controlled modern corpus: two Python answerers per Stack Overflow language."""
import json
import random
import sys
import time
from pathlib import Path

from fetch_modern_corpus import get_json, make_chunks, usable

OUT = Path(sys.argv[1] if len(sys.argv) > 1 else "/tmp/stylebench/dataset-topic.json")
SITES = [
    ("stackoverflow", "en"),
    ("pt.stackoverflow", "pt"),
    ("es.stackoverflow", "es"),
    ("ru.stackoverflow", "ru"),
    ("ja.stackoverflow", "ja"),
]


def main():
    rng = random.Random(20261214)
    authors = []
    for site, language in SITES:
        users = get_json(
            f"https://api.stackexchange.com/2.3/users?order=desc&sort=reputation&site={site}&pagesize=10"
        )["items"]
        chosen = 0
        for user in users:
            url = (f"https://api.stackexchange.com/2.3/users/{user['user_id']}/answers"
                   f"?order=desc&sort=votes&site={site}&pagesize=100&tagged=python&filter=withbody")
            data = get_json(url)
            chunks = usable(make_chunks([item.get("body", "") for item in data.get("items", [])]))
            if len(chunks) < 25:
                time.sleep(1)
                continue
            rng.shuffle(chunks)
            authors.append({
                "name": f"{site}:{user['display_name']}",
                "language": language,
                "test": chunks[:10],
                "reference": chunks[10:25],
            })
            print(f"{site}:{user['display_name']} ({language}): {len(chunks)} chunks", file=sys.stderr)
            chosen += 1
            if chosen == 2:
                break
            time.sleep(1)
        if chosen != 2:
            raise SystemExit(f"{site}: only {chosen} usable answerers")
        time.sleep(1)
    OUT.parent.mkdir(parents=True, exist_ok=True)
    OUT.write_text(json.dumps({"authors": authors}, ensure_ascii=False, indent=2))
    print(f"wrote {OUT}", file=sys.stderr)


if __name__ == "__main__":
    main()
