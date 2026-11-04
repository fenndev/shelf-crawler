package index

import (
	"bytes"
	"compress/zlib"
	"database/sql"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"

	"github.com/fenndev/shelf-crawler/internal/overdrive"
	"github.com/fenndev/shelf-crawler/internal/text"
)

// Store gives title metadata to the merge (backed by the archive; see cmd's metaStore).
type Store interface {
	Ensure(tids []string) error // fetch what was never asked before (no-op offline)
	Found(tid string) bool
	Get(tid string) (overdrive.Meta, bool)
	BisacName(code string) string
}

// LibRec is a crawled record and the library it came from.
type LibRec struct {
	Lib int
	R   overdrive.Record
}

var langs = map[string]string{"en": "English", "es": "Spanish", "fr": "French", "de": "German", "it": "Italian", "pt": "Portuguese",
	"ru": "Russian", "ko": "Korean", "zh": "Chinese", "ja": "Japanese", "ar": "Arabic", "uk": "Ukrainian", "fa": "Persian", "nl": "Dutch",
	"pl": "Polish", "tr": "Turkish", "vi": "Vietnamese", "hi": "Hindi", "sv": "Swedish", "da": "Danish", "no": "Norwegian",
	"fi": "Finnish", "el": "Greek", "he": "Hebrew", "la": "Latin", "tl": "Tagalog", "id": "Indonesian", "cs": "Czech",
	"hu": "Hungarian", "ro": "Romanian", "th": "Thai", "xx": "Other / undetermined"}

var audience = map[string]string{"generalcontent": "General adult", "juvenile": "Juvenile", "youngadult": "Young adult", "adultonly": "Adult only"}

// Merger merges crawled records into the index incrementally: records are matched to existing works by reserve id, then
// ISBN-13 (title-compatible), then language|title|author key; unmatched records are grouped into new works, their metadata
// fetched once (Store) and inserted; availability, masks, authors, subjects, tags, FTS and the spelling vocabulary update in place.
type Merger struct {
	DB    *sql.DB
	Store Store
	Log   *log.Logger

	tx         *sql.Tx
	ridMap     map[string]int
	isbnMap    map[string][]int
	wkMap      map[string]int
	bookWk     map[int]string
	nextID     int
	fmtID      map[string]int
	authorIDs  map[string]int
	nextAuthor int
	subjects   map[int]bool
	tagIDs     map[[2]string]int
	nextTag    int
	terms      map[string][2]int // term -> (id, df)
	nextTerm   int
	termOrder  []string
	termDelta  map[string]int
	stmts      map[string]*sql.Stmt
}

