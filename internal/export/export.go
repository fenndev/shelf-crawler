package export

import (
	"database/sql"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	shelfcrawler "github.com/fenndev/shelf-crawler"
	"github.com/fenndev/shelf-crawler/internal/archive"
	"github.com/fenndev/shelf-crawler/internal/match"
	"github.com/fenndev/shelf-crawler/internal/registry"
	"github.com/fenndev/shelf-crawler/internal/text"
)

// Options for Build.
type Options struct {
	CoverDir string           // optional on-disk API cover cache; read only during full export
	Src      *sql.DB          // the crawler's working index (v1 schema)
	Archive  *archive.Archive // id state and library records (read and written: new ids are recorded)
	Out      string           // published path: a symlink to the newest generation, e.g. data/index/books.db
	States   map[string]string
	Kinds    map[string]string
	SimilarK int
	// SimilarFullDays: recompute every similar list at least this often (default 7; negative = every build)
	SimilarFullDays int
	Generator       string
	Log             *log.Logger
}

// Stats summarises a build.
type Stats struct {
	Books, Works, Editions, Holdings, Libraries, Indexed, Aliases, Similar int
	SimilarKept                                                            int // works whose list was copied from the previous build
	File                                                                   string
}

// Build writes a complete v2 index next to Out and publishes it (contract section 8).
func Build(o Options) (st Stats, err error) {
	t0 := time.Now()
	if o.SimilarK <= 0 {
		o.SimilarK = 60
	}
	logf := o.Log.Printf
	s, err := load(o.Src)
	if err != nil {
		return st, fmt.Errorf("read working index: %w", err)
	}
	if len(s.books) == 0 {
		return st, fmt.Errorf("the working index has no books yet")
	}
	info, err := o.Archive.LibraryInfo()
	if err != nil {
		return st, err
	}
	branches, err := o.Archive.Branches()
	if err != nil {
		return st, err
	}
	var reg []registry.Entry
	if b := o.Archive.Registry(); b != nil {
		if reg, err = registry.Parse(b); err != nil {
			return st, fmt.Errorf("registry: %w", err)
		}
	}
	savedSlugs, err := o.Archive.LibrarySlugs()
	if err != nil {
		return st, err
	}
	libs, byV1 := libraries(s, info, branches, reg, o.States, o.Kinds, savedSlugs)
	newSlugs := map[string]string{}
	for _, x := range libs {
		if _, ok := savedSlugs[slugKey(x)]; !ok {
			newSlugs[slugKey(x)] = x.slug
		}
	}
	if err := o.Archive.PutLibrarySlugs(newSlugs); err != nil {
		return st, err
	}

	// works
	works := clusterWorks(s.books)
	workOf := map[int]*work{}
	for _, w := range works {
		for _, b := range w.books {
			workOf[b.id] = w
		}
	}
	logf("export: %d books -> %d works", len(s.books), len(works))

	// holdings (consortium members lose the rows their parent already holds: those are the shared collection). Streamed one
	// library at a time from the working index (its avail_lib index), here to count and again when writing: a national
	// working index has tens of millions of rows, which do not fit in memory several times over.
	isParent := map[int]bool{}
	for _, l := range libs {
		if l.parent != 0 {
			isParent[l.parent] = true
		}
	}
	parentRids, err := loadParentRids(o.Src, byV1, isParent)
	if err != nil {
		return st, err
	}
	libHasRows := map[int]bool{}
	nLibsOf := map[*work]int{}
	fmtOfWork := map[*work]int64{}
	dropped, err := streamHoldings(o.Src, byV1, workOf, parentRids, func(lib int, wk *work, h *hold) {
		libHasRows[lib] = true
		nLibsOf[wk]++
		fmtOfWork[wk] |= h.fmts
	})
	if err != nil {
		return st, err
	}
	if dropped > 0 {
		logf("export: %d consortium-member rows dropped (held by the consortium itself)", dropped)
	}
	var live []*work
	for _, w := range works {
		w.nLibs = nLibsOf[w]
		for _, b := range w.books {
			w.pop = max(w.pop, b.pop)
		}
		w.bundle = match.IsCombo(w.rep().title)
		if w.nLibs > 0 {
			live = append(live, w)
		}
	}
	works = live

	// ids
	ids, err := o.Archive.WorkIDs()
	if err != nil {
		return st, err
	}
	seeded := map[int]string{}
	if len(ids.Anchor) == 0 && len(ids.RidID) == 0 {
		v1 := map[int][]string{}
		for _, b := range s.books {
			v1[b.id] = b.rids
		}
		ids.Anchor, ids.RidID = SeedFromV1(v1)
		seeded = ids.Anchor
		logf("export: first v2 build: work ids seeded from %d v1 book ids", len(seeded))
	}
	clusters := make([]Cluster, len(works))
	for i, w := range works {
		for _, b := range w.books {
			clusters[i].Rids = append(clusters[i].Rids, b.rids...)
		}
		if len(w.rep().rids) > 0 {
			clusters[i].Anchor = w.rep().rids[0]
		}
	}
	res := AssignIDs(clusters, ids.Anchor, ids.RidID)
	for i, w := range works {
		w.id = res.IDs[i]
	}
	persist := map[int]string{}
	for k, v := range seeded {
		persist[k] = v
	}
	for k, v := range res.NewAnchors {
		persist[k] = v
	}
	if err := o.Archive.PutWorkIDs(persist, res.RidID); err != nil {
		return st, err
	}
	families(works)
	twins(works)

	// authors: spellings of one person that ended up credited on the same work merge into one author
	canon := mergeAuthors(s, workOf)

	ratingOf := ratingsFor(o.Archive, s)

	// ------------------------------------------------------------------ write
	dir := filepath.Dir(o.Out)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return st, err
	}
	stamp := time.Now().UTC().Format("20060102T150405.000000Z")
	builtAt := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	file := filepath.Join(dir, "books-"+stamp+".db")
	if _, err := os.Stat(file); err == nil {
		return st, fmt.Errorf("export: %s already exists (another export at the same moment?)", file)
	}
	for _, x := range []string{"-wal", "-shm", "-journal"} {
		os.Remove(file + x)
	}
	db, err := sql.Open("sqlite", "file:"+file+"?_pragma=journal_mode(OFF)&_pragma=synchronous(OFF)")
	if err != nil {
		return st, err
	}
	db.SetMaxOpenConns(1)
	ok := false
	defer func() {
		db.Close()
		if !ok {
			os.Remove(file)
		}
	}()
	if _, err := db.Exec(shelfcrawler.SchemaV2); err != nil {
		return st, fmt.Errorf("schema: %w", err)
	}
	tx, err := db.Begin()
	if err != nil {
		return st, err
	}
	w := &writer{tx: tx, stmts: map[string]*sql.Stmt{}}
	defer w.close()

	for _, l := range libs {
		l.indexed = l.v1 >= 0 && (l.crawledAt.Valid || libHasRows[l.id])
		w.exec(`INSERT INTO library(id,slug,source,key,name,norm,kind,parent_id,state,country,city,zip,lat,lon,site,home,indexed,n_works,crawled_at,avail_at)
			VALUES(?,?,'overdrive',?,?,?,?,?,?,'US',?,?,?,?,?,?,?,0,?,?)`, l.id, l.slug, l.key, l.name, l.norm, l.kind, nzInt(l.parent), nz(l.state),
			nz(l.city), nz(l.zip), l.lat, l.lon, nz(l.site), nz(l.home), b2i(l.indexed), l.crawledAt, l.availAt)
	}
	// editions
	edID := map[string]int{}
	nEd := 0
	for _, wk := range works {
		for _, b := range wk.books {
			for _, rid := range b.rids {
				e := s.editions[rid]
				nEd++
				edID[rid] = nEd
				w.exec(`INSERT INTO edition(id,work_id,source,rid,tid,isbn,lang,title,subtitle,publisher,pub_date,fmt_mask) VALUES(?,?,'overdrive',?,?,?,?,?,?,?,?,?)`,
					nEd, wk.id, rid, nz(e.tid), nz(e.isbn), nzs(b.lang, b.nullLang), b.title, nzs(b.subtitle, b.nullSub), nzs(b.publisher, b.nullPub),
					nzs(b.pubDate, b.nullDate), e.fmts)
			}
		}
	}
	// works
	coverStatus := cachedCoverStatus(o.CoverDir, time.Now())
	textOf := func(wk *work) []byte {
		for _, b := range wk.books {
			if t, ok := s.text[b.id]; ok && len(t) > 0 {
				return t
			}
		}
		return nil
	}
	for _, wk := range works {
		b := wk.rep()
		isbn := nzs(b.isbn, b.nullISBN)
		pages, grade, lexile, interest := b.pages, b.grade, b.lexile, b.interest
		for _, x := range wk.books[1:] {
			if isbn == nil && !x.nullISBN {
				isbn = x.isbn
			}
			if !pages.Valid {
				pages = x.pages
			}
			if !grade.Valid {
				grade = x.grade
			}
			if !lexile.Valid {
				lexile = x.lexile
			}
			if !interest.Valid {
				interest = x.interest
			}
		}
		desc := textOf(wk)
		rt := ratingOf(wk)
		var aid any
		if b.authorID.Valid {
			aid = canon[int(b.authorID.Int64)]
		}
		var twin any
		if wk.twinOf != 0 {
			twin = wk.twinOf
		}
		w.exec(`INSERT INTO work(id,edition_id,title,subtitle,author,author_id,series,series_id,series_pos,publisher,pub_date,lang,isbn,maturity,color,
			has_cover,has_desc,pop,n_libs,n_editions,fmt_mask,family_id,twin_of,bundle,st,sa,pages,grade,lexile,interest,
			ol_key,rating,rating_n,want_to_read)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			wk.id, edID[b.rids[0]], b.title, nzs(b.subtitle, b.nullSub), nzs(b.author, b.nullAuthor), aid, nzs(b.series, b.nullSeries), b.seriesID,
			b.seriesPos, nzs(b.publisher, b.nullPub), nzs(b.pubDate, b.nullDate), nzs(b.lang, b.nullLang), isbn, nzs(b.maturity, b.nullMature), b.color,
			coverStatus[wk.id], b2i(desc != nil), wk.pop, wk.nLibs, len(clustersRids(wk)), fmtOfWork[wk], wk.family, twin, b2i(wk.bundle), b.st, b.sa,
			pages, grade, lexile, interest, rt.key, rt.avg, rt.n, rt.want)
		if desc != nil {
			w.exec("INSERT INTO work_text(work_id, description) VALUES(?,?)", wk.id, desc)
			if d := inflate(desc); d != "" {
				w.exec("INSERT INTO fts_desc(rowid, description) VALUES(?,?)", wk.id, d)
			}
		}
	}
	for _, a := range res.aliasRows(builtAt) {
		w.exec("INSERT INTO work_alias(old_id, work_id, at) VALUES(?,?,?)", a[0], a[1], a[2])
	}
	isbnDone := map[[2]any]bool{}
	for _, x := range s.isbns {
		wk := workOf[int(x[1].(int64))]
		if wk == nil || wk.nLibs == 0 {
			continue
		}
		k := [2]any{x[0], wk.id}
		if !isbnDone[k] {
			isbnDone[k] = true
			w.exec("INSERT INTO isbn(isbn, work_id) VALUES(?,?)", x[0], wk.id)
		}
	}
	// holdings
	nHold := 0
	nWorksOfLib := map[int]int{}
	if _, err := streamHoldings(o.Src, byV1, workOf, parentRids, func(lib int, wk *work, h *hold) {
		if wk.nLibs == 0 {
			return
		}
		a := h.best
		w.exec(`INSERT INTO holding(work_id,lib_id,edition_id,editions,fmts,owned,avail,holds,wait,always,avail_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			wk.id, lib, edID[a.rid], h.editions, h.fmts, a.owned, a.avail, a.holds, a.wait, a.always, libAvailAt(libs, lib))
		nHold++
		nWorksOfLib[lib]++
	}); err != nil {
		return st, err
	}
	for id, n := range nWorksOfLib {
		w.exec("UPDATE library SET n_works=? WHERE id=?", n, id)
	}
	// authors, subjects, tags, series, formats
	nAuthor := w.writeLinks(s, works, canon)
	_ = nAuthor
	for _, f := range s.formats {
		w.exec("INSERT INTO format(id, code, name) VALUES(?,?,?)", f[0], f[1], f[2])
	}
	// full text: the representative's indexed text, plus the other editions' titles, subtitles, authors and extra terms
	for _, wk := range works {
		base := ftsOf(s, wk.rep())
		extra := []string{base.extra}
		seen := map[string]bool{base.title: true, base.subtitle: true, base.author: true}
		for _, b := range wk.books[1:] {
			f := ftsOf(s, b)
			for _, x := range []string{f.title, f.subtitle, f.author, f.extra} {
				if x != "" && !seen[x] {
					seen[x] = true
					extra = append(extra, x)
				}
			}
		}
		w.exec("INSERT INTO fts_book(rowid,title,subtitle,author,series,extra) VALUES(?,?,?,?,?,?)", wk.id, base.title, base.subtitle, base.author,
			base.series, strings.Join(extra, " "))
		b := wk.rep()
		w.exec("INSERT INTO fts_tri(rowid,name) VALUES(?,?)", wk.id, text.Fold(b.title+" "+b.subtitle))
	}
	for _, t := range s.terms {
		w.exec("INSERT INTO term(id, term, df) VALUES(?,?,?)", t[0], t[1], t[2])
	}
	for _, x := range s.spell {
		w.exec("INSERT OR IGNORE INTO spell(del, term_id) VALUES(?,?)", x[0], x[1])
	}
	if w.err != nil {
		return st, w.err
	}

	// similar books: unchanged works keep their previous list (simreuse.go), the rest are computed
	t1 := time.Now()
	in := simInputFor(s, works, canon, o.SimilarK)
	sigs := make(map[int]uint64, len(in.works))
	for _, sw := range in.works {
		sigs[sw.id] = simSig(sw)
	}
	plan := planSimilar(o, in, sigs, time.Now())
	var todo []int
	for i, sw := range in.works {
		if !plan.reuse[sw.id] {
			todo = append(todo, i)
		}
	}
	nSim := 0
	if len(todo) > 0 {
		x := buildSimIndex(in)
		lists := make([][]neighbour, len(todo))
		parallel(len(todo), func(j int) { lists[j] = x.neighbours(todo[j]) })
		for j, l := range lists {
			for r, n := range l {
				w.exec("INSERT INTO similar(work_id, rank, neighbour_id, why) VALUES(?,?,?,?)", in.works[todo[j]].id, r+1, n.id, n.why)
				nSim++
			}
		}
	}
	if len(plan.reuse) > 0 {
		n, err := copySimilar(w, plan.prev, plan.reuse)
		if err != nil {
			return st, fmt.Errorf("similar: copying the previous lists: %w", err)
		}
		nSim += n
	}
	simAt := builtAt
	if !plan.full && plan.prevAt != "" {
		simAt = plan.prevAt
	}
	logf("export: similar lists for %d works (%d rows) in %s: %d computed, %d kept from the previous build%s", len(in.works), nSim,
		time.Since(t1).Round(time.Second), len(todo), len(plan.reuse), map[bool]string{true: " (full recompute)", false: ""}[plan.full])

	indexed := 0
	for _, l := range libs {
		if l.indexed {
			indexed++
		}
	}
	meta := map[string]string{
		"schema_version": shelfcrawler.SchemaVersion, "built_at": builtAt, "version": builtAt + "/" + stamp, "archive_hwm": o.Archive.HighWater(),
		"generator": o.Generator, "similar_k": fmt.Sprint(o.SimilarK), "n_works": fmt.Sprint(len(works)), "n_libraries": fmt.Sprint(indexed),
		"similar_at": simAt, "source_merged_at": s.meta["merged_at"],
	}
	if v := s.meta["directory_updated"]; v != "" {
		meta["directory_at"] = strings.Replace(v, " ", "T", 1) + "Z"
	}
	for k, v := range meta {
		w.exec("INSERT OR REPLACE INTO meta(k, v) VALUES(?,?)", k, v)
	}
	if w.err != nil {
		return st, w.err
	}
	w.close()
	if err := tx.Commit(); err != nil {
		return st, err
	}
	for _, q := range []string{fmt.Sprintf("PRAGMA user_version=%d", major()), "ANALYZE", "PRAGMA optimize", "PRAGMA journal_mode=WAL", "PRAGMA wal_checkpoint(TRUNCATE)"} {
		if _, err := db.Exec(q); err != nil {
			return st, fmt.Errorf("%s: %w", q, err)
		}
	}
	db.Close()
	if err := publish(o.Out, file); err != nil {
		return st, err
	}
	ok = true
	// what the published lists were computed from, recorded once they are published
	if err := o.Archive.PutSimilarSigs(sigs); err != nil {
		logf("export: recording similar signatures: %v (the next build recomputes every list)", err)
	} else if plan.full {
		o.Archive.SetFlag("similar_full_at", builtAt)
	}
	st = Stats{Books: len(s.books), Works: len(works), Editions: nEd, Holdings: nHold, Libraries: len(libs), Indexed: indexed,
		Aliases: len(res.Aliases), Similar: nSim, SimilarKept: len(plan.reuse), File: file}
	logf("export: published %s -> %s: %d works, %d editions, %d holdings, %d libraries (%d indexed), %d retired ids, %s",
		o.Out, filepath.Base(file), st.Works, st.Editions, st.Holdings, st.Libraries, st.Indexed, st.Aliases, time.Since(t0).Round(time.Second))
	return st, nil
}

