#!/usr/bin/env python3
"""Deterministic offline working index plus a companion synthetic archive (never real data)."""
import argparse
import collections
import gzip
import json
import math
from pathlib import Path
import random
import re
import sqlite3
import time
import uuid
import zlib

ROOT = Path(__file__).resolve().parents[1]
STAMP = '2026-01-01T00:00:00Z'
WORDS = ('history river winter forest moon science ocean garden secret light shadow city journey memory '
         'empire star stone wind dream island summer storm mountain clock silver distant quiet world '
         'music glass blue road golden paper ancient hidden dawn echo wild heart lantern shore archive').split()
ANCHORS = [('The Name of the Wind', 'Patrick Rothfuss'), ('Dune', 'Frank Herbert'),
           ('The Hobbit', 'J.R.R. Tolkien'), ('Educated', 'Tara Westover'), ('Gone Girl', 'Gillian Flynn'),
           ("Ender's Game", 'Orson Scott Card'), ('Frankenstein', 'Mary Shelley'),
           ('Dune Messiah', 'Frank Herbert'), ('Foundation', 'Isaac Asimov'), ('Hyperion', 'Dan Simmons'),
           ('The Left Hand of Darkness', 'Ursula Le Guin')]


def isbn13(i):
    s = f'978{i:09d}'
    return s + str((-sum(int(c) * (1 if j % 2 == 0 else 3) for j, c in enumerate(s))) % 10)


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument('out', type=Path)
    ap.add_argument('--books', type=int, default=50000)
    ap.add_argument('--libraries', type=int, default=50)
    ap.add_argument('--seed', type=int, default=42)
    ap.add_argument('--archive', type=Path, help='companion synthetic library-info archive; defaults to OUT parent/archive.db')
    a = ap.parse_args()
    if a.books < 100 or a.libraries < 1:
        ap.error('use at least 100 books and 1 library')
    archive = a.archive or a.out.parent / 'archive.db'
    if a.out.exists() or archive.exists() or a.out.resolve() == archive.resolve():
        ap.error('output and companion archive must be distinct, new files (existing data is never overwritten)')
    t0 = time.monotonic()
    rng = random.Random(a.seed)
    with gzip.open(ROOT / 'registry/us-ebook-libraries.json.gz', 'rt') as f:
        entries = {x['overdrive_key']: x for x in json.load(f)['libraries']
                   if x.get('overdrive_libby') and x.get('overdrive_key') and not x.get('overdrive_via_consortium')}
    preferred = ['anytime', 'tacoma', 'kcls', 'spl', 'everett']
    keys = [k for k in preferred if k in entries] + sorted(set(entries) - set(preferred))
    if a.libraries > len(keys):
        ap.error(f'at most {len(keys)} own-collection registry keys available')
    keys = keys[:a.libraries]
    a.out.parent.mkdir(parents=True, exist_ok=True)
    archive.parent.mkdir(parents=True, exist_ok=True)
    db = sqlite3.connect(a.out)
    db.executescript('PRAGMA journal_mode=OFF; PRAGMA synchronous=OFF; PRAGMA temp_store=MEMORY;')
    db.executescript((ROOT / 'internal/index/schema.sql').read_text())
    ar = sqlite3.connect(archive)
    ar.execute('CREATE TABLE library_info(key TEXT PRIMARY KEY, fetched TEXT NOT NULL, body BLOB) WITHOUT ROWID')
    for lid, key in enumerate(keys):
        e = entries[key]
        # The first root and next two members are deliberately artificial relationships.
        consortium = int(lid < 3 and a.libraries >= 3)
        site_id = 900000 if consortium else 900000 + lid
        body = {'name': e['name'], 'websiteId': site_id, 'isConsortium': bool(consortium),
                'accounts': [-1, lid] if consortium and lid else [-1]}
        ar.execute('INSERT INTO library_info VALUES(?,?,?)',
                   (key, STAMP, zlib.compress(json.dumps(body, sort_keys=True).encode())))
        db.execute('INSERT INTO library(id,slug,key,name,site,home,is_consortium,added_at,crawled_at,avail_at) VALUES(?,?,?,?,?,?,?,?,?,?)',
                   (lid, key, key, e['name'], key, e.get('website'), consortium, STAMP, STAMP, STAMP))
        db.execute('INSERT INTO library_directory VALUES(?,?,?,?,?,?,?)',
                   (key, e['name'], key, site_id, consortium, e.get('website'), e['name'].lower()))
    ar.commit()
    ar.close()
    db.executemany('INSERT INTO format VALUES(?,?,?)', [(0, 'ebook-epub-adobe', 'EPUB'), (1, 'ebook-kindle', 'Kindle')])
    genres = ['Fantasy', 'Science Fiction', 'History', 'Mystery', 'Biography', 'Romance', 'Science', 'Travel', 'Cooking', 'Poetry']
    db.executemany('INSERT INTO subject(id,name) VALUES(?,?)', enumerate(genres, 1))
    for t in range(1, 101):
        typ = 'bisac' if t <= 50 else 'audience' if t <= 70 else 'publisher'
        name = ('Fiction / Fantasy / Epic' if t == 1 else f'{typ.title()} topic {t}')
        db.execute('INSERT INTO tag(id,type,name,norm) VALUES(?,?,?,?)', (t, typ, name, name.lower()))
    names = list(dict.fromkeys([au for _, au in ANCHORS] + ['Brandon Sanderson']))
    names += [f'Writer{i:05d} Family{i:05d}' for i in range(max(100, a.books // 5))]
    author_ids = {name: i + 1 for i, name in enumerate(names)}
    db.executemany('INSERT INTO author(id,name,norm) VALUES(?,?,?)',
                   [(i + 1, n, n.lower()) for i, n in enumerate(names)])
    for s in range(1, max(11, a.books // 15)):
        name = 'Middle Earth' if s == 1 else f'Synthetic cycle {s}'
        db.execute('INSERT INTO series(id,norm,name) VALUES(?,?,?)', (s, name.lower(), name))
    centres = [[rng.randint(-90, 90) for _ in range(256)] for _ in range(200)]
    nlibs = [0] * (a.books + 1)
    primary = [None] * (a.books + 1)
    extras = {}
    terms = collections.Counter()
    for i in range(1, a.books + 1):
        if i <= len(ANCHORS):
            title, author = ANCHORS[i - 1]
        else:
            title = ' '.join(rng.choices(WORDS, k=3)).title() + f' Chronicle {i}'
            if i % 997 == 0:
                title = 'Shared Synthetic Title'
            if i % 10007 == 0:
                title += ' Quartz'
            rank = min(len(names) - 1, int(math.exp(rng.random() * math.log(len(names)))))
            author = 'Brandon Sanderson' if i < 80 else names[rank]
        lang = 'en' if i <= 80 or rng.random() < .8 else rng.choice(['es', 'fr', 'de', 'zh'])
        sid = 1 if i == 3 else (10 + i // 15 if i % 3 == 0 and 10 + i // 15 < max(11, a.books // 15) else None)
        pos = (i % 15) + 1 if sid else None
        ser = 'Middle Earth' if sid == 1 else f'Synthetic cycle {sid}' if sid else None
        aid = author_ids[author]
        rid = str(uuid.UUID(int=rng.getrandbits(128)))
        primary[i] = rid
        isbn = isbn13(i)
        pop = 1000000 - i if i <= 80 else rng.randrange(1, 10000)
        db.execute('''INSERT INTO book(id,title,author,series,publisher,pub_date,lang,isbn,maturity,rid,tid,color,pop,
          fmt_mask,wk,st,sa,has_desc,author_id,series_id,series_pos,pages,grade,lexile,interest)
          VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)''',
                   (i, title, author, ser, f'Publisher {i % 20}', f'{1980 + i % 46}-01-01', lang, isbn, 'general',
                    rid, str(1000000 + i), '687a91', pop, 3, f'synth:{i}', title.lower(), author.lower(), 1, aid, sid, pos,
                    100 + i % 500, 4 + i % 8, 600 + i % 700, 'UG'))
        eds = [rid]
        if i % 20 == 0:
            eds += [str(uuid.UUID(int=rng.getrandbits(128))) for _ in range(1 + (i % 40 == 0))]
        extras[i] = eds
        for j, r in enumerate(eds):
            db.execute('INSERT INTO edition VALUES(?,?,?,?)', (r, i, str(1000000 + i + j * a.books), isbn))
        db.execute('INSERT INTO isbn VALUES(?,?)', (isbn, i))
        db.execute('INSERT INTO book_author VALUES(?,?,?)', (aid, i, 'Author'))
        subjects = [1] if i <= 80 else sorted(rng.sample(range(1, 11), rng.randint(1, 3)))
        db.executemany('INSERT INTO book_subject VALUES(?,?)', [(i, s) for s in subjects])
        tags = [1, 2, 3] if i <= 80 else sorted(rng.sample(range(1, 101), rng.randint(3, 10)))
        db.executemany('INSERT INTO book_tags VALUES(?,?,0)', [(i, t) for t in tags])
        text = f'{title}. A synthetic history of discovery, imagination and distant worlds. ' + ' '.join(rng.choices(WORDS, k=35))
        db.execute('INSERT INTO book_text VALUES(?,?)', (i, zlib.compress(text.encode())))
        v = centres[0 if i <= 80 else i % 200]
        vector = bytes(max(-127, min(127, x + rng.randint(-8, 8))) % 256 for x in v)
        db.execute('INSERT INTO embed VALUES(?,?)', (i, vector))
        extra = ' '.join(genres[s - 1] for s in subjects)
        db.execute('INSERT INTO book_fts VALUES(?,?,?,?,?,?)', (i, title, '', author, ser or '', extra))
        db.execute('INSERT INTO fts_book(rowid,title,subtitle,author,series,extra) VALUES(?,?,?,?,?,?)', (i, title, '', author, ser or '', extra))
        db.execute('INSERT INTO fts_tri(rowid,name) VALUES(?,?)', (i, title.lower()))
        db.execute('INSERT INTO fts_desc(rowid,description) VALUES(?,?)', (i, text))
        terms.update(set(re.findall(r'\w+', (title + ' ' + author + ' ' + (ser or '')).lower())))
        if i % 10000 == 0:
            db.commit()
            print(f'books={i} elapsed={time.monotonic()-t0:.1f}s', flush=True)
    # Cap collection sizes by N; first library owns all books so every work is exercised.
    for lid, key in enumerate(keys):
        count = a.books if lid == 0 else min(a.books, 800000, max(20, int(rng.lognormvariate(math.log(15000), 1.4))))
        ids = range(1, a.books + 1) if count == a.books else sorted(set(range(1, 81)) | set(rng.sample(range(81, a.books + 1), min(count, a.books - 80))))
        rows = []
        for i in ids:
            nlibs[i] += 1
            owned = rng.randint(1, 15)
            av = rng.randint(1, owned) if rng.random() < .5 else 0
            for j, r in enumerate(extras[i]):
                rows.append((i, lid, r, str(1000000 + i + j * a.books), 3, int(i % 101 == 0), owned, av, rng.randint(0, 25), rng.randint(0, 60)))
            if len(rows) >= 10000:
                db.executemany('INSERT INTO avail VALUES(?,?,?,?,?,?,?,?,?,?)', rows)
                rows.clear()
        if rows:
            db.executemany('INSERT INTO avail VALUES(?,?,?,?,?,?,?,?,?,?)', rows)
        db.execute('UPDATE library SET n_titles=? WHERE id=?', (len(ids), lid))
        db.commit()
        if lid % 25 == 0:
            print(f'libraries={lid+1} elapsed={time.monotonic()-t0:.1f}s', flush=True)
    db.executemany('UPDATE book SET n_libs=? WHERE id=?', [(nlibs[i], i) for i in range(1, a.books + 1)])
    for table, target, col in [('author', 'book_author', 'author_id'), ('subject', 'book_subject', 'subject_id'), ('tag', 'book_tags', 'tag_id')]:
        db.execute(f'UPDATE {table} SET n=(SELECT count(*) FROM {target} WHERE {col}={table}.id)')
    db.executemany('UPDATE series SET n=? WHERE id=?',
                   [(n, sid) for sid, n in db.execute('SELECT series_id,count(*) FROM book WHERE series_id IS NOT NULL GROUP BY series_id').fetchall()])
    for aid, name in enumerate(names, 1):
        db.execute('INSERT INTO fts_author(rowid,name) VALUES(?,?)', (aid, name))
    for tid, (word, freq) in enumerate(sorted(terms.items()), 1):
        db.execute('INSERT INTO term VALUES(?,?,?)', (tid, word, freq))
        deletions = {word} | {word[:j] + word[j+1:] for j in range(len(word))}
        db.executemany('INSERT INTO spell VALUES(?,?)', [(d, tid) for d in sorted(deletions)])
    db.executemany('INSERT INTO meta VALUES(?,?)', [('merged_at', STAMP), ('version', f'synthetic/{a.seed}/{a.books}/{a.libraries}'), ('synthetic_seed', str(a.seed))])
    # A bilingual series exercises the website's default-language selector.
    db.execute("UPDATE book SET series='Middle Earth',series_id=1,series_pos=2,lang='fr' WHERE id=12")
    db.execute("UPDATE book_fts SET series='Middle Earth' WHERE book_id=12")
    db.execute('ANALYZE')
    db.commit()
    for table in ['book', 'edition', 'avail', 'author', 'book_author', 'book_subject', 'book_tags', 'embed', 'term', 'spell']:
        print(f'{table}: {db.execute("SELECT count(*) FROM " + table).fetchone()[0]}', flush=True)
    db.close()
    print(f'created {a.out} and {archive}; elapsed={time.monotonic()-t0:.1f}s bytes={a.out.stat().st_size}', flush=True)


if __name__ == '__main__':
    main()