func NewMerger(db *sql.DB, store Store, logger *log.Logger) (*Merger, error) {
	m := &Merger{DB: db, Store: store, Log: logger, ridMap: map[string]int{}, isbnMap: map[string][]int{}, wkMap: map[string]int{},
		bookWk: map[int]string{}, fmtID: map[string]int{}, authorIDs: map[string]int{}, subjects: map[int]bool{},
		tagIDs: map[[2]string]int{}, terms: map[string][2]int{}, termDelta: map[string]int{}}
	scan := func(q string, fn func(*sql.Rows) error) error {
		rows, err := db.Query(q)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := fn(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	var s string
	var i, j int
	steps := []error{
		scan("SELECT rid, book_id FROM edition", func(r *sql.Rows) error { r.Scan(&s, &i); m.ridMap[s] = i; return nil }),
		scan("SELECT isbn, book_id FROM isbn", func(r *sql.Rows) error { r.Scan(&s, &i); m.isbnMap[s] = append(m.isbnMap[s], i); return nil }),
		scan("SELECT id, wk FROM book WHERE wk IS NOT NULL", func(r *sql.Rows) error { r.Scan(&i, &s); m.wkMap[s] = i; m.bookWk[i] = s; return nil }),
		scan("SELECT id, code FROM format", func(r *sql.Rows) error { r.Scan(&i, &s); m.fmtID[s] = i; return nil }),
		scan("SELECT id, norm FROM author", func(r *sql.Rows) error { r.Scan(&i, &s); m.authorIDs[s] = i; return nil }),
		scan("SELECT id FROM subject", func(r *sql.Rows) error { r.Scan(&i); m.subjects[i] = true; return nil }),
		scan("SELECT id, type, norm FROM tag", func(r *sql.Rows) error {
			var t string
			r.Scan(&i, &t, &s)
			m.tagIDs[[2]string{t, s}] = i
			return nil
		}),
		scan("SELECT id, term, df FROM term", func(r *sql.Rows) error { r.Scan(&i, &s, &j); m.terms[s] = [2]int{i, j}; return nil }),
	}
	for _, err := range steps {
		if err != nil {
			return nil, err
		}
	}
	maxID := func(t string) int {
		var n sql.NullInt64
		db.QueryRow("SELECT max(id) FROM " + t).Scan(&n)
		return int(n.Int64) + 1
	}
	m.nextID, m.nextAuthor, m.nextTag, m.nextTerm = maxID("book"), maxID("author"), maxID("tag"), maxID("term")
	return m, nil
}

func (m *Merger) exec(q string, args ...any) {
	st, ok := m.stmts[q]
	if !ok {
		var err error
		if st, err = m.tx.Prepare(q); err != nil {
			panic(fmt.Errorf("%s: %w", q, err))
		}
		m.stmts[q] = st
	}
	if _, err := st.Exec(args...); err != nil {
		panic(fmt.Errorf("%s: %w", q, err))
	}
}

func compat(a, b string) bool { return a == b || strings.HasPrefix(a, b) || strings.HasPrefix(b, a) }

func (m *Merger) findBook(r *overdrive.Record) int {
	if b := m.ridMap[r.ReserveID]; b != 0 {
		return b
	}
	wk, nt := r.WorkKey(), text.NormWorkTitle(r.Title, r.Subtitle)
	for _, i := range r.ISBNs {
		for _, b := range m.isbnMap[text.ISBN13(i)] {
			if w := m.bookWk[b]; w != "" {
				part := w
				if strings.Contains(w, "|") {
					part = strings.Split(w, "|")[1]
				}
				if compat(part, nt) {
					return b
				}
			}
		}
	}
	if wk != "" {
		if b, ok := m.wkMap[wk]; ok {
			return b
		}
	}
	return 0
}

// group is one new work: its members in arrival order.
type group struct {
	members []LibRec
	tids    []string
}

// loadGroups unions records into works: same reserve id, shared ISBN-13 (trusted only when the records carrying it have <= 2
// distinct normalised titles; some publishers reuse one ISBN), same language|title|author key. Groups keep first-seen order.
func loadGroups(recs []LibRec) []*group {
	isb := map[string]map[string]bool{}
	for _, lr := range recs {
		t := text.NormWorkTitle(lr.R.Title, lr.R.Subtitle)
		for _, i := range lr.R.ISBNs {
			if i13 := text.ISBN13(i); i13 != "" {
				if isb[i13] == nil {
					isb[i13] = map[string]bool{}
				}
				isb[i13][t] = true
			}
		}
	}
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		if _, ok := parent[x]; !ok {
			parent[x] = x
		}
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b string) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[rb] = ra
		}
	}
	for _, lr := range recs {
		rn := "r:" + lr.R.ReserveID
		find(rn)
		for _, i := range lr.R.ISBNs {
			if i13 := text.ISBN13(i); i13 != "" && len(isb[i13]) <= 2 {
				union(rn, "i:"+i13)
			}
		}
		if wk := lr.R.WorkKey(); wk != "" {
			union(rn, "w:"+wk)
		}
	}
	var out []*group
	byRoot := map[string]*group{}
	for _, lr := range recs {
		root := find("r:" + lr.R.ReserveID)
		g := byRoot[root]
		if g == nil {
			g = &group{}
			byRoot[root] = g
			out = append(out, g)
		}
		g.members = append(g.members, lr)
	}
	for _, g := range out {
		g.tids = repTitleIDs(g.members)
	}
	return out
}