func major() int {
	var m int
	fmt.Sscanf(shelfcrawler.SchemaVersion, "%d", &m)
	return m
}

func clustersRids(w *work) []string {
	var out []string
	for _, b := range w.books {
		out = append(out, b.rids...)
	}
	return out
}

func libAvailAt(libs []*lib, id int) any {
	if id >= 1 && id <= len(libs) && libs[id-1].availAt.Valid {
		return libs[id-1].availAt.String
	}
	return nil
}

func (r IDResult) aliasRows(at string) [][3]any {
	var ks []int
	for k := range r.Aliases {
		ks = append(ks, k)
	}
	sort.Ints(ks)
	out := make([][3]any, 0, len(ks))
	for _, k := range ks {
		var t any
		if v := r.Aliases[k]; v != nil {
			t = *v
		}
		out = append(out, [3]any{k, t, at})
	}
	return out
}

func ftsOf(s *src, b *book) ftsText {
	if f, ok := s.fts[b.id]; ok {
		return f
	}
	// working index from before book_fts existed: rebuild the text from the tables (only the keywords are missing)
	f := ftsText{title: b.title, subtitle: b.subtitle, series: b.series}
	var names, extra []string
	for _, l := range s.bookAuthorOf(b.id) {
		names = append(names, s.authors[l.a][0])
	}
	if len(names) == 0 && b.author != "" {
		names = []string{b.author}
	}
	f.author = strings.Join(names, ", ")
	for _, sid := range s.subjectsOf(b.id) {
		extra = append(extra, s.subjects[sid])
	}
	for _, t := range s.tagsOf(b.id) {
		if s.tags[t][0].String == "bisac" {
			extra = append(extra, s.tags[t][1].String)
		}
	}
	if b.publisher != "" {
		extra = append(extra, b.publisher)
	}
	f.extra = strings.Join(extra, " ")
	return f
}

