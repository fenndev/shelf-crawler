package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/fenndev/shelf-crawler/internal/archive"
	"github.com/fenndev/shelf-crawler/internal/export"
	"github.com/fenndev/shelf-crawler/internal/index"
	"github.com/fenndev/shelf-crawler/internal/overdrive"
)

// env holds what every job needs.
type env struct {
	ctx context.Context
	db  *sql.DB
	a   *archive.Archive
	od  *overdrive.Client
	cfg config
	api *api // the HTTP API when serving (status shows what the schedule is doing)
}

func (e *env) store(offline bool) (*metaStore, error) { return newStore(e.ctx, e.a, e.od, offline) }

// postMerge: authors / series and similar-book vectors. Failures never fail a crawl (the site degrades gracefully).
func (e *env) postMerge(db *sql.DB) {
	if err := index.Derive(db, e.a.SeriesMap, logger); err != nil {
		logger.Printf("derive: %v", err)
	}
	if err := index.UpdateSimilar(db, e.cfg.model, logger); err != nil {
		logger.Printf("similar: %v", err)
	}
}

func availRow(r overdrive.Record) archive.AvailRow {
	v := func(p *int) int {
		if p == nil {
			return 0
		}
		return *p
	}
	al := 0
	if r.AvailabilityType == "always" {
		al = 1
	}
	o, a, h := v(r.Owned), v(r.Available), v(r.Holds)
	return archive.AvailRow{TID: r.TitleID, Owned: &o, Avail: &a, Holds: &h, Wait: r.Wait, Always: al}
}

// crawl: kind full (the whole catalogue; replace swaps this library's rows) or added (titles added in the last `days`).
func (e *env) crawl(lid int, kind string, days int, replace bool) error {
	libs, err := index.Libraries(e.db, "WHERE id=?", lid)
	if err != nil || len(libs) == 0 {
		return fmt.Errorf("no library %d", lid)
	}
	l := libs[0]
	e.a.PutLibrary(l.Key, l.Name, l.Home, l.Consortium)
	e.libraryInfo(l.Key)
	started := archive.Now()
	e.db.Exec("UPDATE library SET status='crawling' WHERE id=?", lid)
	before := e.od.Requests()
	pc := e.a.PageCache(l.Key + ":" + kind) // an interrupted crawl resumes from here
	if n := pc.Pages(); n > 0 {
		logger.Printf("%s: resuming a %s crawl (%d pages already fetched)", l.Name, kind, n)
	}
	cr := overdrive.NewCrawler(e.od.With(pc), l.Key)
	fail := func(err error) error {
		e.a.LogCrawl(l.Key, kind, started, len(cr.Order), cr.Total, e.od.Requests()-before, false)
		st := "error"
		if replace {
			st = "ready"
		}
		e.db.Exec("UPDATE library SET status=?, note=? WHERE id=?", st, trunc("crawl failed: "+err.Error(), 300), lid)
		return err
	}
	var recs []overdrive.Record
	if kind == "full" {
		recs, err = cr.Full(e.ctx)
	} else {
		recs, err = cr.Added(e.ctx, days)
	}
	if err != nil {
		return fail(err)
	}
	if kind == "full" {
		if len(recs) == 0 {
			return fail(errors.New("no ebooks returned"))
		}
		if replace && float64(len(recs)) < 0.9*float64(cr.Total) { // never let a partial crawl wipe out a library's books
			return fail(fmt.Errorf("only %d/%d ebooks crawled; keeping the previous snapshot", len(recs), cr.Total))
		}
	}
	// archive first: raw listings (a complete full crawl also marks what it no longer saw as withdrawn) + availability history
	tids := map[string]string{}
	var rows []archive.AvailRow
	for _, r := range recs {
		tids[r.ReserveID] = r.TitleID
		if r.TitleID != "" {
			rows = append(rows, availRow(r))
		}
	}
	gone, err := e.a.PutListings(l.Key, cr.Order, cr.Raw, tids, kind == "full" && float64(len(recs)) >= 0.99*float64(cr.Total))
	if err != nil {
		return fail(err)
	}
	if _, err := e.a.PutAvailability(l.Key, rows); err != nil {
		return fail(err)
	}
	res := index.Result{}
	if len(recs) > 0 {
		st, err := e.store(false)
		if err != nil {
			return fail(err)
		}
		m, err := index.NewMerger(e.db, st, logger)
		if err != nil {
			return fail(err)
		}
		lr := make([]index.LibRec, len(recs))
		for i, r := range recs {
			lr[i] = index.LibRec{Lib: lid, R: r}
		}
		rl := -1
		if kind == "full" && replace {
			rl = lid
		}
		if res, err = m.Merge(lr, rl); err != nil {
			return fail(err)
		}
		e.postMerge(e.db)
	}
	col := "avail_at=avail_at"
	if kind == "full" {
		col = "crawled_at=?1, avail_at=?1"
	}
	e.db.Exec("UPDATE library SET status='ready', "+col+", note=?2 WHERE id=?3", archive.Now(),
		fmt.Sprintf("%s: %d ebooks; %d new works", kind, len(recs), res.NewWorks), lid)
	e.a.LogCrawl(l.Key, kind, started, len(recs), cr.Total, e.od.Requests()-before, true)
	pc.Clear()
	extra := ""
	if gone > 0 {
		extra = fmt.Sprintf(", %d withdrawn", gone)
	}
	logger.Printf("%s: %s crawl, %d ebooks (%d new works, %d matched existing%s), %d requests", l.Name, kind, len(recs), res.NewWorks, res.Attached, extra, e.od.Requests()-before)
	return nil
}

