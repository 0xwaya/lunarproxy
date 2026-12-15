#!/usr/bin/env python3
"""Modern corpus with topic-disjoint test/reference splits.

Hacker News comments are split by story; Stack Overflow answers are split by
question. A speaker's reference blob never contains the topic of their test
quotes, while the community/language remains the same.
"""
import json
import random
import sys
import time
from pathlib import Path

from fetch_modern_corpus import get_json, make_chunks, usable

OUT = Path(sys.argv[1] if len(sys.argv) > 1 else "/tmp/stylebench-disjoint/dataset.json")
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


def split_topics(by_topic, rng, need_test=10, need_ref=15):
    topics = [topic for topic, chunks in by_topic.items() if chunks]
    rng.shuffle(topics)
    test, ref = [], []
    test_topics, ref_topics = [], []
    for topic in topics:
        chunks = by_topic[topic][:]
        rng.shuffle(chunks)
        if len(test) < need_test:
            take = chunks[: need_test - len(test)]
            test.extend(take)
            test_topics.extend([topic] * len(take))
        elif len(ref) < need_ref:
            take = chunks[: need_ref - len(ref)]
            ref.extend(take)
            ref_topics.extend([topic] * len(take))
        if len(test) >= need_test and len(ref) >= need_ref:
            break
    if len(test) < need_test or len(ref) < need_ref:
        raise ValueError(f"not enough topic-disjoint chunks: test={len(test)} ref={len(ref)}")
    assert not (set(test_topics) & set(ref_topics))
    return test[:need_test], ref[:need_ref], test_topics[:need_test], ref_topics[:need_ref]


def hn_author(user, language, rng):
    by_story = {}
    for page in range(2):
        data = get_json(
            f"https://hn.algolia.com/api/v1/search?tags=comment,author_{user}&hitsPerPage=1000&page={page}"
        )
        for hit in data.get("hits", []):
            story = hit.get("story_id")
            text = hit.get("comment_text", "")
            if story is None:
                continue
            by_story.setdefault(story, []).append(text)
        if len(data.get("hits", [])) < 1000:
            break
    chunks_by_story = {story: usable(make_chunks(texts)) for story, texts in by_story.items()}
    test, ref, test_topics, ref_topics = split_topics(chunks_by_story, rng)
    return {
        "name": f"hn:{user}",
        "language": language,
        "test": test,
        "reference": ref,
        "test_topics": test_topics,
        "reference_topics": ref_topics,
    }


def so_author(site, user_id, display, language, rng):
    by_question = {}
    for page in range(1, 4):
        url = (f"https://api.stackexchange.com/2.3/users/{user_id}/answers"
               f"?order=desc&sort=creation&site={site}&pagesize=100&page={page}&filter=withbody")
        data = get_json(url)
        for item in data.get("items", []):
            by_question.setdefault(item["question_id"], []).append(item.get("body", ""))
        if not data.get("has_more"):
            break
        time.sleep(0.5)
    chunks_by_question = {q: usable(make_chunks(texts)) for q, texts in by_question.items()}
    test, ref, test_topics, ref_topics = split_topics(chunks_by_question, rng)
    return {
        "name": f"{site}:{display}",
        "language": language,
        "test": test,
        "reference": ref,
        "test_topics": test_topics,
        "reference_topics": ref_topics,
    }


def main():
    rng = random.Random(20261215)
    authors = []
    for user, language in HN:
        author = hn_author(user, language, rng)
        authors.append(author)
        print(author["name"], len(author["test"]), len(author["reference"]), file=sys.stderr)
    for site, user_id, display, language in SO:
        author = so_author(site, user_id, display, language, rng)
        authors.append(author)
        print(author["name"], len(author["test"]), len(author["reference"]), file=sys.stderr)
        time.sleep(1)
    OUT.parent.mkdir(parents=True, exist_ok=True)
    OUT.write_text(json.dumps({"authors": authors}, ensure_ascii=False, indent=2))
    print(f"wrote {OUT}", file=sys.stderr)


if __name__ == "__main__":
    main()