// ------------------------------------------------------------------ authors, subjects, tags, series

func (s *src) index() {
	if s.baIdx != nil {
		return
	}
	s.baIdx, s.bsIdx, s.btIdx = map[int][]link{}, map[int][]int{}, map[int][][2]int{}
	for _, l := range s.bookAuthor {
		s.baIdx[l.b] = append(s.baIdx[l.b], l)
	}
	for _, x := range s.bookSubject {
		s.bsIdx[x[0]] = append(s.bsIdx[x[0]], x[1])
	}
	for _, x := range s.bookTag {
		s.btIdx[x[0]] = append(s.btIdx[x[0]], [2]int{x[1], x[2]})
	}
}

func (s *src) bookAuthorOf(b int) []link { s.index(); return s.baIdx[b] }
func (s *src) subjectsOf(b int) []int    { s.index(); return s.bsIdx[b] }
func (s *src) tagsOf(b int) []int {
	s.index()
	var out []int
	for _, x := range s.btIdx[b] {
		out = append(out, x[0])
	}
	return out
}

// mergeAuthors: author ids credited on one work whose names are the same person (SameAuthorish) become one; the canonical
// id is the one on most books (then the lowest id). Returns v1 author id -> canonical id.
func mergeAuthors(s *src, workOf map[int]*work) map[int]int {
	parent := map[int]int{}
	var find func(int) int
	find = func(x int) int {
		if p, ok := parent[x]; ok && p != x {
			r := find(p)
			parent[x] = r
			return r
		}
		return x
	}
	better := func(a, b int) bool {
		if s.authorN[a] != s.authorN[b] {
			return s.authorN[a] > s.authorN[b]
		}
		return a < b
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra == rb {
			return
		}
		if better(rb, ra) {
			ra, rb = rb, ra
		}
		parent[rb] = ra
	}
	perWork := map[*work][]int{}
	for _, l := range s.bookAuthor {
		if w := workOf[l.b]; w != nil && len(w.books) > 1 {
			perWork[w] = append(perWork[w], l.a)
		}
	}
	for _, as := range perWork {
		for i := 0; i < len(as); i++ {
			for j := i + 1; j < len(as); j++ {
				if as[i] != as[j] && match.SameAuthorish(s.authors[as[i]][0], s.authors[as[j]][0]) {
					union(as[i], as[j])
				}
			}
		}
	}
	canon := make(map[int]int, len(s.authors))
	for id := range s.authors {
		canon[id] = find(id)
	}
	return canon
}