// repTitleIDs: one title id per edition, the edition carried by most libraries first (then ones with an ISBN).
func repTitleIDs(members []LibRec) []string {
	type ed struct {
		recs []overdrive.Record
	}
	var order []string
	by := map[string]*ed{}
	for _, lr := range members {
		e := by[lr.R.ReserveID]
		if e == nil {
			e = &ed{}
			by[lr.R.ReserveID] = e
			order = append(order, lr.R.ReserveID)
		}
		e.recs = append(e.recs, lr.R)
	}
	eds := make([]*ed, len(order))
	for i, rid := range order {
		eds[i] = by[rid]
	}
	sort.SliceStable(eds, func(i, j int) bool {
		a, b := eds[i], eds[j]
		if len(a.recs) != len(b.recs) {
			return len(a.recs) > len(b.recs)
		}
		return len(a.recs[0].ISBNs) > 0 && len(b.recs[0].ISBNs) == 0
	})
	out := make([]string, len(eds))
	for i, e := range eds {
		out[i] = e.recs[0].TitleID
	}
	return out
}

// Result of a merge.
type Result struct{ NewWorks, Attached, Removed int }

// Merge recs into the index. replaceLib >= 0 replaces that library's availability rows (a full re-crawl).
func (m *Merger) Merge(recs []LibRec, replaceLib int) (res Result, err error) {
	affectedOld := map[int]bool{}
	if replaceLib >= 0 {
		rows, err := m.DB.Query("SELECT DISTINCT book_id FROM avail WHERE lib_id=?", replaceLib)
		if err != nil {
			return res, err
		}
		for rows.Next() {
			var b int
			rows.Scan(&b)
			affectedOld[b] = true
		}
		rows.Close()
	}
	var matchedOrder []int
	matched := map[int][]LibRec{}
	var unmatched []LibRec
	for _, lr := range recs {
		if b := m.findBook(&lr.R); b != 0 {
			if _, ok := matched[b]; !ok {
				matchedOrder = append(matchedOrder, b)
			}
			matched[b] = append(matched[b], lr)
		} else {
			unmatched = append(unmatched, lr)
		}
	}
	m.Log.Printf("merge: %d records -> %d existing works, %d unmatched records", len(recs), len(matched), len(unmatched))
	var groups []*group
	if len(unmatched) > 0 {
		groups = loadGroups(unmatched)
	}
	m.Log.Printf("merge: %d new works", len(groups))
	// metadata for new works: representative edition first, alternates as fallback
	var first, alt []string
	for _, g := range groups {
		first = append(first, g.tids[0])
	}
	if err := m.Store.Ensure(first); err != nil {
		return res, err
	}
	for _, g := range groups {
		if !m.Store.Found(g.tids[0]) && len(g.tids) > 1 {
			alt = append(alt, g.tids[1])
		}
	}
	if len(alt) > 0 {
		if err := m.Store.Ensure(alt); err != nil {
			return res, err
		}
	}
	// --- write, all in one transaction
	if m.tx, err = m.DB.Begin(); err != nil {
		return res, err
	}
	m.stmts = map[string]*sql.Stmt{}
	defer func() {
		for _, st := range m.stmts {
			st.Close()
		}
		if r := recover(); r != nil {
			m.tx.Rollback()
			err = fmt.Errorf("merge: %v", r)
		}
	}()
	if replaceLib >= 0 {
		m.exec("DELETE FROM avail WHERE lib_id=?", replaceLib)
	}
	newIDs := map[int]bool{}
	for _, g := range groups {
		newIDs[m.addBook(g.members, g.tids)] = true
	}
	for _, b := range matchedOrder {
		m.attach(b, matched[b])
	}
	m.flushTerms()
	var redo []int
	for b := range matched {
		if !newIDs[b] {
			redo = append(redo, b)
		}
	}
	for b := range affectedOld {
		if _, ok := matched[b]; !ok && !newIDs[b] {
			redo = append(redo, b)
		}
	}
	sort.Ints(redo)
	var gone []int
	for _, b := range redo {
		if !m.recompute(b) {
			gone = append(gone, b)
		}
	}
	m.deleteBooks(gone)
	m.recount()
	if err := SetVersion(m.tx); err != nil {
		panic(err)
	}
	if err := MarkChanged(m.tx); err != nil {
		panic(err)
	}
	if err := m.tx.Commit(); err != nil {
		return res, err
	}
	return Result{NewWorks: len(groups), Attached: len(matched), Removed: len(gone)}, nil
}

