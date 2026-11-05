package main

// The crawler's HTTP API (docs/contract.md section 11): live availability, covers, status and admin jobs, so the web app
// never talks to an upstream itself. `run` serves it next to the schedule; `serve` serves it alone.

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/draw"

	"github.com/fenndev/shelf-crawler/internal/archive"
	"github.com/fenndev/shelf-crawler/internal/export"
	"github.com/fenndev/shelf-crawler/internal/index"
	"github.com/fenndev/shelf-crawler/internal/overdrive"
)

type api struct {
	e     *env
	token string
	start time.Time

	mu        sync.Mutex
	idx       *sql.DB // the published v2 index, read-only
	idxTarget string
	work      *sql.DB // the working index, read-only (cover sources)

	liveMu  sync.Mutex
	live    map[string]liveVal
	liveOut []export.Live // answers not yet written into the indexes (flushLoop)

	coverDir   string
	coverCap   int64
	coverMu    sync.Mutex
	coverBusy  map[int]chan struct{}
	coverSlots chan struct{}
	odImg      *overdrive.Client
	olImg      *overdrive.Client

	jobsMu  sync.Mutex
	jobs    []*apiJob
	nextJob int
	queue   chan *apiJob
	current string // what the scheduler is doing ("" = idle)
}

type liveVal struct {
	at   time.Time
	item map[string]any
}

type apiJob struct {
	ID       int     `json:"id"`
	Kind     string  `json:"kind"`
	Lib      string  `json:"lib"`
	Status   string  `json:"status"`
	Message  *string `json:"message"`
	Created  string  `json:"created"`
	Started  *string `json:"started"`
	Finished *string `json:"finished"`
	key      string
}

const liveTTL = 5 * time.Minute

func newAPI(e *env) (*api, error) {
	work, err := sql.Open("sqlite", "file:"+e.cfg.db+"?mode=ro&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	capMB, _ := strconv.Atoi(getenv("COVER_CACHE_MB", "2048"))
	a := &api{e: e, token: os.Getenv("CRAWLER_TOKEN"), start: time.Now(), work: work, live: map[string]liveVal{},
		coverDir: filepath.Join(e.cfg.data, "covers"), coverCap: int64(capMB) << 20, coverBusy: map[int]chan struct{}{},
		coverSlots: make(chan struct{}, 6), queue: make(chan *apiJob, 100)}
	os.MkdirAll(a.coverDir, 0o755)
	a.odImg = overdrive.NewClient(8, logger).AsInteractive() // OverDrive's image CDN
	a.odImg.Rec = e.od.Rec
	a.olImg = overdrive.NewClient(0.66, logger).AsInteractive() // Open Library: at most ~40 a minute
	a.olImg.Rec = e.od.Rec
	return a, nil
}

// index returns the published v2 index, re-opened when the symlink points at a new generation.
func (a *api) index() (*sql.DB, error) {
	target, err := filepath.EvalSymlinks(a.e.cfg.index)
	if err != nil {
		return nil, errors.New("no published index yet: run `shelf-crawler export`")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.idx != nil && a.idxTarget == target {
		return a.idx, nil
	}
	db, err := sql.Open("sqlite", "file:"+target+"?mode=ro&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	if old := a.idx; old != nil {
		go func() { time.Sleep(time.Minute); old.Close() }() // let in-flight requests finish
	}
	a.idx, a.idxTarget = db, target
	return db, nil
}

func (a *api) routes() *http.ServeMux {
	m := http.NewServeMux()
	m.HandleFunc("GET /v1/status", a.status)
	m.HandleFunc("GET /v1/availability", a.availability)
	m.HandleFunc("GET /v1/covers/{file}", a.cover)
	m.HandleFunc("GET /v1/jobs", a.admin(a.listJobs))
	m.HandleFunc("POST /v1/libraries", a.admin(a.addLibrary))
	m.HandleFunc("POST /v1/libraries/{slug}/{action}", a.admin(a.libraryAction))
	m.HandleFunc("DELETE /v1/libraries/{slug}", a.admin(a.removeLibrary))
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fail(w, 404, "not_found", "no such endpoint") })
	return m
}