func trunc(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// update: titles added since the last good crawl; a full crawl when that was over 180 days ago (or never).
func (e *env) update(lid int) error {
	libs, _ := index.Libraries(e.db, "WHERE id=?", lid)
	if len(libs) == 0 {
		return fmt.Errorf("no library %d", lid)
	}
	last := e.a.LastCrawl(libs[0].Key)
	if last == "" {
		last = libs[0].CrawledAt
	}
	t, err := time.Parse("2006-01-02T15:04:05Z", last)
	if last == "" || err != nil {
		return e.crawl(lid, "full", 0, true)
	}
	days := int(math.Ceil(time.Since(t).Hours()/24)) + 1
	if days > overdrive.AddedWindows[len(overdrive.AddedWindows)-1] {
		return e.crawl(lid, "full", 0, true)
	}
	return e.crawl(lid, "added", days, true)
}

// availability: copies / holds for every known title of one library via the bulk endpoint.
func (e *env) availability(lid int) error {
	libs, _ := index.Libraries(e.db, "WHERE id=?", lid)
	if len(libs) == 0 {
		return fmt.Errorf("no library %d", lid)
	}
	l := libs[0]
	type pk struct {
		book int
		rid  string
	}
	keys := map[string][]pk{}
	var tids []string
	rows, err := e.db.Query("SELECT book_id, rid, tid FROM avail WHERE lib_id=? AND tid IS NOT NULL", lid)
	if err != nil {
		return err
	}
	for rows.Next() {
		var b int
		var rid, tid string
		rows.Scan(&b, &rid, &tid)
		if _, ok := keys[tid]; !ok {
			tids = append(tids, tid)
		}
		keys[tid] = append(keys[tid], pk{b, rid})
	}
	rows.Close()
	started, before := archive.Now(), e.od.Requests()
	got, err := overdrive.Availability(e.ctx, e.od, l.Key, tids)
	if err != nil {
		e.a.LogCrawl(l.Key, "availability", started, 0, len(tids), e.od.Requests()-before, false)
		return err
	}
	var hist []archive.AvailRow
	type upd struct {
		at    int
		owned *int
		avail int
		holds int
		wait  *int
		k     pk
	}
	var ups []upd
	for _, tid := range tids {
		it, ok := got[tid]
		if !ok {
			continue
		}
		v := func(p *int) int {
			if p == nil {
				return 0
			}
			return *p
		}
		al := 0
		if it.AvailabilityType == "always" {
			al = 1
		}
		owned := it.Owned // as OverDrive sent it (may be absent), 0 when no longer owned
		if it.IsOwned != nil && !*it.IsOwned {
			z := 0
			owned = &z
		}
		av, h := v(it.Available), v(it.Holds)
		hist = append(hist, archive.AvailRow{TID: tid, Owned: owned, Avail: &av, Holds: &h, Wait: it.Wait, Always: al})
		for _, k := range keys[tid] {
			ups = append(ups, upd{al, owned, av, h, it.Wait, k})
		}
	}
	changed, err := e.a.PutAvailability(l.Key, hist)
	if err != nil {
		return err
	}
	tx, err := e.db.Begin()
	if err != nil {
		return err
	}
	st, _ := tx.Prepare("UPDATE avail SET atype=?, owned=?, avail=?, holds=?, wait=? WHERE book_id=? AND lib_id=? AND rid=?")
	for _, u := range ups {
		st.Exec(u.at, u.owned, u.avail, u.holds, u.wait, u.k.book, lid, u.k.rid)
	}
	st.Close()
	index.SetVersion(tx)
	tx.Exec("UPDATE library SET avail_at=? WHERE id=?", archive.Now(), lid)
	if err := tx.Commit(); err != nil {
		return err
	}
	e.a.LogCrawl(l.Key, "availability", started, len(hist), len(tids), e.od.Requests()-before, true)
	logger.Printf("%s: availability updated for %d/%d titles (%d changed since last time)", l.Name, len(ups), len(tids), changed)
	return nil
}

// remove drops a library from the index (the archive keeps everything).
func (e *env) remove(lid int) error {
	st, err := e.store(true)
	if err != nil {
		return err
	}
	m, err := index.NewMerger(e.db, st, logger)
	if err != nil {
		return err
	}
	res, err := m.Merge(nil, lid)
	if err != nil {
		return err
	}
	e.db.Exec("DELETE FROM library WHERE id=?", lid)
	e.postMerge(e.db)
	logger.Printf("removed; %d works only it held were deleted", res.Removed)
	return nil
}

// rebuild writes a new books.db from the archive alone: listings (latest availability overlaid), archived metadata,
// derive, details and similar. No network.
func (e *env) rebuild(out string) error {
	tmp := out + ".rebuild"
	for _, x := range []string{"", "-wal", "-shm"} {
		os.Remove(tmp + x)
	}
	old := map[string]index.Library{}
	if _, err := os.Stat(out); err == nil {
		if odb, err := index.Open(out); err == nil {
			ls, _ := index.Libraries(odb, "")
			for _, l := range ls {
				old[l.Key] = l
			}
			odb.Close()
		}
	}
	db, err := index.Open(tmp)
	if err != nil {
		return err
	}
	defer db.Close()
	libs, err := e.a.Libraries()
	if err != nil {
		return err
	}
	order := func(k string) int {
		if l, ok := old[k]; ok {
			return l.ID
		}
		return 99
	}
	sortStable(libs, func(a, b archive.Library) bool { return order(a.Key) < order(b.Key) })
	var recs []index.LibRec
	var skipped []string
	for _, l := range libs {
		items, err := e.a.Listings(l.Key)
		if err != nil {
			return err
		}
		if len(items) == 0 {
			skipped = append(skipped, l.Name)
			continue
		}
		live, err := e.a.Availability(l.Key)
		if err != nil {
			return err
		}
		ol := old[l.Key]
		slug := ol.Slug
		if slug == "" {
			slug = index.SlugFor(db, l.Key)
		}
		lid, err := index.EnsureLibrary(db, slug, l.Key, l.Name, ol.Site, l.Home, l.Consortium)
		if err != nil {
			return err
		}
		for _, raw := range items {
			var it overdrive.Item
			if json.Unmarshal(raw, &it) != nil {
				continue
			}
			r, ok := it.ToRecord()
			if !ok {
				continue
			}
			if v, ok := live[r.TitleID]; ok {
				r.Owned, r.Available, r.Holds, r.Wait = v.Owned, v.Avail, v.Holds, v.Wait
				r.AvailabilityType = "normal"
				if v.Always != 0 {
					r.AvailabilityType = "always"
				}
				r.IsAvailable = (v.Avail != nil && *v.Avail > 0) || v.Always != 0
			}
			recs = append(recs, index.LibRec{Lib: lid, R: r})
		}
		db.Exec("UPDATE library SET crawled_at=?, avail_at=? WHERE id=?", nullable(e.a.LastCrawl(l.Key, "full")),
			nullable(e.a.LastCrawl(l.Key, "full", "added", "availability")), lid)
	}
	if len(recs) == 0 {
		return errors.New("the archive has no listings yet: run a full crawl (refresh --all) once after upgrading")
	}
	logger.Printf("rebuild: %d listings from %d libraries", len(recs), len(libs)-len(skipped))
	st, err := e.store(true)
	if err != nil {
		return err
	}
	m, err := index.NewMerger(db, st, logger)
	if err != nil {
		return err
	}
	res, err := m.Merge(recs, -1)
	if err != nil {
		return err
	}
	if err := index.Derive(db, e.a.SeriesMap, logger); err != nil {
		return err
	}
	if err := index.Details(e.ctx, db, e.a, nil, true, logger); err != nil {
		return err
	}
	if err := index.LoadDirectoryFile(db, e.cfg.directory); err != nil {
		logger.Printf("directory: %v", err)
	}
	if err := index.Refit(db, e.cfg.model, logger); err != nil {
		return err
	}
	db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	db.Close()
	for _, x := range []string{"-wal", "-shm"} {
		os.Remove(out + x)
		os.Remove(tmp + x)
	}
	if err := os.Rename(tmp, out); err != nil {
		return err
	}
	msg := fmt.Sprintf("rebuilt %s: %d works", out, res.NewWorks)
	if len(skipped) > 0 {
		msg += "; not in the archive yet (need one full crawl): " + strings.Join(skipped, ", ")
	}
	logger.Print(msg)
	return nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func sortStable[T any](s []T, less func(a, b T) bool) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && less(s[j], s[j-1]); j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// libraryInfo archives a library's /libraries/<key> record once, ever (it places the library in its consortium).
func (e *env) libraryInfo(key string) {
	var n int
	e.a.DB.QueryRow("SELECT count(*) FROM library_info WHERE key=?", key).Scan(&n)
	if n > 0 {
		return
	}
	if body, err := overdrive.LibraryRecord(e.ctx, e.od, key); err == nil {
		e.a.PutLibraryInfo(key, body)
	}
}

// publish keeps the v2 index current: a full export when books or details changed since it was built, else an in-place
// refresh of availability (contract section 8).
func (e *env) publish() error {
	if export.NeedsBuild(e.db, e.cfg.index) {
		return e.export()
	}
	n, err := export.UpdateAvailability(e.db, e.cfg.index)
	if err == nil {
		logger.Printf("publish: availability refreshed in place for %d holdings", n)
	}
	return err
}

// export publishes the v2 index from the working index and the archive (no network).
func (e *env) export() error {
	states, kinds := map[string]string{}, map[string]string{}
	for _, l := range washington {
		states[l[0]], kinds[l[0]] = "WA", "public"
	}
	fullDays, _ := strconv.Atoi(getenv("SIMILAR_FULL_DAYS", "7"))
	_, err := export.Build(export.Options{Src: e.db, Archive: e.a, Out: e.cfg.index, States: states, Kinds: kinds,
		CoverDir: filepath.Join(e.cfg.data, "covers"), SimilarFullDays: fullDays, Generator: generator(), Log: logger})
	return err
}

func generator() string {
	v := "dev"
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 12 {
				v = s.Value[:12]
			}
		}
	}
	return "shelf-crawler " + v
}