type writer struct {
	tx    *sql.Tx
	stmts map[string]*sql.Stmt
	err   error
}

func (w *writer) exec(q string, args ...any) {
	if w.err != nil {
		return
	}
	st, ok := w.stmts[q]
	if !ok {
		var err error
		if st, err = w.tx.Prepare(q); err != nil {
			w.err = fmt.Errorf("%s: %w", q, err)
			return
		}
		w.stmts[q] = st
	}
	if _, err := st.Exec(args...); err != nil {
		w.err = fmt.Errorf("%s: %w", strings.Fields(q)[0]+" "+strings.Fields(q)[2], err)
	}
}

func (w *writer) close() {
	for _, st := range w.stmts {
		st.Close()
	}
	w.stmts = map[string]*sql.Stmt{}
}

func (w *writer) writeLinks(s *src, works []*work, canon map[int]int) int {
	// work_author: union over editions, canonical ids, 'Author' role preferred
	type wa struct{ work, author int }
	roles := map[wa]sql.NullString{}
	var order []wa
	authorWorks := map[int]int{}
	for _, wk := range works {
		for _, b := range wk.books {
			for _, l := range s.bookAuthorOf(b.id) {
				k := wa{wk.id, canon[l.a]}
				r, seen := roles[k]
				if !seen {
					order = append(order, k)
					authorWorks[k.author]++
					roles[k] = l.role
				} else if (!r.Valid || r.String != "Author") && l.role.Valid && (l.role.String == "Author" || !r.Valid) {
					roles[k] = l.role
				}
			}
		}
	}
	for _, k := range order {
		w.exec("INSERT INTO work_author(author_id, work_id, role) VALUES(?,?,?)", k.author, k.work, roles[k])
	}
	variants := map[int][]string{}
	var ids []int
	for id := range s.authors {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		c := canon[id]
		if c != id && s.authors[id][0] != s.authors[c][0] {
			variants[c] = append(variants[c], s.authors[id][0])
		}
	}
	n := 0
	for _, id := range ids {
		if canon[id] != id || authorWorks[id] == 0 {
			continue
		}
		name, norm := s.authors[id][0], s.authors[id][1]
		w.exec("INSERT INTO author(id, name, norm, n) VALUES(?,?,?,?)", id, name, nz(norm), authorWorks[id])
		seen := map[string]bool{name: true}
		all := []string{name}
		for _, v := range variants[id] {
			if !seen[v] {
				seen[v] = true
				all = append(all, v)
				w.exec("INSERT INTO author_name(author_id, name) VALUES(?,?)", id, v)
			}
		}
		w.exec("INSERT INTO fts_author(rowid, name) VALUES(?,?)", id, strings.Join(all, " "))
		n++
	}
	// subjects and tags
	subjN, tagN := map[int]int{}, map[int]int{}
	for _, wk := range works {
		doneS, doneT := map[int]bool{}, map[[2]int]bool{}
		for _, b := range wk.books {
			for _, sid := range s.subjectsOf(b.id) {
				if !doneS[sid] {
					doneS[sid] = true
					subjN[sid]++
					w.exec("INSERT INTO work_subject(work_id, subject_id) VALUES(?,?)", wk.id, sid)
				}
			}
			for _, x := range s.btIdx[b.id] {
				if !doneT[x] {
					if !doneT[[2]int{x[0], -1}] {
						tagN[x[0]]++
						doneT[[2]int{x[0], -1}] = true
					}
					doneT[x] = true
					w.exec("INSERT INTO work_tag(work_id, tag_id, source) VALUES(?,?,?)", wk.id, x[0], x[1])
				}
			}
		}
	}
	var sids []int
	for id := range s.subjects {
		sids = append(sids, id)
	}
	sort.Ints(sids)
	for _, id := range sids {
		if subjN[id] > 0 {
			w.exec("INSERT INTO subject(id, name, n) VALUES(?,?,?)", id, s.subjects[id], subjN[id])
		}
	}
	for _, id := range s.tagIDs {
		if tagN[id] > 0 {
			t := s.tags[id]
			w.exec("INSERT INTO tag(id, type, name, norm, code, n) VALUES(?,?,?,?,?,?)", id, t[0], t[1], t[2], t[3], tagN[id])
		}
	}
	seriesN := map[int64]int{}
	for _, wk := range works {
		if b := wk.rep(); b.seriesID.Valid {
			seriesN[b.seriesID.Int64]++
		}
	}
	for _, id := range s.seriesIDs {
		if n := seriesN[int64(id)]; n > 0 {
			x := s.series[id]
			w.exec("INSERT INTO series(id, norm, name, n) VALUES(?,?,?,?)", id, nz(x[0]), x[1], n)
		}
	}
	return n
}