// flushLoop writes the live answers collected since the last flush into the working and published indexes
// (LIVE_FLUSH_MINUTES, default 15; 0 = never), in one batch so the web app's caches are not dropped on every page view.
func (a *api) flushLoop(ctx context.Context) {
	mins, _ := strconv.Atoi(getenv("LIVE_FLUSH_MINUTES", "15"))
	if mins <= 0 {
		return
	}
	t := time.NewTicker(time.Duration(mins) * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			a.flushLive()
			return
		case <-t.C:
			a.flushLive()
		}
	}
}

func (a *api) flushLive() {
	a.liveMu.Lock()
	out := a.liveOut
	a.liveOut = nil
	a.liveMu.Unlock()
	if len(out) == 0 {
		return
	}
	n, err := export.ApplyLive(a.e.db, a.e.cfg.index, out)
	if err != nil {
		logger.Printf("api: writing %d live answers into the index: %v", len(out), err)
		return
	}
	logger.Printf("api: %d live answers written into the index (%d holdings updated)", len(out), n)
}

func (a *api) serve(ctx context.Context) error {
	addr := getenv("SERVE_ADDR", ":8080")
	srv := &http.Server{Addr: addr, Handler: a.routes(), ReadHeaderTimeout: 10 * time.Second}
	go a.worker(ctx)
	go a.evictLoop(ctx)
	go a.flushLoop(ctx)
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(c)
	}()
	logger.Printf("api: listening on %s", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	reply(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

func (a *api) admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		got, ok := strings.CutPrefix(auth, "Bearer ")
		if a.token == "" || !ok || subtle.ConstantTimeCompare([]byte(got), []byte(a.token)) != 1 {
			fail(w, 401, "unauthorized", "admin endpoints need Authorization: Bearer <CRAWLER_TOKEN>")
			return
		}
		h(w, r)
	}
}

// ------------------------------------------------------------------ availability

func (a *api) availability(w http.ResponseWriter, r *http.Request) {
	slug := r.URL.Query().Get("lib")
	var titles []string
	for _, t := range strings.Split(r.URL.Query().Get("titles"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			titles = append(titles, t)
		}
	}
	if slug == "" || len(titles) == 0 || len(titles) > 100 {
		fail(w, 400, "bad_request", "give lib=<slug> and titles=<reserve id>,... (at most 100)")
		return
	}
	idx, err := a.index()
	if err != nil {
		fail(w, 503, "unavailable", err.Error())
		return
	}
	var key string
	if idx.QueryRow("SELECT key FROM library WHERE slug=?", slug).Scan(&key) != nil {
		fail(w, 404, "unknown_library", "no library "+slug)
		return
	}
	tidOf := map[string]string{}
	held := map[string]bool{}
	for _, rid := range titles {
		var tid string
		if a.e.a.DB.QueryRow("SELECT coalesce(tid,'') FROM listing WHERE lib=? AND rid=? AND gone IS NULL", key, rid).Scan(&tid) == nil && tid != "" {
			tidOf[rid], held[rid] = tid, true
		}
	}
	now := time.Now()
	items := make([]map[string]any, len(titles))
	var miss []string
	a.liveMu.Lock()
	for i, rid := range titles {
		if !held[rid] {
			items[i] = map[string]any{"title": rid, "error": "not_held"}
			continue
		}
		if v, ok := a.live[key+"|"+tidOf[rid]]; ok && now.Sub(v.at) < liveTTL {
			items[i] = withTitle(v.item, rid)
		} else {
			miss = append(miss, tidOf[rid])
		}
	}
	a.liveMu.Unlock()
	if len(miss) > 0 {
		got, err := overdrive.Availability(r.Context(), a.e.od.AsInteractive(), key, miss)
		if err != nil {
			logger.Printf("api: availability %s: %v", key, err)
			got = nil
		}
		var rows []archive.AvailRow
		at := time.Now().UTC().Format("2006-01-02T15:04:05Z")
		a.liveMu.Lock()
		for _, tid := range miss {
			it, ok := got[tid]
			if !ok {
				continue
			}
			row := availRowFrom(tid, it)
			rows = append(rows, row)
			a.live[key+"|"+tid] = liveVal{now, itemFrom(row, it, at, false)}
			for rid, t := range tidOf {
				if t == tid {
					a.liveOut = append(a.liveOut, export.Live{Lib: key, Rid: rid, At: at, Owned: row.Owned, Avail: row.Avail,
						Holds: row.Holds, Wait: row.Wait, Always: row.Always})
				}
			}
		}
		if len(a.live) > 200000 {
			a.live = map[string]liveVal{}
		}
		a.liveMu.Unlock()
		if len(rows) > 0 {
			a.e.a.PutAvailability(key, rows) // one visitor's lookup serves everyone, and history is kept
		}
		var last map[string]archive.AvailRow
		for i, rid := range titles {
			if items[i] != nil {
				continue
			}
			a.liveMu.Lock()
			v, ok := a.live[key+"|"+tidOf[rid]]
			a.liveMu.Unlock()
			if ok && now.Sub(v.at) < liveTTL {
				items[i] = withTitle(v.item, rid)
				continue
			}
			if last == nil { // upstream failed or the budget is spent: the archive's latest values, marked stale
				last = a.e.a.AvailabilityFor(key, miss)
			}
			if row, ok := last[tidOf[rid]]; ok {
				items[i] = withTitle(itemFrom(row, overdrive.Avail{}, row.At, true), rid)
			} else {
				items[i] = map[string]any{"title": rid, "error": "upstream"}
			}
		}
	}
	w.Header().Set("Cache-Control", "private, max-age=60")
	reply(w, 200, map[string]any{"lib": slug, "items": items})
}

