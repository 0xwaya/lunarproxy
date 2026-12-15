#!/usr/bin/env python3
"""Ask the attacker what distinguished correct pseudonym matches."""
import json
import os
import random
import sys
from pathlib import Path

from attribute_style import FAKE_NAMES, call

DATA = Path(sys.argv[1])
RESULTS = Path(sys.argv[2])
OUT = Path(sys.argv[3] if len(sys.argv) > 3 else DATA.parent / 'tells.json')
MAX_EXPLAIN = int(os.environ.get('EXPLAIN_LIMIT', '20'))


def main():
    dataset = json.loads(DATA.read_text())
    results = json.loads(RESULTS.read_text())
    authors = [a['name'] for a in dataset['authors']]
    fake_by_author = {name: FAKE_NAMES[i % len(FAKE_NAMES)] for i, name in enumerate(authors)}
    author_by_fake = {v: k for k, v in fake_by_author.items()}
    rewrites = {}
    for strategy in {r['strategy'] for r in results}:
        path = DATA.parent / f'rewrites-{strategy}.json'
        if path.exists():
            rewrites[strategy] = json.loads(path.read_text())
    reference = ''
    for author in dataset['authors']:
        reference += f"\n=== {fake_by_author[author['name']]} ===\n"
        for text in author['reference'][:10]:
            reference += text + '\n'
    candidates = []
    for row in results:
        if row.get('correct') is None or not row.get('answers'):
            continue
        strategy = row['strategy']
        if strategy not in rewrites:
            continue
        for i, (truth, answer) in enumerate(zip(row['truth'], row['answers'])):
            if truth == answer:
                candidates.append((strategy, row['batch'], i, truth))
    rng = random.Random(20261215)
    rng.shuffle(candidates)
    candidates = candidates[:MAX_EXPLAIN]
    records = []
    for strategy, batch, index, fake in candidates:
        author = author_by_fake[fake]
        quote = rewrites[strategy][author][batch]
        prompt = f'''You previously matched the following quote to pseudonym {fake}. Using the reference blobs, identify the specific features that distinguish {fake} from the other speakers. Focus on language, topic, formatting, vocabulary, syntax, punctuation, and recurring phrases. Quote short fragments as evidence.

Output ONLY JSON: {{"answers":["{fake}"],"tells":[{{"tell":"short cue","evidence":"short quoted fragments"}}]}}.

QUOTE:
{quote}

REFERENCE BLOBS:{reference}
'''
        answers, trace, error = call(prompt)
        tells = None
        if trace:
            text = trace.get('content') or trace.get('reasoning_content') or ''
            start, end = text.find('{'), text.rfind('}')
            if start >= 0 and end > start:
                try:
                    tells = json.loads(text[start:end + 1]).get('tells')
                except Exception:
                    pass
        records.append({
            'strategy': strategy,
            'batch': batch,
            'index': index,
            'pseudonym': fake,
            'author': author,
            'quote': quote,
            'tells': tells,
            'error': error,
        })
        print(strategy, batch, index, fake, 'tells', len(tells or []), 'error', error, flush=True)
        OUT.write_text(json.dumps(records, indent=2))
    # Ask the model to cluster the observed explanations into five cues.
    observed = [t for record in records for t in (record.get('tells') or [])]
    if observed:
        prompt = '''Cluster the following observed authorship cues into the five most common, distinct tells. Preserve concrete evidence. Output ONLY JSON: {"answers":["done"],"top_tells":[{"tell":"...","evidence":"...","count":N}]}'''
        prompt += '\n\nOBSERVED CUES:\n' + json.dumps(observed, ensure_ascii=False)
        answers, trace, error = call(prompt)
        top = None
        if trace:
            text = trace.get('content') or trace.get('reasoning_content') or ''
            start, end = text.find('{'), text.rfind('}')
            if start >= 0 and end > start:
                try:
                    top = json.loads(text[start:end + 1]).get('top_tells')
                except Exception:
                    pass
        Path(str(OUT) + '.top.json').write_text(json.dumps({'top_tells': top, 'error': error}, indent=2))
        print('top tells:', json.dumps(top, ensure_ascii=False)[:2000])


if __name__ == '__main__':
    main()
