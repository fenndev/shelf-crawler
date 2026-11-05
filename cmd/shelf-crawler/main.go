// shelf-crawler crawls library ebook catalogues, keeps every response in a permanent archive (data/archive.db) and builds
// the search index the Shelf web app reads (data/books.db).
//
//	shelf-crawler find "sno isle"                 search Libby's library directory by name, verify candidates live
//	shelf-crawler add --key snoisle               add a library and crawl it   (or: add "Sno-Isle Libraries" [--pick N])
//	shelf-crawler seed [--dry-run]                add + crawl every library in the built-in list that isn't indexed yet
//	shelf-crawler update <slug> | --all           titles added since the last crawl (a few requests); daily
//	shelf-crawler availability <slug> | --all     copies / holds for known titles (bulk API, 250 per request); daily
//	shelf-crawler refresh <slug> | --all          full re-crawl, also finds withdrawn titles; monthly
//	shelf-crawler remove <slug>
//	shelf-crawler details                         reading levels (OverDrive) + page counts (Open Library), never asked twice
//	shelf-crawler similar                         refit the similar-books model on every work
//	shelf-crawler rebuild [--out PATH]            rebuild books.db from the archive with no network at all, then export
//	shelf-crawler registry FILE                   import the national library list (locations, types; see internal/registry)
//	shelf-crawler export                          publish the v2 index (docs/contract.md) from books.db + the archive, no network
//	shelf-crawler directory                       re-download Libby's library directory (~550 requests)
//	shelf-crawler consortia [--apply]             compare consortium members with their shared collection; --apply crawls
//	                                              members with titles of their own and stops crawling the rest
//	shelf-crawler list
//	shelf-crawler serve                           the HTTP API only (docs/contract.md section 11); `run` also serves it
//	shelf-crawler run                             seed if empty, then the daily schedule (scheduler.go) and the HTTP API
//
// Environment: SHELF_DATA (data directory, default ./data), EBOOKS_DB (working index, v1), SHELF_INDEX (published v2 index,
// default $SHELF_DATA/index/books.db), SHELF_ARCHIVE, CRAWL_RPS (default 2),
// SEED_KEYS (for run; comma-separated keys or "all"; default tacoma,everett,anytime), RUN_AT (daily time, default 03:30),
// MEMBER_CHECK_DAYS (how often run re-checks consortium members, default 7), CRAWL_STATES ("" = only SEED_KEYS and what an
// admin adds; "WA,OR"; "all"), CRAWL_KINDS (default public,consortium), REFRESH_DAYS (rolling full re-crawls, default 30), DAILY_REQUESTS (upstream request budget per
// day, default 100000; 0 = none), SERVE_ADDR (HTTP API for run/serve, default :8080), CRAWLER_TOKEN (enables admin endpoints).
package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fenndev/shelf-crawler/internal/archive"
	"github.com/fenndev/shelf-crawler/internal/index"
	"github.com/fenndev/shelf-crawler/internal/overdrive"
	"github.com/fenndev/shelf-crawler/internal/registry"
)

var logger = log.New(os.Stdout, "", log.LstdFlags)