func simInputFor(s *src, works []*work, canon map[int]int, k int) *simInput {
	in := &simInput{k: k, subjectName: s.subjects, subjectN: map[int]int{}, bisacName: map[int]string{}, bisacN: map[int]int{}}
	langCode := map[string]int{}
	for _, wk := range works {
		b := wk.rep()
		sw := &simWork{id: wk.id, pop: wk.pop, seriesName: b.series, authorLow: strings.ToLower(b.author), key: match.TitleKey(b.title), tw: match.TW(b.title)}
		if !b.nullLang {
			c, ok := langCode[b.lang]
			if !ok {
				c = len(langCode) + 1
				langCode[b.lang] = c
			}
			sw.lang = c
		}
		if b.seriesID.Valid {
			sw.seriesID = b.seriesID.Int64
		}
		for _, x := range wk.books {
			if v, ok := s.embed[x.id]; ok && len(v) == dim {
				sw.vec = v
				var ss float64
				for _, e := range v {
					ss += float64(e) * float64(e)
				}
				sw.norm = float32(math.Sqrt(ss))
				if sw.norm == 0 {
					sw.norm = 1
				}
				break
			}
		}
		doneA, doneS, doneT := map[int]bool{}, map[int]bool{}, map[int]bool{}
		var all []int
		for _, x := range wk.books {
			for _, l := range s.bookAuthorOf(x.id) {
				c := canon[l.a]
				if l.role.Valid && l.role.String == "Author" && !doneA[c] {
					doneA[c] = true
					sw.authors = append(sw.authors, c)
				}
				all = append(all, c)
			}
			for _, sid := range s.subjectsOf(x.id) {
				if !doneS[sid] {
					doneS[sid] = true
					sw.subjects = append(sw.subjects, sid)
				}
			}
			for _, t := range s.tagsOf(x.id) {
				if s.tags[t][0].String == "bisac" && !doneT[t] {
					doneT[t] = true
					sw.bisac = append(sw.bisac, t)
				}
			}
		}
		if len(sw.authors) == 0 {
			for _, c := range all {
				if !doneA[c] {
					doneA[c] = true
					sw.authors = append(sw.authors, c)
				}
			}
		}
		for _, sid := range sw.subjects {
			in.subjectN[sid]++
		}
		for _, t := range sw.bisac {
			in.bisacN[t]++
			in.bisacName[t] = s.tags[t][1].String
		}
		in.works = append(in.works, sw)
	}
	return in
}

