CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT);
CREATE TABLE IF NOT EXISTS library(
  id INTEGER PRIMARY KEY,           -- plain id (no limit; it used to be a bit in book.lib_mask)
  slug TEXT UNIQUE NOT NULL,        -- short id used in URLs and the visitor cookie
  key TEXT NOT NULL,                -- OverDrive/Libby library key (thunder API)
  name TEXT NOT NULL,
  site TEXT,                        -- host used for https://<site>.overdrive.com/media/<titleId>
  home TEXT,                        -- library's own website
  held INTEGER DEFAULT 0,           -- 1 = I have a card here
  is_consortium INTEGER DEFAULT 0,
  status TEXT DEFAULT 'ready',      -- ready | queued | crawling | merging | error
  n_titles INTEGER DEFAULT 0,       -- ebooks carried (works)
  added_at TEXT, crawled_at TEXT, avail_at TEXT, note TEXT);
CREATE TABLE IF NOT EXISTS book(
  id INTEGER PRIMARY KEY, title TEXT NOT NULL, subtitle TEXT, author TEXT, series TEXT, publisher TEXT,
  pub_date TEXT, lang TEXT, isbn TEXT, maturity TEXT, cov TEXT, rid TEXT, tid TEXT, color TEXT,
  pop INTEGER DEFAULT 0, n_libs INTEGER DEFAULT 0, lib_mask INTEGER DEFAULT 0, avail_mask INTEGER DEFAULT 0,  -- the masks are no longer written (0)
  fmt_mask INTEGER DEFAULT 0, wk TEXT UNIQUE, st TEXT, sa TEXT, has_desc INTEGER DEFAULT 0,
  author_id INTEGER, series_id INTEGER, series_pos REAL,
  pages INTEGER,                   -- NULL = not looked up yet, 0 = unknown (Open Library page count, see details.go)
  grade REAL, lexile INTEGER, interest TEXT);   -- reading level: grade NULL = not looked up, -1 = none (ATOS or OverDrive reading level)