func (m *Merger) fmtBit(code string) int64 {
	id, ok := m.fmtID[code]
	if !ok {
		id = len(m.fmtID)
		m.fmtID[code] = id
		name := text.PyTitle(strings.ReplaceAll(strings.ReplaceAll(code, "ebook-", ""), "-", " "))
		m.exec("INSERT INTO format(id, code, name) VALUES(?,?,?)", id, code, name)
	}
	return 1 << id
}

type availRow struct {
	bid, lib     int
	rid, tid     string
	fm           int64
	at           int
	owned, avail *int
	holds, wait  *int
}

// availRows: one row per (library, edition), the number of distinct libraries, and the union of formats. (Library sets are
// not bitmasks any more: the published index has holdings, and the working index has no limit on libraries.)
func (m *Merger) availRows(bid int, members []LibRec) (rows []availRow, nLibs int, fmtMask int64) {
	seen := map[string]bool{}
	libs := map[int]bool{}
	for _, lr := range members {
		r := lr.R
		var fm int64
		for _, f := range r.Formats {
			fm |= m.fmtBit(f)
		}
		at := 0
		if r.AvailabilityType == "always" {
			at = 1
		}
		k := fmt.Sprintf("%d|%s", lr.Lib, r.ReserveID)
		if seen[k] {
			continue
		}
		seen[k] = true
		rows = append(rows, availRow{bid, lr.Lib, r.ReserveID, r.TitleID, fm, at, r.Owned, r.Available, r.Holds, r.Wait})
		libs[lr.Lib] = true
		fmtMask |= fm
	}
	nLibs = len(libs)
	return
}

func (m *Merger) insertAvail(rows []availRow) {
	for _, a := range rows {
		m.exec("INSERT OR REPLACE INTO avail(book_id,lib_id,rid,tid,fmts,atype,owned,avail,holds,wait) VALUES(?,?,?,?,?,?,?,?,?,?)",
			a.bid, a.lib, a.rid, nullStr(a.tid), a.fm, a.at, a.owned, a.avail, a.holds, a.wait)
	}
}

func (m *Merger) addEditions(bid int, members []LibRec) {
	for _, lr := range members {
		r := lr.R
		if _, ok := m.ridMap[r.ReserveID]; ok {
			continue
		}
		m.ridMap[r.ReserveID] = bid
		var i13s []string
		for _, i := range r.ISBNs {
			if x := text.ISBN13(i); x != "" {
				i13s = append(i13s, x)
			}
		}
		var first any
		if len(i13s) > 0 {
			first = i13s[0]
		}
		m.exec("INSERT OR IGNORE INTO edition(rid, book_id, tid, isbn) VALUES(?,?,?,?)", r.ReserveID, bid, nullStr(r.TitleID), first)
		done := map[string]bool{}
		for _, i := range i13s {
			if done[i] {
				continue
			}
			done[i] = true
			if !containsInt(m.isbnMap[i], bid) {
				m.isbnMap[i] = append(m.isbnMap[i], bid)
				m.exec("INSERT OR IGNORE INTO isbn(isbn, book_id) VALUES(?,?)", i, bid)
			}
		}
	}
}

func containsInt(s []int, x int) bool {
	for _, v := range s {
		if v == x {
			return true
		}
	}
	return false
}

func (m *Merger) attach(bid int, members []LibRec) {
	m.addEditions(bid, members)
	rows, _, _ := m.availRows(bid, members)
	m.insertAvail(rows)
}

func (m *Merger) recompute(bid int) bool {
	rows, err := m.tx.Query("SELECT lib_id, fmts, atype, avail FROM avail WHERE book_id=?", bid)
	if err != nil {
		panic(err)
	}
	var fm int64
	libs := map[int]bool{}
	for rows.Next() {
		var lib int
		var f, at, av sql.NullInt64
		rows.Scan(&lib, &f, &at, &av)
		libs[lib] = true
		fm |= f.Int64
	}
	rows.Close()
	if len(libs) == 0 {
		return false
	}
	m.exec("UPDATE book SET fmt_mask=?, n_libs=? WHERE id=?", fm, len(libs), bid)
	return true
}

func zlibBytes(s string) []byte {
	var b bytes.Buffer
	w, _ := zlib.NewWriterLevel(&b, 6)
	w.Write([]byte(s))
	w.Close()
	return b.Bytes()
}

