// Package export builds the v2 index (schema.sql, docs/contract.md) from the crawler's working index and the archive.
//
// The working index (books.db, v1 schema) is where crawls merge records incrementally: editions are matched by reserve id,
// ISBN-13 and language|title|author. Export finishes the job the web app used to do at query time: it groups those books into
// works with the web app's same-work rules (internal/match), gives each work a stable public id (ids.go), turns availability
// rows into holdings, models consortia, folds the library directory in, and precomputes similar books. No network.
package export

import (
	"bytes"
	"compress/zlib"
	"database/sql"
	"io"
	"sort"
)

type book struct {
	id                                       int
	title, subtitle, author, series          string
	publisher, pubDate, lang, isbn, maturity string
	color, st, sa, interest                  sql.NullString
	authorID, seriesID                       sql.NullInt64
	seriesPos                                *float64
	pop, nLibs, hasDesc                      int
	pages, lexile                            sql.NullInt64
	grade                                    sql.NullFloat64
	nullSub, nullAuthor, nullSeries, nullPub bool
	nullDate, nullLang, nullISBN, nullMature bool
	rids                                     []string // editions, representative first
}

type edition struct {
	rid, tid, isbn string
	book           int // v1 book id
	fmts           int64
	nLibs          int
}

type availRow struct {
	book, lib                 int
	rid                       string
	fmts                      int64
	always                    int
	owned, avail, holds, wait sql.NullInt64
}

type v1lib struct {
	id                          int
	slug, key, name, site, home string
	crawledAt, availAt          sql.NullString
	consortium                  bool
}

type dirEntry struct {
	key, name, home, norm string
	websiteID             sql.NullString
	consortium            bool
}

type link struct {
	a, b int
	role sql.NullString
}

type ftsText struct{ title, subtitle, author, series, extra string }

// src is everything export reads from the working index.
type src struct {
	books    []*book
	byID     map[int]*book
	editions map[string]*edition
	avail    []availRow
	libs     []v1lib
	dir      []dirEntry
	meta     map[string]string

	authors     map[int][2]string // id -> name, norm
	authorN     map[int]int
	bookAuthor  []link // author_id, book_id, role
	subjects    map[int]string
	bookSubject [][2]int // book, subject
	tags        map[int][4]sql.NullString
	tagIDs      []int
	bookTag     [][3]int // book, tag, source
	series      map[int][2]string
	seriesIDs   []int
	formats     [][3]string
	fts         map[int]ftsText
	text        map[int][]byte
	embed       map[int][]int8
	isbns       [][2]any // isbn, book
	terms       [][3]any
	baIdx       map[int][]link
	bsIdx       map[int][]int
	btIdx       map[int][][2]int
	spell       [][2]any
}

func hasTable(db *sql.DB, name string) bool {
	var n int
	db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name=?", name).Scan(&n)
	return n > 0
}

func str(n sql.NullString) string { return n.String }

