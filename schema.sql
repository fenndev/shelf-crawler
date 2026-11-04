-- Shelf search index, schema v2.2: the contract between shelf-crawler (sole writer) and the Shelf web app (read-only reader).
-- Rules, guarantees and query patterns are in docs/contract.md; this file is the authoritative table layout.
-- Any change here is a contract change: additive changes bump the minor version, anything else bumps the major (see contract.md §2).
--
-- Conventions: ids are INTEGER; timestamps are ISO-8601 UTC text ("2026-11-04T03:30:00Z"); booleans are 0/1;
-- NULL means "not known / not looked up", never "zero". Every table below is fully rebuildable from archive.db with no network.

-- ------------------------------------------------------------------ meta
-- Required keys: schema_version, built_at, version. See contract.md §3 for every key.
CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT NOT NULL) WITHOUT ROWID;
INSERT OR IGNORE INTO meta(k, v) VALUES('schema_version', '2.2');

-- ------------------------------------------------------------------ libraries
-- Every library a visitor can pick, crawled or not (the Libby directory is folded in; there is no library_directory table).
-- A consortium is a row of kind 'consortium'; its members point at it with parent_id. A member's own holding rows are only
-- its Advantage titles; it can also borrow everything its parent (and the parent's parent ...) holds.
CREATE TABLE IF NOT EXISTS library(
  id INTEGER PRIMARY KEY,           -- stable only within one index file: never store it outside the index (use slug)
  slug TEXT NOT NULL UNIQUE,        -- stable forever: URLs, the visitor cookie, crawler API ?lib=
  source TEXT NOT NULL DEFAULT 'overdrive',
  key TEXT NOT NULL,                -- the source's own id (OverDrive/Libby library key)
  name TEXT NOT NULL,
  norm TEXT NOT NULL,               -- folded, punctuation-free name for "find your library"
  kind TEXT NOT NULL DEFAULT 'unknown',  -- public | consortium | school | academic | special | unknown
  parent_id INTEGER REFERENCES library(id),  -- consortium this library belongs to (NULL: none)
  state TEXT,                       -- two-letter postal code, NULL when unknown
  country TEXT NOT NULL DEFAULT 'US',
  city TEXT, zip TEXT,              -- 2.1: from the national registry (NULL when unknown)
  lat REAL, lon REAL,               -- 2.1: coordinates, for "libraries near me" (NULL when unknown)
  site TEXT,                        -- host for https://<site>.overdrive.com/media/<tid>
  home TEXT,                        -- the library's own website
  indexed INTEGER NOT NULL DEFAULT 0,    -- 1 = its own collection is crawled and its holdings are in this file
  n_works INTEGER NOT NULL DEFAULT 0,    -- works with a holding row for this library (excludes inherited ones)
  crawled_at TEXT,                  -- last good catalogue crawl (full or incremental)
  avail_at TEXT,                    -- last bulk availability pass
  UNIQUE(source, key));
CREATE INDEX IF NOT EXISTS library_parent ON library(parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS library_state ON library(state, kind);
CREATE INDEX IF NOT EXISTS library_zip ON library(zip) WHERE zip IS NOT NULL;

-- ------------------------------------------------------------------ works and editions
-- A work is one search result card: all editions that are "the same book in the same language" (same normalised title,
-- series position, volume and subtitle; author spelling variants agreeing). The web app never re-checks this.
CREATE TABLE IF NOT EXISTS work(
  id INTEGER PRIMARY KEY,           -- stable: see contract.md §4 (never reused; merges leave a work_alias row)
  edition_id INTEGER NOT NULL,      -- representative edition (display fields below come from it)
  title TEXT NOT NULL, subtitle TEXT,
  author TEXT,                      -- display string, lead author first
  author_id INTEGER,                -- lead author (author.id)
  series TEXT, series_id INTEGER, series_pos REAL,
  publisher TEXT, pub_date TEXT, lang TEXT, isbn TEXT, maturity TEXT,
  color TEXT,                       -- placeholder colour, 6 hex digits, no '#'
  has_cover INTEGER,                -- NULL not checked yet, 0 none anywhere (render the generated cover), 1 crawler serves it
  has_desc INTEGER NOT NULL DEFAULT 0,
  pop INTEGER NOT NULL DEFAULT 0,   -- popularity score (higher = more borrowed / held)
  n_libs INTEGER NOT NULL DEFAULT 0,      -- collections with a holding row
  n_editions INTEGER NOT NULL DEFAULT 1,
  fmt_mask INTEGER NOT NULL DEFAULT 0,    -- union of format bits (format.id) over all editions
  family_id INTEGER NOT NULL,       -- the same title by the same author in other languages shares this id (= the family's
                                    -- representative work: English if any, else the most held); equals id when alone
  twin_of INTEGER,                  -- series pages hide this work in favour of twin_of (omnibus / near-identical twin)
  bundle INTEGER NOT NULL DEFAULT 0,      -- box set, omnibus or bilingual double title
  st TEXT, sa TEXT,                 -- sort keys: title, author (internal/text)
  pages INTEGER,                    -- NULL not looked up, 0 unknown
  grade REAL,                       -- reading grade: NULL not looked up, -1 none
  lexile INTEGER, interest TEXT,
  ol_key TEXT,                      -- 2.2: Open Library work key ("/works/OL45883W"), NULL when Open Library has no match
  rating REAL,                      -- 2.2: Open Library average rating (1-5), NULL when it has none
  rating_n INTEGER,                 -- 2.2: number of Open Library ratings behind it
  want_to_read INTEGER);            -- 2.2: Open Library "want to read" count
CREATE INDEX IF NOT EXISTS work_pop ON work(pop DESC);
CREATE INDEX IF NOT EXISTS work_date ON work(pub_date);
CREATE INDEX IF NOT EXISTS work_st ON work(st);
CREATE INDEX IF NOT EXISTS work_sa ON work(sa);
CREATE INDEX IF NOT EXISTS work_author_id ON work(author_id) WHERE author_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS work_series_id ON work(series_id, series_pos) WHERE series_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS work_family ON work(family_id);

-- Retired work ids: a merge (work_id = the survivor) or a work no library holds any more (work_id NULL).
-- The web app answers /book/<old_id> with a redirect to work_id, or "no longer in any library" when NULL.
CREATE TABLE IF NOT EXISTS work_alias(old_id INTEGER PRIMARY KEY, work_id INTEGER, at TEXT NOT NULL);

-- One row per source title (an OverDrive reserve id). Several editions can belong to one work.
CREATE TABLE IF NOT EXISTS edition(
  id INTEGER PRIMARY KEY,
  work_id INTEGER NOT NULL,
  source TEXT NOT NULL DEFAULT 'overdrive',
  rid TEXT NOT NULL,                -- OverDrive reserve id
  tid TEXT,                         -- OverDrive title id (Libby and overdrive.com links)
  isbn TEXT, lang TEXT, title TEXT, subtitle TEXT, publisher TEXT, pub_date TEXT,
  fmt_mask INTEGER NOT NULL DEFAULT 0,
  UNIQUE(source, rid));
CREATE INDEX IF NOT EXISTS edition_work ON edition(work_id);
CREATE TABLE IF NOT EXISTS isbn(isbn TEXT NOT NULL, work_id INTEGER NOT NULL, PRIMARY KEY(isbn, work_id)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS work_text(work_id INTEGER PRIMARY KEY, description BLOB);   -- zlib-compressed plain text

-- ------------------------------------------------------------------ holdings (replaces book.lib_mask / avail_mask / avail)
-- One row per (work, collection that owns it). When a library owns several editions of a work, the row describes the most
-- borrowable one (always available, else copies free now, else most copies owned) and `editions` counts them.
-- Consortium members are NOT expanded: a member's rows are its Advantage titles only (see contract.md §5).
CREATE TABLE IF NOT EXISTS holding(
  work_id INTEGER NOT NULL,
  lib_id INTEGER NOT NULL,
  edition_id INTEGER NOT NULL,      -- best edition here (edition.tid gives the Libby link)
  editions INTEGER NOT NULL DEFAULT 1,
  fmts INTEGER NOT NULL DEFAULT 0,  -- format bits offered here
  owned INTEGER,                    -- copies owned        (NULL: availability never observed)
  avail INTEGER,                    -- copies free now
  holds INTEGER,                    -- holds queue length
  wait INTEGER,                     -- OverDrive's estimated wait in days (NULL when it gives none)
  always INTEGER NOT NULL DEFAULT 0,      -- 1 = always available (simultaneous use)
  avail_at TEXT,                    -- when owned/avail/holds/wait were observed
  PRIMARY KEY(work_id, lib_id)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS holding_lib ON holding(lib_id, work_id);
CREATE INDEX IF NOT EXISTS holding_now ON holding(lib_id, work_id) WHERE always = 1 OR avail > 0;

-- ------------------------------------------------------------------ similar books (precomputed; replaces table embed)
-- Final, deduplicated neighbour list per work, best first: same language, no other editions / languages of the work itself,
-- at most 3 per author or series. Unfiltered by library: the reader keeps the neighbours the visitor's libraries hold.
-- meta.similar_k = the list length the builder aimed for (a work may have fewer).
CREATE TABLE IF NOT EXISTS similar(
  work_id INTEGER NOT NULL,
  rank INTEGER NOT NULL,            -- 1 = most similar
  neighbour_id INTEGER NOT NULL,
  why TEXT,                         -- short reason for people: "Same series · Fantasy", "Similar description"
  PRIMARY KEY(work_id, rank)) WITHOUT ROWID;

-- ------------------------------------------------------------------ people, series, genres, tags, formats
CREATE TABLE IF NOT EXISTS author(id INTEGER PRIMARY KEY, name TEXT NOT NULL, norm TEXT UNIQUE, n INTEGER NOT NULL DEFAULT 0);
-- other spellings of the same person ("Mary W. Shelley" / "Mary Shelly"), already merged into one author row
CREATE TABLE IF NOT EXISTS author_name(author_id INTEGER NOT NULL, name TEXT NOT NULL, PRIMARY KEY(author_id, name)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS work_author(author_id INTEGER NOT NULL, work_id INTEGER NOT NULL, role TEXT,
  PRIMARY KEY(author_id, work_id)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS work_author_w ON work_author(work_id);
CREATE TABLE IF NOT EXISTS series(id INTEGER PRIMARY KEY, norm TEXT UNIQUE, name TEXT NOT NULL, n INTEGER NOT NULL DEFAULT 0);
-- genres = the source's broad subjects (Fantasy, Thriller, ...)
CREATE TABLE IF NOT EXISTS subject(id INTEGER PRIMARY KEY, name TEXT NOT NULL, n INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS work_subject(work_id INTEGER NOT NULL, subject_id INTEGER NOT NULL,
  PRIMARY KEY(work_id, subject_id)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS work_subject_s ON work_subject(subject_id, work_id);
-- tags = finer labels. type: bisac | audience | series | language | publisher (more may be added: readers ignore unknown types)
CREATE TABLE IF NOT EXISTS tag(id INTEGER PRIMARY KEY, type TEXT NOT NULL, name TEXT NOT NULL, norm TEXT NOT NULL,
  code TEXT, n INTEGER NOT NULL DEFAULT 0, UNIQUE(type, norm));
CREATE TABLE IF NOT EXISTS work_tag(work_id INTEGER NOT NULL, tag_id INTEGER NOT NULL,
  source INTEGER NOT NULL DEFAULT 0,      -- 0 = source metadata; 1+ reserved for derived tags
  PRIMARY KEY(tag_id, work_id, source)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS work_tag_w ON work_tag(work_id);
CREATE TABLE IF NOT EXISTS format(id INTEGER PRIMARY KEY, code TEXT UNIQUE NOT NULL, name TEXT NOT NULL);  -- id = bit in fmt masks (0..62)

-- ------------------------------------------------------------------ text search
-- fts_book / fts_tri / fts_desc rowid = work.id; fts_author rowid = author.id (one row holding every spelling).
CREATE VIRTUAL TABLE IF NOT EXISTS fts_book USING fts5(title, subtitle, author, series, extra,
  content='', contentless_delete=1, tokenize='unicode61 remove_diacritics 2', prefix='2');
CREATE VIRTUAL TABLE IF NOT EXISTS fts_tri USING fts5(name, content='', contentless_delete=1,
  tokenize='trigram remove_diacritics 1');
CREATE VIRTUAL TABLE IF NOT EXISTS fts_tri_v USING fts5vocab(fts_tri, 'row');
CREATE VIRTUAL TABLE IF NOT EXISTS fts_author USING fts5(name, content='', contentless_delete=1,
  tokenize='unicode61 remove_diacritics 2', prefix='2 3');
CREATE VIRTUAL TABLE IF NOT EXISTS fts_desc USING fts5(description, content='', contentless_delete=1,
  tokenize='porter unicode61 remove_diacritics 2', detail=none);
-- spelling: vocabulary of title/author/series words and a deletes-1 index over it (SymSpell style)
CREATE TABLE IF NOT EXISTS term(id INTEGER PRIMARY KEY, term TEXT UNIQUE NOT NULL, df INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS spell(del TEXT NOT NULL, term_id INTEGER NOT NULL, PRIMARY KEY(del, term_id)) WITHOUT ROWID;