func withTitle(m map[string]any, rid string) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	out["title"] = rid
	return out
}

func availRowFrom(tid string, it overdrive.Avail) archive.AvailRow {
	al := 0
	if it.AvailabilityType == "always" {
		al = 1
	}
	owned := it.Owned
	if it.IsOwned != nil && !*it.IsOwned {
		z := 0
		owned = &z
	}
	v := func(p *int) *int {
		if p == nil {
			z := 0
			return &z
		}
		return p
	}
	return archive.AvailRow{TID: tid, Owned: owned, Avail: v(it.Available), Holds: v(it.Holds), Wait: it.Wait, Always: al}
}

func itemFrom(r archive.AvailRow, it overdrive.Avail, at string, stale bool) map[string]any {
	n := func(p *int) any {
		if p == nil {
			return nil
		}
		return *p
	}
	holdable := r.Always == 0
	return map[string]any{"owned": n(r.Owned), "available": n(r.Avail), "holds": n(r.Holds), "waitDays": n(r.Wait),
		"always": r.Always != 0, "holdable": holdable, "at": at, "stale": stale}
}

// ------------------------------------------------------------------ covers

var sizes = map[string]int{"s": 200, "l": 400}

func (a *api) coverFile(id int, size string) string {
	return filepath.Join(a.coverDir, fmt.Sprintf("%d-%s.jpg", id, size))
}

func (a *api) cover(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(strings.TrimSuffix(r.PathValue("file"), ".webp"), ".jpg")
	i := strings.LastIndexByte(name, '-')
	if i < 0 {
		fail(w, 400, "bad_request", "covers are /v1/covers/<work id>-s.jpg or -l.jpg")
		return
	}
	id, err := strconv.Atoi(name[:i])
	size := name[i+1:]
	if err != nil || sizes[size] == 0 {
		fail(w, 400, "bad_request", "covers are /v1/covers/<work id>-s.jpg or -l.jpg")
		return
	}
	p := a.coverFile(id, size)
	st, err := os.Stat(p)
	if err != nil {
		if a.negative(id) {
			w.Header().Set("Cache-Control", "public, max-age=3600")
			fail(w, 404, "not_found", "no cover")
			return
		}
		done := make(chan struct{})
		go func() { a.resolveCover(id); close(done) }()
		select {
		case <-done:
		case <-time.After(7 * time.Second): // keeps resolving in the background; the page shows the generated cover meanwhile
			w.Header().Set("Cache-Control", "no-store")
			fail(w, 404, "not_found", "cover not resolved yet")
			return
		}
		if st, err = os.Stat(p); err != nil {
			w.Header().Set("Cache-Control", "public, max-age=3600")
			fail(w, 404, "not_found", "no cover")
			return
		}
	}
	etag := fmt.Sprintf(`"c%d-%d"`, st.Size(), st.ModTime().Unix())
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "public, max-age=2592000")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(304)
		return
	}
	b, err := os.ReadFile(p)
	if err != nil {
		fail(w, 404, "not_found", "no cover")
		return
	}
	if time.Since(st.ModTime()) > time.Hour { // recently used, for eviction
		now := time.Now()
		os.Chtimes(p, now, now)
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.Write(b)
}

const negTTL = 14 * 24 * time.Hour