func load(db *sql.DB) (*src, error) {
	s := &src{byID: map[int]*book{}, editions: map[string]*edition{}, meta: map[string]string{}, authors: map[int][2]string{},
		authorN: map[int]int{}, subjects: map[int]string{}, tags: map[int][4]sql.NullString{}, series: map[int][2]string{},
		fts: map[int]ftsText{}, text: map[int][]byte{}, embed: map[int][]int8{}}
	rows, err := db.Query(`SELECT id, title, subtitle, author, series, publisher, pub_date, lang, isbn, maturity, color, st, sa, interest,
		author_id, series_id, series_pos, coalesce(pop,0), coalesce(n_libs,0), coalesce(has_desc,0), pages, lexile, grade FROM book ORDER BY id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		b := &book{}
		var sub, au, ser, pub, date, lang, isbn, mat sql.NullString
		var pos sql.NullFloat64
		if err := rows.Scan(&b.id, &b.title, &sub, &au, &ser, &pub, &date, &lang, &isbn, &mat, &b.color, &b.st, &b.sa, &b.interest,
			&b.authorID, &b.seriesID, &pos, &b.pop, &b.nLibs, &b.hasDesc, &b.pages, &b.lexile, &b.grade); err != nil {
			rows.Close()
			return nil, err
		}
		b.subtitle, b.nullSub = sub.String, !sub.Valid
		b.author, b.nullAuthor = au.String, !au.Valid
		b.series, b.nullSeries = ser.String, !ser.Valid
		b.publisher, b.nullPub = pub.String, !pub.Valid
		b.pubDate, b.nullDate = date.String, !date.Valid
		b.lang, b.nullLang = lang.String, !lang.Valid
		b.isbn, b.nullISBN = isbn.String, !isbn.Valid
		b.maturity, b.nullMature = mat.String, !mat.Valid
		if pos.Valid {
			p := pos.Float64
			b.seriesPos = &p
		}
		s.books = append(s.books, b)
		s.byID[b.id] = b
	}
	rows.Close()

	if rows, err = db.Query("SELECT rid, book_id, coalesce(tid,''), coalesce(isbn,'') FROM edition ORDER BY book_id, rid"); err != nil {
		return nil, err
	}
	for rows.Next() {
		e := &edition{}
		rows.Scan(&e.rid, &e.book, &e.tid, &e.isbn)
		s.editions[e.rid] = e
	}
	rows.Close()

	if rows, err = db.Query("SELECT book_id, lib_id, rid, coalesce(fmts,0), coalesce(atype,0), owned, avail, holds, wait FROM avail ORDER BY book_id, lib_id, rid"); err != nil {
		return nil, err
	}
	libsOf := map[string]map[int]bool{}
	for rows.Next() {
		var a availRow
		rows.Scan(&a.book, &a.lib, &a.rid, &a.fmts, &a.always, &a.owned, &a.avail, &a.holds, &a.wait)
		s.avail = append(s.avail, a)
		if libsOf[a.rid] == nil {
			libsOf[a.rid] = map[int]bool{}
		}
		libsOf[a.rid][a.lib] = true
		if e := s.editions[a.rid]; e != nil {
			e.fmts |= a.fmts
		} else {
			s.editions[a.rid] = &edition{rid: a.rid, book: a.book, fmts: a.fmts}
		}
	}
	rows.Close()
	// each book's editions, representative first: carried by most libraries, then with an ISBN, then reserve id order
	byBook := map[int][]*edition{}
	for _, e := range s.editions {
		e.nLibs = len(libsOf[e.rid])
		byBook[e.book] = append(byBook[e.book], e)
	}
	for bid, es := range byBook {
		sort.Slice(es, func(i, j int) bool {
			a, b := es[i], es[j]
			if a.nLibs != b.nLibs {
				return a.nLibs > b.nLibs
			}
			if (a.isbn != "") != (b.isbn != "") {
				return a.isbn != ""
			}
			return a.rid < b.rid
		})
		if b := s.byID[bid]; b != nil {
			for _, e := range es {
				b.rids = append(b.rids, e.rid)
			}
		}
	}

	if rows, err = db.Query(`SELECT id, slug, key, name, coalesce(site,''), coalesce(home,''), coalesce(is_consortium,0), crawled_at, avail_at
		FROM library ORDER BY id`); err != nil {
		return nil, err
	}
	for rows.Next() {
		var l v1lib
		var c int
		rows.Scan(&l.id, &l.slug, &l.key, &l.name, &l.site, &l.home, &c, &l.crawledAt, &l.availAt)
		l.consortium = c != 0
		s.libs = append(s.libs, l)
	}
	rows.Close()

	if rows, err = db.Query("SELECT key, coalesce(name,''), coalesce(home,''), coalesce(norm,''), CAST(website_id AS TEXT), coalesce(consortium,0) FROM library_directory ORDER BY key"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var d dirEntry
		var c int
		rows.Scan(&d.key, &d.name, &d.home, &d.norm, &d.websiteID, &c)
		d.consortium = c != 0
		s.dir = append(s.dir, d)
	}
	rows.Close()

	if rows, err = db.Query("SELECT k, coalesce(v,'') FROM meta"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var k, v string
		rows.Scan(&k, &v)
		s.meta[k] = v
	}
	rows.Close()

	if rows, err = db.Query("SELECT id, coalesce(name,''), coalesce(norm,''), coalesce(n,0) FROM author"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, n int
		var name, norm string
		rows.Scan(&id, &name, &norm, &n)
		s.authors[id] = [2]string{name, norm}
		s.authorN[id] = n
	}
	rows.Close()
	if rows, err = db.Query("SELECT author_id, book_id, role FROM book_author ORDER BY book_id, author_id"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var l link
		rows.Scan(&l.a, &l.b, &l.role)
		s.bookAuthor = append(s.bookAuthor, l)
	}
	rows.Close()

	if rows, err = db.Query("SELECT id, coalesce(name,'') FROM subject"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int
		var n string
		rows.Scan(&id, &n)
		s.subjects[id] = n
	}
	rows.Close()
	if rows, err = db.Query("SELECT book_id, subject_id FROM book_subject ORDER BY book_id, subject_id"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var x [2]int
		rows.Scan(&x[0], &x[1])
		s.bookSubject = append(s.bookSubject, x)
	}
	rows.Close()

	if rows, err = db.Query("SELECT id, type, name, norm, code FROM tag ORDER BY id"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int
		var t [4]sql.NullString
		rows.Scan(&id, &t[0], &t[1], &t[2], &t[3])
		s.tags[id] = t
		s.tagIDs = append(s.tagIDs, id)
	}
	rows.Close()
	if rows, err = db.Query("SELECT book_id, tag_id, source FROM book_tags ORDER BY book_id, tag_id"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var x [3]int
		rows.Scan(&x[0], &x[1], &x[2])
		s.bookTag = append(s.bookTag, x)
	}
	rows.Close()

	if rows, err = db.Query("SELECT id, coalesce(norm,''), name FROM series ORDER BY id"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int
		var x [2]string
		rows.Scan(&id, &x[0], &x[1])
		s.series[id] = x
		s.seriesIDs = append(s.seriesIDs, id)
	}
	rows.Close()

	if rows, err = db.Query("SELECT id, coalesce(code,''), coalesce(name,'') FROM format ORDER BY id"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var x [3]string
		rows.Scan(&x[0], &x[1], &x[2])
		s.formats = append(s.formats, x)
	}
	rows.Close()

	if hasTable(db, "book_fts") {
		if rows, err = db.Query("SELECT book_id, coalesce(title,''), coalesce(subtitle,''), coalesce(author,''), coalesce(series,''), coalesce(extra,'') FROM book_fts"); err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int
			var f ftsText
			rows.Scan(&id, &f.title, &f.subtitle, &f.author, &f.series, &f.extra)
			s.fts[id] = f
		}
		rows.Close()
	}

	if rows, err = db.Query("SELECT book_id, description FROM book_text"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int
		var b []byte
		rows.Scan(&id, &b)
		s.text[id] = b
	}
	rows.Close()

	if rows, err = db.Query("SELECT book_id, v FROM embed"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int
		var b []byte
		rows.Scan(&id, &b)
		v := make([]int8, len(b))
		for i, x := range b {
			v[i] = int8(x)
		}
		s.embed[id] = v
	}
	rows.Close()

	if rows, err = db.Query("SELECT isbn, book_id FROM isbn ORDER BY book_id, isbn"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var i string
		var b int64
		rows.Scan(&i, &b)
		s.isbns = append(s.isbns, [2]any{i, b})
	}
	rows.Close()

	if rows, err = db.Query("SELECT id, term, df FROM term ORDER BY id"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, df int64
		var t string
		rows.Scan(&id, &t, &df)
		s.terms = append(s.terms, [3]any{id, t, df})
	}
	rows.Close()
	if rows, err = db.Query("SELECT del, term_id FROM spell"); err != nil {
		return nil, err
	}
	for rows.Next() {
		var d string
		var id int64
		rows.Scan(&d, &id)
		s.spell = append(s.spell, [2]any{d, id})
	}
	rows.Close()
	return s, nil
}

func inflate(b []byte) string {
	r, err := zlib.NewReader(bytes.NewReader(b))
	if err != nil {
		return ""
	}
	out, err := io.ReadAll(r)
	if err != nil {
		return ""
	}
	return string(out)
}