func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nzs(s string, null bool) any {
	if null {
		return nil
	}
	return s
}

func nzInt(i int) any {
	if i == 0 {
		return nil
	}
	return i
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// cachedCoverStatus snapshots cache presence once; it never fetches or alters covers.
func cachedCoverStatus(dir string, now time.Time) map[int]any {
	out := map[int]any{}
	if dir == "" {
		return out
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, "-s.jpg") {
			id, err := strconv.Atoi(strings.TrimSuffix(name, "-s.jpg"))
			if err == nil {
				out[id] = 1
			}
		} else if strings.HasSuffix(name, ".none") {
			id, err := strconv.Atoi(strings.TrimSuffix(name, ".none"))
			if err != nil || out[id] == 1 {
				continue
			}
			info, err := e.Info()
			if err == nil && now.Sub(info.ModTime()) < 14*24*time.Hour {
				out[id] = 0
			}
		}
	}
	return out
}

// hold: one library's holding of one work while it is being built: the best edition (holdingScore), how many editions it
// has there, and their formats.
type hold struct {
	best     availRow
	editions int
	fmts     int64
}

// loadParentRids: the reserve ids each consortium (a library some other library names as parent) holds, so its members'
// copies of the shared collection can be told from their own (Advantage) titles.
func loadParentRids(db *sql.DB, byV1 map[int]*lib, isParent map[int]bool) (map[int]map[string]bool, error) {
	out := map[int]map[string]bool{}
	for v1, l := range byV1 {
		if !isParent[l.id] {
			continue
		}
		rows, err := db.Query("SELECT rid FROM avail WHERE lib_id=?", v1)
		if err != nil {
			return nil, err
		}
		set := map[string]bool{}
		for rows.Next() {
			var rid string
			rows.Scan(&rid)
			set[rid] = true
		}
		rows.Close()
		out[l.id] = set
	}
	return out, nil
}