CREATE INDEX IF NOT EXISTS book_st ON book(st);
CREATE INDEX IF NOT EXISTS book_sa ON book(sa);
CREATE INDEX IF NOT EXISTS book_pop ON book(pop DESC);
CREATE INDEX IF NOT EXISTS book_date ON book(pub_date);
CREATE INDEX IF NOT EXISTS book_series ON book(series) WHERE series IS NOT NULL;
CREATE TABLE IF NOT EXISTS book_text(book_id INTEGER PRIMARY KEY, description BLOB);     -- zlib-compressed plain text
CREATE TABLE IF NOT EXISTS edition(rid TEXT PRIMARY KEY, book_id INTEGER NOT NULL, tid TEXT, isbn TEXT) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS edition_book ON edition(book_id);
CREATE TABLE IF NOT EXISTS isbn(isbn TEXT NOT NULL, book_id INTEGER NOT NULL, PRIMARY KEY(isbn, book_id)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS avail(
  book_id INTEGER NOT NULL, lib_id INTEGER NOT NULL, rid TEXT NOT NULL, tid TEXT,
  fmts INTEGER DEFAULT 0,           -- format bit mask (table format)
  atype INTEGER DEFAULT 0,          -- 0 metered, 1 always available (simultaneous use)
  owned INTEGER, avail INTEGER, holds INTEGER,
  wait INTEGER,                     -- OverDrive's estimated wait in days (NULL when it gives none)
  PRIMARY KEY(book_id, lib_id, rid)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS avail_lib ON avail(lib_id, book_id);
CREATE TABLE IF NOT EXISTS format(id INTEGER PRIMARY KEY, code TEXT UNIQUE, name TEXT);
CREATE TABLE IF NOT EXISTS author(id INTEGER PRIMARY KEY, name TEXT, norm TEXT UNIQUE, n INTEGER DEFAULT 0);
CREATE TABLE IF NOT EXISTS book_author(author_id INTEGER NOT NULL, book_id INTEGER NOT NULL, role TEXT,
  PRIMARY KEY(author_id, book_id)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS book_author_b ON book_author(book_id);
-- genres = OverDrive's broad subjects (Fantasy, Thriller, ...)
CREATE TABLE IF NOT EXISTS subject(id INTEGER PRIMARY KEY, name TEXT, n INTEGER DEFAULT 0);
CREATE TABLE IF NOT EXISTS book_subject(book_id INTEGER NOT NULL, subject_id INTEGER NOT NULL,
  PRIMARY KEY(book_id, subject_id)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS book_subject_s ON book_subject(subject_id, book_id);
-- tags = finer labels from source metadata. type: bisac | audience | series | language | publisher
-- (more types, e.g. 'keyword' or 'user', can be added later; `source` records where a link came from)
CREATE TABLE IF NOT EXISTS tag(id INTEGER PRIMARY KEY, type TEXT NOT NULL, name TEXT NOT NULL, norm TEXT NOT NULL,
  code TEXT, n INTEGER DEFAULT 0, UNIQUE(type, norm));
CREATE TABLE IF NOT EXISTS book_tags(book_id INTEGER NOT NULL, tag_id INTEGER NOT NULL,
  source INTEGER NOT NULL DEFAULT 0,    -- 0 = overdrive metadata; reserve 1+ for derived/user tags. tag type lives in tag.type
  PRIMARY KEY(tag_id, book_id, source)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS book_tags_b ON book_tags(book_id);
CREATE TABLE IF NOT EXISTS series(id INTEGER PRIMARY KEY, norm TEXT UNIQUE, name TEXT NOT NULL, n INTEGER DEFAULT 0);  -- built by derive.go
CREATE TABLE IF NOT EXISTS cover(book_id INTEGER PRIMARY KEY, src TEXT NOT NULL, url TEXT, checked INTEGER NOT NULL,
  retry_after INTEGER, bytes INTEGER);   -- resolved cover source per book (server/covers.js fills it lazily)
CREATE TABLE IF NOT EXISTS term(id INTEGER PRIMARY KEY, term TEXT UNIQUE, df INTEGER DEFAULT 0);
CREATE TABLE IF NOT EXISTS spell(del TEXT NOT NULL, term_id INTEGER NOT NULL, PRIMARY KEY(del, term_id)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS library_directory(key TEXT PRIMARY KEY, name TEXT, fulfillment TEXT, website_id INTEGER,
  consortium INTEGER, home TEXT, norm TEXT);
CREATE VIRTUAL TABLE IF NOT EXISTS fts_book USING fts5(title, subtitle, author, series, extra,
  content='', contentless_delete=1, tokenize='unicode61 remove_diacritics 2', prefix='2');
CREATE VIRTUAL TABLE IF NOT EXISTS fts_tri USING fts5(name, content='', contentless_delete=1,
  tokenize='trigram remove_diacritics 1');
CREATE VIRTUAL TABLE IF NOT EXISTS fts_author USING fts5(name, content='', contentless_delete=1,
  tokenize='unicode61 remove_diacritics 2', prefix='2 3');
CREATE VIRTUAL TABLE IF NOT EXISTS fts_tri_v USING fts5vocab(fts_tri, 'row');
CREATE VIRTUAL TABLE IF NOT EXISTS fts_desc USING fts5(description, content='', contentless_delete=1,
  tokenize='porter unicode61 remove_diacritics 2', detail=none);
CREATE TABLE IF NOT EXISTS embed(book_id INTEGER PRIMARY KEY, v BLOB);  -- similar-books vectors (similar.go)
-- the text each work was indexed under in fts_book (contentless, so it can't be read back): the v2 export copies it
CREATE TABLE IF NOT EXISTS book_fts(book_id INTEGER PRIMARY KEY, title TEXT, subtitle TEXT, author TEXT, series TEXT, extra TEXT);