func (a *api) negPath(id int) string { return filepath.Join(a.coverDir, fmt.Sprintf("%d.none", id)) }

func (a *api) negative(id int) bool {
	st, err := os.Stat(a.negPath(id))
	return err == nil && time.Since(st.ModTime()) < negTTL
}

// coverURL is the OverDrive CDN address (the web app's coverUrl): cov is the image bucket, "!" = nested folders.
func coverURL(cov, rid string, size int) string {
	if cov == "" || rid == "" {
		return ""
	}
	nested := strings.HasSuffix(cov, "!")
	bucket := strings.TrimSuffix(cov, "!")
	id := strings.ToUpper(rid)
	dir := ""
	if nested {
		h := strings.ReplaceAll(id, "-", "")
		if len(h) >= 8 {
			dir = h[:3] + "/" + h[3:6] + "/" + h[6:8] + "/"
		}
	}
	return fmt.Sprintf("https://img%d.od-cdn.com/ImageType-%d/%s/%s{%s}IMG%d.JPG", 1+int(rid[0])%3, size, bucket, dir, id, size)
}

// resolveCover runs the chain once per work: OverDrive's CDN, then Open Library by ISBN, else a negative answer.
func (a *api) resolveCover(id int) {
	a.coverMu.Lock()
	if ch, ok := a.coverBusy[id]; ok {
		a.coverMu.Unlock()
		<-ch
		return
	}
	ch := make(chan struct{})
	a.coverBusy[id] = ch
	a.coverMu.Unlock()
	defer func() { a.coverMu.Lock(); delete(a.coverBusy, id); a.coverMu.Unlock(); close(ch) }()
	a.coverSlots <- struct{}{}
	defer func() { <-a.coverSlots }()

	idx, err := a.index()
	if err != nil {
		return
	}
	var rids []string
	rows, err := idx.Query("SELECT rid FROM edition WHERE work_id=? ORDER BY id", id)
	if err != nil {
		return
	}
	for rows.Next() {
		var r string
		rows.Scan(&r)
		rids = append(rids, r)
	}
	rows.Close()
	if len(rids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var img []byte
	transient := false
	for _, rid := range rids { // the cover bucket lives on the working index's book rows
		var cov, crid sql.NullString
		if a.work.QueryRow("SELECT b.cov, b.rid FROM edition e JOIN book b ON b.id=e.book_id WHERE e.rid=? AND b.cov IS NOT NULL", rid).Scan(&cov, &crid) != nil {
			continue
		}
		if u := coverURL(cov.String, crid.String, 400); u != "" {
			b, err := a.odImg.GetURL(ctx, u, 2)
			if err == nil && len(b) >= 1500 { // 1x1 / "no cover" placeholders are a few hundred bytes
				img = b
				break
			}
			if err != nil && !errors.Is(err, overdrive.ErrNotFound) {
				transient = true
			}
		}
	}
	if img == nil {
		var isbns []string
		r2, err := idx.Query("SELECT isbn FROM isbn WHERE work_id=? LIMIT 3", id)
		if err == nil {
			for r2.Next() {
				var s string
				r2.Scan(&s)
				isbns = append(isbns, s)
			}
			r2.Close()
		}
		for _, isbn := range isbns {
			b, err := a.olImg.GetURL(ctx, "https://covers.openlibrary.org/b/isbn/"+isbn+"-L.jpg?default=false", 1)
			if err == nil && len(b) >= 1500 {
				img = b
				break
			}
			if err != nil && !errors.Is(err, overdrive.ErrNotFound) {
				transient = true
			}
		}
	}
	if img == nil {
		if !transient { // a real "no cover anywhere": remember it for two weeks
			os.WriteFile(a.negPath(id), nil, 0o644)
		}
		return
	}
	src, _, err := image.Decode(bytes.NewReader(img))
	if err != nil {
		os.WriteFile(a.negPath(id), nil, 0o644)
		return
	}
	for name, width := range sizes {
		b := src.Bounds()
		out := src
		if b.Dx() > width {
			h := b.Dy() * width / b.Dx()
			dst := image.NewRGBA(image.Rect(0, 0, width, h))
			draw.CatmullRom.Scale(dst, dst.Bounds(), src, b, draw.Over, nil)
			out = dst
		}
		var buf bytes.Buffer
		q := 82
		if name == "s" {
			q = 76
		}
		if jpeg.Encode(&buf, out, &jpeg.Options{Quality: q}) == nil {
			p := a.coverFile(id, name)
			tmp := p + ".tmp"
			if os.WriteFile(tmp, buf.Bytes(), 0o644) == nil {
				os.Rename(tmp, p)
			}
		}
	}
}

// evictLoop keeps the cover cache under COVER_CACHE_MB (least recently used first). The cache is disposable.
func (a *api) evictLoop(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		a.evict()
		select {
		case <-t.C:
		case <-ctx.Done():
			return
		}
	}
}