func (m *Merger) addBook(members []LibRec, tids []string) int {
	bid := m.nextID
	m.nextID++
	// representative record: the edition carried by most libraries (then one with an ISBN, then most copies)
	var order []string
	by := map[string][]LibRec{}
	for _, lr := range members {
		if _, ok := by[lr.R.ReserveID]; !ok {
			order = append(order, lr.R.ReserveID)
		}
		by[lr.R.ReserveID] = append(by[lr.R.ReserveID], lr)
	}
	key := func(ms []LibRec) [3]int {
		libs := map[int]bool{}
		for _, x := range ms {
			libs[x.Lib] = true
		}
		hasISBN, owned := 0, 0
		if len(ms[0].R.ISBNs) > 0 {
			hasISBN = 1
		}
		if ms[0].R.Owned != nil {
			owned = *ms[0].R.Owned
		}
		return [3]int{len(libs), hasISBN, owned}
	}
	best := by[order[0]]
	for _, rid := range order[1:] {
		a, b := key(by[rid]), key(best)
		if a[0] > b[0] || (a[0] == b[0] && (a[1] > b[1] || (a[1] == b[1] && a[2] > b[2]))) {
			best = by[rid]
		}
	}
	rep := best[0].R
	var e overdrive.Meta
	found := false
	for _, t := range tids {
		if e, found = m.Store.Get(t); found {
			break
		}
	}
	if !found {
		for _, lr := range members {
			if e, found = m.Store.Get(lr.R.TitleID); found {
				break
			}
		}
	}
	title := text.Unescape(text.Strip(rep.Title))
	var sub any
	if s := text.Unescape(text.Strip(rep.Subtitle)); s != "" {
		sub = s
	}
	author := rep.Author
	if author == "" && len(rep.Creators) > 0 {
		author = rep.Creators[0]
	}
	author = text.Unescape(author)
	wk := rep.WorkKey()
	if _, taken := m.wkMap[wk]; taken {
		wk = ""
	}
	rows, nLibs, fm := m.availRows(bid, members)
	holds, owned := 0, 0
	for _, lr := range members {
		if lr.R.Holds != nil && *lr.R.Holds > holds {
			holds = *lr.R.Holds
		}
		if lr.R.Owned != nil && *lr.R.Owned > owned {
			owned = *lr.R.Owned
		}
	}
	var pop int
	if found && e.P != nil && *e.P != 0 {
		pop = text.Log1p100(*e.P)
	} else {
		pop = text.Log1p100(float64(holds*40 + owned*3))
	}
	var cov, color any
	erid := rep.ReserveID
	if found {
		if e.C != nil && *e.C != "" {
			if c, r, ok := text.CoverCode(*e.C); ok {
				cov, erid = c, r
			}
		}
		if e.CC != nil {
			if c := strings.TrimLeft(*e.CC, "#"); c != "" {
				color = c
			}
		}
	}
	pub := rep.PublishDate
	if pub == "" && found {
		pub = e.PD
	}
	if r := []rune(pub); len(r) > 10 {
		pub = string(r[:10])
	}
	lang := rep.Lang()
	var isbns []string
	for _, i := range rep.ISBNs {
		if x := text.ISBN13(i); x != "" {
			isbns = append(isbns, x)
		}
	}
	var isbn any
	if len(isbns) > 0 {
		isbn = isbns[0]
	}
	desc := text.TrimDesc(e.D)
	type creator struct {
		name, role string
		hasRole    bool
	}
	var creators []creator
	for _, c := range e.CR {
		if c[0] != nil && *c[0] != "" {
			cr := creator{name: *c[0]}
			if c[1] != nil {
				cr.role, cr.hasRole = *c[1], true
			}
			creators = append(creators, cr)
		}
	}
	if len(creators) == 0 {
		for _, n := range rep.Creators {
			creators = append(creators, creator{n, "Author", true})
		}
		if len(creators) == 0 && author != "" {
			creators = append(creators, creator{author, "Author", true})
		}
	}
	type subject struct {
		id   int
		name string
	}
	var subj []subject
	for _, s := range e.S {
		id, ok := toInt(s[0])
		name, _ := s[1].(string)
		if ok {
			subj = append(subj, subject{id, name})
		}
	}
	type bis struct{ code, name string }
	var bisac []bis
	for _, b := range e.B {
		if b[0] != nil {
			bisac = append(bisac, bis{*b[0], m.Store.BisacName(*b[0])})
		}
	}
	hasDesc := 0
	if desc != "" {
		hasDesc = 1
	}
	var maturity any
	if e.M != nil {
		maturity = *e.M
	}
	m.exec(`INSERT INTO book(id,title,subtitle,author,series,publisher,pub_date,lang,isbn,maturity,cov,rid,tid,color,
		pop,n_libs,lib_mask,avail_mask,fmt_mask,wk,st,sa,has_desc) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		bid, title, sub, nullStr(author), present(rep.Series, rep.HasSeries), present(rep.Publisher, rep.HasPublisher), nullStr(pub), lang, isbn, maturity, cov, erid,
		nullStr(rep.TitleID), color, pop, nLibs, 0, 0, fm, nullStr(wk), text.SortTitle(title), text.SortAuthor(author), hasDesc)
	lv := e.LV
	if len(lv) == 0 {
		lv = rep.Levels
	}
	g, lex, interest := text.ParseLevels(lv)
	m.exec("UPDATE book SET grade=?, lexile=?, interest=? WHERE id=?", g, lex, interest, bid)
	if wk != "" {
		m.wkMap[wk] = bid
		m.bookWk[bid] = wk
	}
	m.addEditions(bid, members)
	m.insertAvail(rows)
	if desc != "" {
		m.exec("INSERT INTO book_text VALUES(?,?)", bid, zlibBytes(desc))
		m.exec("INSERT INTO fts_desc(rowid, description) VALUES(?,?)", bid, desc)
	}
	// authors
	seen := map[string]bool{}
	lead := -1
	leadNorm := text.NormAuthor(author)
	for _, c := range creators {
		name := text.Unescape(c.name)
		nk := text.NormAuthor(name)
		if nk == "" || seen[nk] {
			continue
		}
		seen[nk] = true
		aid, ok := m.authorIDs[nk]
		if !ok {
			aid = m.nextAuthor
			m.nextAuthor++
			m.authorIDs[nk] = aid
			m.exec("INSERT INTO author(id,name,norm) VALUES(?,?,?)", aid, name, nk)
			m.exec("INSERT INTO fts_author(rowid,name) VALUES(?,?)", aid, name)
		}
		var role any
		if c.hasRole {
			role = c.role
		}
		m.exec("INSERT OR IGNORE INTO book_author VALUES(?,?,?)", aid, bid, role)
		if c.hasRole && c.role == "Author" && (lead < 0 || nk == leadNorm) {
			lead = aid
		}
	}
	if lead >= 0 {
		m.exec("UPDATE book SET author_id=? WHERE id=?", lead, bid)
	}
	for _, s := range subj {
		if !m.subjects[s.id] {
			m.subjects[s.id] = true
			m.exec("INSERT INTO subject(id,name) VALUES(?,?)", s.id, s.name)
		}
		m.exec("INSERT OR IGNORE INTO book_subject VALUES(?,?)", bid, s.id)
	}
	// tags (finer-grained, from source metadata only)
	type tag struct {
		typ, name string
		code      any
	}
	var tags []tag
	for _, b := range bisac {
		tags = append(tags, tag{"bisac", b.name, b.code})
	}
	if e.M != nil {
		if a, ok := audience[*e.M]; ok {
			tags = append(tags, tag{"audience", a, nil})
		}
	}
	if rep.Series != "" {
		tags = append(tags, tag{"series", text.Strip(rep.Series), nil})
	}
	ln := langs[lang]
	if ln == "" {
		ln = lang
	}
	tags = append(tags, tag{"language", ln, lang})
	if rep.Publisher != "" {
		tags = append(tags, tag{"publisher", text.Strip(rep.Publisher), nil})
	}
	for _, t := range tags {
		nk := text.NormKey(t.name)
		if nk == "" {
			continue
		}
		id, ok := m.tagIDs[[2]string{t.typ, nk}]
		if !ok {
			id = m.nextTag
			m.nextTag++
			m.tagIDs[[2]string{t.typ, nk}] = id
			m.exec("INSERT INTO tag(id,type,name,norm,code) VALUES(?,?,?,?,?)", id, t.typ, t.name, nk, t.code)
		}
		m.exec("INSERT OR IGNORE INTO book_tags(book_id,tag_id,source) VALUES(?,?,0)", bid, id)
	}
	// full text
	var extra []string
	for _, s := range subj {
		extra = append(extra, s.name)
	}
	for _, b := range bisac {
		extra = append(extra, b.name)
	}
	if rep.Publisher != "" {
		extra = append(extra, rep.Publisher)
	}
	kws := e.K
	if len(kws) > 12 {
		kws = kws[:12]
	}
	extra = append(extra, kws...)
	names := make([]string, len(creators))
	for i, c := range creators {
		names[i] = c.name
	}
	allauth := strings.Join(names, ", ")
	subStr := ""
	if sub != nil {
		subStr = sub.(string)
	}
	m.exec("INSERT INTO fts_book(rowid,title,subtitle,author,series,extra) VALUES(?,?,?,?,?,?)", bid, title, subStr, allauth, rep.Series, strings.Join(extra, " "))
	m.exec("INSERT OR REPLACE INTO book_fts VALUES(?,?,?,?,?,?)", bid, title, subStr, allauth, rep.Series, strings.Join(extra, " "))
	m.exec("INSERT INTO fts_tri(rowid,name) VALUES(?,?)", bid, text.Fold(title+" "+subStr))
	done := map[string]bool{}
	for _, t := range text.Toks(title + " " + subStr + " " + allauth + " " + rep.Series) {
		if done[t] || len([]rune(t)) > 30 {
			continue
		}
		done[t] = true
		if _, ok := m.termDelta[t]; !ok {
			m.termOrder = append(m.termOrder, t)
		}
		m.termDelta[t]++
	}
	return bid
}

// present: the value, "" included, when the source had the field; NULL when it didn't.
func present(s string, has bool) any {
	if !has {
		return nil
	}
	return s
}

func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), true
	case string:
		n, err := strconv.Atoi(x)
		return n, err == nil
	}
	return 0, false
}

func (m *Merger) flushTerms() {
	for _, t := range m.termOrder {
		d := m.termDelta[t]
		if cur, ok := m.terms[t]; ok {
			m.terms[t] = [2]int{cur[0], cur[1] + d}
			m.exec("UPDATE term SET df=df+? WHERE id=?", d, cur[0])
			continue
		}
		id := m.nextTerm
		m.nextTerm++
		m.terms[t] = [2]int{id, d}
		m.exec("INSERT INTO term(id,term,df) VALUES(?,?,?)", id, t, d)
		if len([]rune(t)) >= 4 {
			for _, x := range text.Deletes(t) {
				m.exec("INSERT OR IGNORE INTO spell VALUES(?,?)", x, id)
			}
		}
	}
	m.termOrder, m.termDelta = nil, map[string]int{}
}

func (m *Merger) deleteBooks(ids []int) {
	gone := map[int]bool{}
	for _, i := range ids {
		gone[i] = true
		for _, t := range []string{"fts_book", "fts_tri", "fts_desc"} {
			m.exec("DELETE FROM "+t+" WHERE rowid=?", i)
		}
		for _, t := range []string{"book_text", "book_fts", "embed", "edition", "isbn", "avail", "book_author", "book_subject", "book_tags"} {
			m.exec("DELETE FROM "+t+" WHERE book_id=?", i)
		}
		if w, ok := m.bookWk[i]; ok {
			delete(m.bookWk, i)
			delete(m.wkMap, w)
		}
		m.exec("DELETE FROM book WHERE id=?", i)
	}
	for k, v := range m.ridMap {
		if gone[v] {
			delete(m.ridMap, k)
		}
	}
}

func (m *Merger) recount() {
	m.exec("UPDATE subject SET n=(SELECT count(*) FROM book_subject WHERE subject_id=subject.id)")
	m.exec("UPDATE tag SET n=(SELECT count(*) FROM book_tags WHERE tag_id=tag.id)")
	m.exec("UPDATE author SET n=(SELECT count(*) FROM book_author WHERE author_id=author.id)")
	m.exec("UPDATE library SET n_titles=(SELECT count(DISTINCT book_id) FROM avail WHERE lib_id=library.id)")
	m.exec("INSERT OR REPLACE INTO meta(k,v) VALUES('n_books', (SELECT count(*) FROM book))")
}