type config struct {
	data, db, archive, model, directory, index string
	rps                                        float64
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func loadConfig() config {
	data := getenv("SHELF_DATA", "data")
	rps, _ := strconv.ParseFloat(getenv("CRAWL_RPS", "2"), 64)
	return config{data: data, db: getenv("EBOOKS_DB", filepath.Join(data, "books.db")), archive: getenv("SHELF_ARCHIVE", filepath.Join(data, "archive.db")),
		model: filepath.Join(data, "similar_model.gob"), directory: filepath.Join(data, "directory.json"), rps: rps,
		index: getenv("SHELF_INDEX", filepath.Join(data, "index", "books.db"))}
}

// lock: one writer at a time (crawls, details, rebuild).
func lock(dir string) *os.File {
	os.MkdirAll(dir, 0o755)
	f, err := os.OpenFile(filepath.Join(dir, "crawl.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		logger.Fatal(err)
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		logger.Fatal("another crawl is running")
	}
	return f
}

// lockWait is lock for the daemon and API jobs: it waits for a running one-off command instead of exiting.
func lockWait(dir string) *os.File {
	os.MkdirAll(dir, 0o755)
	f, err := os.OpenFile(filepath.Join(dir, "crawl.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		logger.Fatal(err)
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	return f
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: shelf-crawler find|add|seed|update|availability|refresh|remove|details|similar|rebuild|registry|survey|export|directory|consortia|list|serve|run [args]")
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd, args := os.Args[1], os.Args[2:]
	cfg := loadConfig()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	all := fs.Bool("all", false, "every indexed library")
	key := fs.String("key", "", "OverDrive library key")
	pick := fs.Int("pick", 1, "which candidate to add")
	dry := fs.Bool("dry-run", false, "only show what would be added")
	apply := fs.Bool("apply", false, "consortia: crawl or stop crawling members as the check says")
	out := fs.String("out", cfg.db, "output path")
	var states, kinds *string
	var refresh *bool
	if cmd == "survey" {
		states = fs.String("states", "all", "survey states (comma-separated or all)")
		kinds = fs.String("kinds", "all", "survey kinds (comma-separated or all)")
		refresh = fs.Bool("refresh", false, "refresh cached collection counts")
	}
	fs.Parse(reorder(args))
	pos := fs.Args()

	a, err := archive.Open(cfg.archive, cfg.data, logger)
	if err != nil {
		logger.Fatal(err)
	}
	defer a.Close()
	od := overdrive.NewClient(cfg.rps, logger)
	capN, _ := strconv.Atoi(getenv("DAILY_REQUESTS", "100000"))
	od.Rec = a.NewBudget(capN, 0.1) // the last 10% is kept for visitors' live lookups
	e := &env{ctx: ctx, a: a, od: od, cfg: cfg}
	if cmd == "survey" {
		defer lock(cfg.data).Close()
		check(e.survey(*states, *kinds, *refresh))
		return
	}
	if cmd == "rebuild" {
		defer lock(cfg.data).Close()
		check(e.rebuild(*out))
		db, err := index.Open(*out)
		check(err)
		defer db.Close()
		e.db = db
		check(e.export())
		return
	}
	db, err := index.Open(cfg.db)
	if err != nil {
		logger.Fatal(err)
	}
	defer db.Close()
	e.db = db

	switch cmd {
	case "find":
		if len(pos) == 0 {
			usage()
		}
		cands, err := e.candidates(strings.Join(pos, " "))
		check(err)
		show(cands)
	case "list":
		rows, err := db.Query("SELECT slug, key, n_titles, coalesce(status,''), coalesce(crawled_at,''), name FROM library ORDER BY id")
		check(err)
		for rows.Next() {
			var slug, k, st, at, name string
			var n int
			rows.Scan(&slug, &k, &n, &st, &at, &name)
			fmt.Printf("%-20s%-20s%8d %-9s %-21s%s\n", slug, k, n, st, at, name)
		}
		rows.Close()
	case "directory":
		entries, err := overdrive.Directory(ctx, e.od, func(d, t int) {
			if d%50 == 0 {
				logger.Printf("directory page %d / %d", d, t)
			}
		})
		check(err)
		check(index.SaveDirectory(db, cfg.directory, entries))
		logger.Printf("%d libraries", len(entries))
	case "details":
		defer lock(cfg.data).Close()
		check(index.Details(ctx, db, a, e.od, false, logger))
	case "similar":
		defer lock(cfg.data).Close()
		check(index.Refit(db, cfg.model, logger))
	case "consortia":
		defer lock(cfg.data).Close()
		check(e.consortia(*apply))
	case "registry":
		if len(pos) == 0 {
			usage()
		}
		check(importRegistry(a, pos[0]))
	case "export":
		defer lock(cfg.data).Close()
		check(e.export())
	case "add":
		defer lock(cfg.data).Close()
		lib, err := e.resolve(*key, strings.Join(pos, " "), *pick)
		check(err)
		check(e.add(lib))
	case "seed":
		defer lock(cfg.data).Close()
		check(e.seed(washington, *dry))
	case "update", "availability", "refresh":
		defer lock(cfg.data).Close()
		check(e.each(cmd, pos, *all))
	case "remove":
		defer lock(cfg.data).Close()
		if len(pos) == 0 {
			usage()
		}
		libs, _ := index.Libraries(db, "WHERE slug=?", pos[0])
		if len(libs) == 0 {
			logger.Fatal("unknown slug; try `shelf-crawler list`")
		}
		check(e.remove(libs[0].ID))
	case "serve":
		ap, err := newAPI(e)
		check(err)
		check(ap.serve(ctx))
	case "run":
		ap, err := newAPI(e)
		check(err)
		e.api = ap
		go func() {
			if err := ap.serve(ctx); err != nil {
				logger.Printf("api: %v", err)
			}
		}()
		e.run()
	default:
		usage()
	}
}

// reorder lets flags follow positional arguments ("update kcls --all" as well as "update --all").
func reorder(args []string) []string {
	var flags, rest []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flags = append(flags, args[i])
			if !strings.Contains(args[i], "=") && i+1 < len(args) && needsValue(args[i]) {
				flags = append(flags, args[i+1])
				i++
			}
		} else {
			rest = append(rest, args[i])
		}
	}
	return append(flags, rest...)
}

func needsValue(f string) bool {
	f = strings.TrimLeft(f, "-")
	return f == "key" || f == "pick" || f == "out" || f == "states" || f == "kinds"
}

func check(err error) {
	if err != nil {
		logger.Fatal(err)
	}
}

// each runs a per-library job on one slug or on every library; failures are reported at the end.
func (e *env) each(cmd string, pos []string, all bool) error {
	where, args := "", []any{}
	if !all {
		if len(pos) == 0 {
			return errors.New("give a slug or --all")
		}
		where, args = "WHERE slug=?", []any{pos[0]}
	}
	libs, err := index.Libraries(e.db, where, args...)
	if err != nil {
		return err
	}
	if len(libs) == 0 {
		return errors.New("unknown slug; try `shelf-crawler list`")
	}
	var bad []string
	for _, l := range libs {
		var err error
		switch cmd {
		case "update":
			err = e.update(l.ID)
		case "availability":
			err = e.availability(l.ID)
		case "refresh":
			err = e.crawl(l.ID, "full", 0, true)
		}
		if errors.Is(err, overdrive.ErrBudget) {
			logger.Printf("%s: %v; the rest waits for tomorrow's budget", l.Name, err)
			return nil
		}
		if err != nil {
			logger.Printf("%s: %v", l.Name, err)
			bad = append(bad, l.Slug)
		}
		if e.ctx.Err() != nil {
			return e.ctx.Err()
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("failed: %s", strings.Join(bad, ", "))
	}
	return nil
}

// ------------------------------------------------------------------ adding libraries

type lib struct {
	key, name, home string
	consortium      bool
}

func (e *env) candidates(name string) ([]index.Candidate, error) {
	var n int
	e.db.QueryRow("SELECT count(*) FROM library_directory").Scan(&n)
	if n == 0 {
		if err := index.LoadDirectoryFile(e.db, e.cfg.directory); err != nil {
			return nil, err
		}
		if e.db.QueryRow("SELECT count(*) FROM library_directory").Scan(&n); n == 0 {
			logger.Print("library directory empty - downloading (one-time, ~5 min)...")
			entries, err := overdrive.Directory(e.ctx, e.od, nil)
			if err != nil {
				return nil, err
			}
			if err := index.SaveDirectory(e.db, e.cfg.directory, entries); err != nil {
				return nil, err
			}
		}
	}
	return index.FindLibraries(e.db, name, 5)
}

func show(cands []index.Candidate) {
	for i, c := range cands {
		fmt.Printf("  [%d] %s  (key: %s%s)\n", i+1, c.Name, c.Key, map[bool]string{true: ", consortium"}[c.Consortium])
	}
}

// resolve a key (verified live) or a name (best verified directory match).
func (e *env) resolve(key, name string, pick int) (lib, error) {
	if key != "" {
		v := overdrive.Verify(e.ctx, e.od, key)
		if !v.OK {
			if strings.Contains(v.Err, overdrive.ErrBudget.Error()) {
				return lib{}, fmt.Errorf("library %q not checked: %w", key, overdrive.ErrBudget)
			}
			return lib{}, fmt.Errorf("library %q not found on OverDrive: %s", key, v.Err)
		}
		e.a.PutLibraryInfo(key, v.Raw)
		return lib{key, v.Name, v.Home, v.Consortium}, nil
	}
	if name == "" {
		return lib{}, errors.New("give --key or a library name")
	}
	cands, err := e.candidates(name)
	if err != nil {
		return lib{}, err
	}
	var ok []lib
	for _, c := range cands {
		if v := overdrive.Verify(e.ctx, e.od, c.Key); v.OK {
			e.a.PutLibraryInfo(c.Key, v.Raw)
			ebooks := "?"
			if v.Ebooks != nil {
				ebooks = strconv.Itoa(*v.Ebooks)
			}
			fmt.Printf("  [%d] %s  (key: %s) - %s ebooks\n", len(ok)+1, v.Name, c.Key, ebooks)
			ok = append(ok, lib{c.Key, v.Name, c.Home, c.Consortium})
		}
	}
	if pick < 1 || pick > len(ok) {
		return lib{}, errors.New("library not found or failed live verification")
	}
	return ok[pick-1], nil
}

func (e *env) add(l lib) error {
	var id int
	if e.db.QueryRow("SELECT id FROM library WHERE key=?", l.key).Scan(&id) == nil {
		logger.Printf("%s is already indexed; use refresh", l.name)
		return nil
	}
	if skip, err := e.memberGate(l); err != nil {
		return err
	} else if skip {
		return nil
	}
	lid, err := index.EnsureLibrary(e.db, index.SlugFor(e.db, l.key), l.key, l.name, "", l.home, l.consortium)
	if err != nil {
		return err
	}
	return e.crawl(lid, "full", 0, false)
}

func (e *env) seed(list [][2]string, dry bool) error {
	var failed []string
	for _, kn := range list {
		var id int
		if e.db.QueryRow("SELECT id FROM library WHERE key=?", kn[0]).Scan(&id) == nil {
			continue // already indexed: nothing to ask
		}
		logger.Printf("== %s", kn[1])
		l, err := e.resolve(kn[0], "", 1)
		if err != nil {
			logger.Printf("   %v", err)
			failed = append(failed, kn[1])
			continue
		}
		if dry {
			logger.Printf("   -> %s: %s", l.key, l.name)
			continue
		}
		if err := e.add(l); err != nil {
			logger.Printf("   %v", err)
			failed = append(failed, kn[1])
		}
		if e.ctx.Err() != nil {
			return e.ctx.Err()
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("failed: %s", strings.Join(failed, ", "))
	}
	return nil
}

// ------------------------------------------------------------------ daemon

// run: seed the index when it is empty (SEED_KEYS), then every day at RUN_AT the schedule in scheduler.go (new titles, new
// libraries in CRAWL_STATES, availability, rolling full re-crawls, details, consortium checks, export), within the budget.
func (e *env) run() {
	keys := strings.Split(getenv("SEED_KEYS", "tacoma,everett,anytime"), ",")
	var list [][2]string
	if len(keys) == 1 && keys[0] == "all" {
		list = washington
	} else {
		for _, k := range keys {
			if k = strings.TrimSpace(k); k != "" {
				list = append(list, [2]string{k, k})
			}
		}
	}
	job := func(name string, fn func() error) {
		f := lockWait(e.cfg.data)
		defer f.Close()
		e.api.setCurrent(name)
		defer e.api.setCurrent("")
		if err := fn(); err != nil {
			logger.Printf("%s: %v", name, err)
		}
	}
	e.defaultRegistry()
	job("seed", func() error { return e.seed(list, false) }) // already-indexed keys are skipped
	e.daily(job)                                             // then today's schedule right away (it stays within the budget)
	at := getenv("RUN_AT", "03:30")
	for {
		next := nextRun(time.Now(), at)
		logger.Printf("next run at %s", next.Format(time.RFC3339))
		select {
		case <-time.After(time.Until(next)):
		case <-e.ctx.Done():
			return
		}
		e.daily(job)
	}
}

func nextRun(now time.Time, at string) time.Time {
	t, err := time.Parse("15:04", at)
	if err != nil {
		t, _ = time.Parse("15:04", "03:30")
	}
	next := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
	if !next.After(now) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

// importRegistry stores the national library list (plain or gzipped JSON) in the archive.
func importRegistry(a *archive.Archive, path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if strings.HasSuffix(path, ".gz") {
		z, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return err
		}
		if b, err = io.ReadAll(z); err != nil {
			return err
		}
	}
	entries, err := registry.Parse(b)
	if err != nil {
		return err
	}
	if err := a.PutRegistry(b); err != nil {
		return err
	}
	own := 0
	for _, x := range entries {
		if x.Own() {
			own++
		}
	}
	logger.Printf("registry: %d libraries imported from %s (%d OverDrive sites with their own collection)", len(entries), path, own)
	return nil
}

// defaultRegistry: the list shipped with the crawler (REGISTRY_FILE overrides), imported when the archive has none.
func (e *env) defaultRegistry() {
	if e.a.Registry() != nil {
		return
	}
	p := getenv("REGISTRY_FILE", "/registry/us-ebook-libraries.json.gz")
	if _, err := os.Stat(p); err != nil {
		p = filepath.Join("registry", "us-ebook-libraries.json.gz")
	}
	if _, err := os.Stat(p); err == nil {
		if err := importRegistry(e.a, p); err != nil {
			logger.Printf("registry: %v", err)
		}
	}
}