func (a *api) evict() {
	ents, err := os.ReadDir(a.coverDir)
	if err != nil {
		return
	}
	type f struct {
		p    string
		size int64
		t    time.Time
	}
	var fs []f
	var total int64
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && strings.HasSuffix(e.Name(), ".jpg") {
			fs = append(fs, f{filepath.Join(a.coverDir, e.Name()), fi.Size(), fi.ModTime()})
			total += fi.Size()
		}
	}
	if total <= a.coverCap {
		return
	}
	sort.Slice(fs, func(i, j int) bool { return fs[i].t.Before(fs[j].t) })
	for _, x := range fs {
		if total <= a.coverCap*9/10 {
			break
		}
		if os.Remove(x.p) == nil {
			total -= x.size
		}
	}
}

// ------------------------------------------------------------------ status

func (a *api) status(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"generator": generator(), "uptime_s": int(time.Since(a.start).Seconds())}
	if idx, err := a.index(); err == nil {
		ix := map[string]any{}
		rows, _ := idx.Query("SELECT k, v FROM meta WHERE k IN ('schema_version','built_at','version','n_works','n_libraries','archive_hwm')")
		for rows != nil && rows.Next() {
			var k, v string
			rows.Scan(&k, &v)
			ix[k] = v
		}
		if rows != nil {
			rows.Close()
		}
		out["index"] = ix
		cov := map[string]any{}
		var known, indexed, holdings, fresh24, fresh7 int
		idx.QueryRow("SELECT count(*), coalesce(sum(indexed),0) FROM library").Scan(&known, &indexed)
		idx.QueryRow("SELECT count(*) FROM holding").Scan(&holdings)
		idx.QueryRow("SELECT count(*) FROM holding WHERE avail_at >= strftime('%Y-%m-%dT%H:%M:%SZ','now','-1 day')").Scan(&fresh24)
		idx.QueryRow("SELECT count(*) FROM holding WHERE avail_at >= strftime('%Y-%m-%dT%H:%M:%SZ','now','-7 days')").Scan(&fresh7)
		cov["libraries_known"], cov["libraries_indexed"], cov["holdings"] = known, indexed, holdings
		if holdings > 0 {
			cov["avail_fresh_24h"] = float64(fresh24) / float64(holdings)
			cov["avail_fresh_7d"] = float64(fresh7) / float64(holdings)
		}
		out["coverage"] = cov
	} else {
		out["index"] = map[string]any{"error": err.Error()}
	}
	if b, ok := a.e.od.Rec.(*archive.Budget); ok {
		day := time.Now().UTC().Format("2006-01-02")
		out["budget"] = map[string]any{"day": day, "cap": b.Cap, "used": b.Used(), "by_host": a.e.a.UsageByHost(day)}
	}
	crawls := a.e.a.RecentCrawls(20)
	if crawls == nil {
		crawls = []archive.CrawlRow{}
	}
	out["crawls"] = crawls
	a.jobsMu.Lock()
	jobs := append([]*apiJob(nil), a.jobs...)
	cur := a.current
	a.jobsMu.Unlock()
	if len(jobs) > 12 {
		jobs = jobs[len(jobs)-12:]
	}
	if jobs == nil {
		jobs = []*apiJob{}
	}
	out["jobs"] = jobs
	out["current"] = cur
	reply(w, 200, out)
}

// setCurrent records what the scheduler is doing, for /v1/status.
func (a *api) setCurrent(s string) {
	if a == nil {
		return
	}
	a.jobsMu.Lock()
	a.current = s
	a.jobsMu.Unlock()
}

// ------------------------------------------------------------------ admin jobs