// streamHoldings reads the working index's availability rows library by library (ORDER BY lib_id uses avail_lib) and
// calls fn once per (library, work) with that library's best edition of the work, in row order. Memory is one library's
// collection, not the whole country's. Returns how many consortium-member rows were dropped as the shared collection.
func streamHoldings(db *sql.DB, byV1 map[int]*lib, workOf map[int]*work, parentRids map[int]map[string]bool,
	fn func(lib int, w *work, h *hold)) (int, error) {
	rows, err := db.Query(`SELECT book_id, lib_id, rid, coalesce(fmts,0), coalesce(atype,0), owned, avail, holds, wait
		FROM avail ORDER BY lib_id, book_id, rid`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	cur, dropped := -1, 0
	var order []*work
	acc := map[*work]*hold{}
	flush := func() {
		for _, w := range order {
			fn(cur, w, acc[w])
		}
		order = order[:0]
		clear(acc)
	}
	for rows.Next() {
		var a availRow
		if err := rows.Scan(&a.book, &a.lib, &a.rid, &a.fmts, &a.always, &a.owned, &a.avail, &a.holds, &a.wait); err != nil {
			return 0, err
		}
		l, w := byV1[a.lib], workOf[a.book]
		if l == nil || w == nil {
			continue
		}
		if l.id != cur {
			flush()
			cur = l.id
		}
		if l.parent != 0 && parentRids[l.parent][a.rid] {
			dropped++
			continue
		}
		h := acc[w]
		if h == nil {
			h = &hold{best: a}
			acc[w] = h
			order = append(order, w)
		} else if holdingScore(a) > holdingScore(h.best) {
			h.best = a
		}
		h.editions++
		h.fmts |= a.fmts
	}
	flush()
	return dropped, rows.Err()
}