func (a *api) enqueue(kind, slug, key string) *apiJob {
	a.jobsMu.Lock()
	defer a.jobsMu.Unlock()
	a.nextJob++
	j := &apiJob{ID: a.nextJob, Kind: kind, Lib: slug, Status: "queued", Created: archive.Now(), key: key}
	a.jobs = append(a.jobs, j)
	if len(a.jobs) > 100 {
		a.jobs = a.jobs[len(a.jobs)-100:]
	}
	a.queue <- j
	return j
}

func (a *api) busy(slug string) bool {
	a.jobsMu.Lock()
	defer a.jobsMu.Unlock()
	for _, j := range a.jobs {
		if j.Lib == slug && (j.Status == "queued" || j.Status == "running") {
			return true
		}
	}
	return false
}

func (a *api) listJobs(w http.ResponseWriter, r *http.Request) {
	a.jobsMu.Lock()
	defer a.jobsMu.Unlock()
	jobs := a.jobs
	if jobs == nil {
		jobs = []*apiJob{}
	}
	reply(w, 200, map[string]any{"jobs": jobs})
}

func (a *api) addLibrary(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key string `json:"key"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body) != nil || !validKey(body.Key) {
		fail(w, 400, "bad_request", `send {"key": "<OverDrive library key>"}`)
		return
	}
	if a.busy(body.Key) {
		fail(w, 409, "busy", "a job for this library is already queued or running")
		return
	}
	reply(w, 202, a.enqueue("add", body.Key, body.Key))
}

func validKey(k string) bool {
	if k == "" || len(k) > 80 {
		return false
	}
	for _, c := range k {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func (a *api) libraryAction(w http.ResponseWriter, r *http.Request) {
	slug, action := r.PathValue("slug"), r.PathValue("action")
	if action != "refresh" && action != "update" {
		fail(w, 404, "not_found", "actions are refresh and update")
		return
	}
	libs, _ := index.Libraries(a.e.db, "WHERE slug=?", slug)
	if len(libs) == 0 {
		fail(w, 404, "unknown_library", "no indexed library "+slug)
		return
	}
	if a.busy(slug) {
		fail(w, 409, "busy", "a job for this library is already queued or running")
		return
	}
	reply(w, 202, a.enqueue(action, slug, libs[0].Key))
}

func (a *api) removeLibrary(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	libs, _ := index.Libraries(a.e.db, "WHERE slug=?", slug)
	if len(libs) == 0 {
		fail(w, 404, "unknown_library", "no indexed library "+slug)
		return
	}
	reply(w, 202, a.enqueue("remove", slug, libs[0].Key))
}

// worker runs admin jobs one at a time, under the same lock as the schedule, then publishes a new index.
func (a *api) worker(ctx context.Context) {
	for {
		var j *apiJob
		select {
		case j = <-a.queue:
		case <-ctx.Done():
			return
		}
		set := func(f func()) { a.jobsMu.Lock(); f(); a.jobsMu.Unlock() }
		set(func() { j.Status = "running"; s := archive.Now(); j.Started = &s })
		f := lockWait(a.e.cfg.data)
		err := a.runJob(j)
		if err == nil {
			err = a.e.publish()
		}
		f.Close()
		set(func() {
			s := archive.Now()
			j.Finished = &s
			if err != nil {
				j.Status = "error"
				m := "The job failed: " + trunc(cleanMessage(err.Error()), 200)
				j.Message = &m
			} else {
				j.Status = "done"
			}
		})
	}
}

func (a *api) runJob(j *apiJob) error {
	e := a.e
	switch j.Kind {
	case "add":
		l, err := e.resolve(j.key, "", 1)
		if err != nil {
			return err
		}
		return e.add(l)
	case "refresh", "update", "remove":
		libs, _ := index.Libraries(e.db, "WHERE key=?", j.key)
		if len(libs) == 0 {
			return fmt.Errorf("library %s is no longer indexed", j.Lib)
		}
		switch j.Kind {
		case "refresh":
			return e.crawl(libs[0].ID, "full", 0, true)
		case "update":
			if err := e.update(libs[0].ID); err != nil {
				return err
			}
			return e.availability(libs[0].ID)
		default:
			return e.remove(libs[0].ID)
		}
	}
	return fmt.Errorf("unknown job %s", j.Kind)
}

var reAbsPath = regexp.MustCompile(`(?:/[A-Za-z0-9._-]+){2,}`)

// cleanMessage keeps file paths out of messages the API shows (contract section 11.1).
func cleanMessage(m string) string { return reAbsPath.ReplaceAllString(m, "<path>") }
