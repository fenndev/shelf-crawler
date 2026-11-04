package main

import (
	"database/sql"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fenndev/shelf-crawler/internal/archive"
	"github.com/fenndev/shelf-crawler/internal/index"
	"github.com/fenndev/shelf-crawler/internal/overdrive"
	"github.com/fenndev/shelf-crawler/internal/registry"
)

// The daily schedule spends the request budget (DAILY_REQUESTS) in priority order, each step stopping at its share:
//
//  1. titles added since the last crawl, at every indexed library (a few requests each)       up to 40% of the budget
//  2. libraries in scope that are not indexed yet (a full crawl each; see CRAWL_STATES)         up to 60%
//  3. availability, the libraries whose availability is oldest first                           up to 80%
//  4. rolling full re-crawls (withdrawn titles), libraries not fully crawled for REFRESH_DAYS   up to 90%
//
// The last 10% is kept for visitors' live lookups. A crawl cut off by the budget resumes from its page cache the next day.
// Consortium members are re-checked every MEMBER_CHECK_DAYS, and every day ends with a new export.

// scope: which registry libraries the crawler adds by itself. CRAWL_STATES is "" (none: only SEED_KEYS and libraries an
// admin adds), a list of postal codes ("WA,OR"), or "all". CRAWL_KINDS defaults to public libraries and consortia.
func (e *env) scopeKeys() []string {
	states := strings.ToUpper(strings.TrimSpace(getenv("CRAWL_STATES", "")))
	if states == "" {
		return nil
	}
	want := map[string]bool{}
	for _, s := range strings.Split(states, ",") {
		want[strings.TrimSpace(s)] = true
	}
	kinds := map[string]bool{}
	for _, k := range strings.Split(getenv("CRAWL_KINDS", "public,consortium"), ",") {
		kinds[strings.TrimSpace(k)] = true
	}
	b := e.a.Registry()
	if b == nil {
		logger.Print("schedule: CRAWL_STATES is set but no library registry is imported")
		return nil
	}
	entries, err := registry.Parse(b)
	if err != nil {
		logger.Printf("schedule: registry: %v", err)
		return nil
	}
	var out []string
	for _, x := range entries {
		if x.Own() && (want["ALL"] || want[x.Str(x.State)]) && kinds[x.Kind()] {
			out = append(out, x.Key)
		}
	}
	sort.Strings(out)
	return out
}

// budgetLeft: is today's use below this share of the budget? (No budget: always.)
func (e *env) budgetLeft(share float64) bool {
	b, ok := e.od.Rec.(*archive.Budget)
	if !ok || b.Cap <= 0 {
		return true
	}
	return float64(b.Used()) < share*float64(b.Cap)
}

type libState struct {
	index.Library
	availAt string
}

func (e *env) libStates() ([]libState, error) {
	libs, err := index.Libraries(e.db, "")
	if err != nil {
		return nil, err
	}
	out := make([]libState, len(libs))
	for i, l := range libs {
		out[i].Library = l
		var a sql.NullString
		e.db.QueryRow("SELECT avail_at FROM library WHERE id=?", l.ID).Scan(&a)
		out[i].availAt = a.String
	}
	return out, nil
}

func parseAt(s string) time.Time {
	t, _ := time.Parse("2006-01-02T15:04:05Z", s)
	return t
}

// stop reports whether a job error ends today's work (budget spent, or shutting down).
func (e *env) stop(name string, err error) bool {
	if err == nil {
		return e.ctx.Err() != nil
	}
	if errors.Is(err, overdrive.ErrBudget) {
		logger.Printf("schedule: %s: budget spent for today", name)
		return true
	}
	logger.Printf("schedule: %s: %v", name, err)
	return e.ctx.Err() != nil
}

// daily runs one day's schedule. Each job holds the crawl lock (job), so admin jobs and one-off commands interleave safely.
func (e *env) daily(job func(string, func() error)) {
	refreshDays, _ := strconv.Atoi(getenv("REFRESH_DAYS", "30"))
	if refreshDays <= 0 {
		refreshDays = 30
	}
	// 1. titles added since the last crawl
	if libs, err := e.libStates(); err == nil {
		for _, l := range libs {
			if !e.budgetLeft(0.4) {
				logger.Print("schedule: update share of the budget spent; the rest tomorrow")
				break
			}
			var err error
			job("update "+l.Slug, func() error { err = e.update(l.ID); return err })
			if e.stop("update "+l.Slug, err) {
				return
			}
		}
	}
	// 2. libraries in scope that are not indexed yet
	have := map[string]bool{}
	if libs, err := e.libStates(); err == nil {
		for _, l := range libs {
			have[l.Key] = true
		}
	}
	added := 0
	for _, key := range e.scopeKeys() {
		if have[key] || e.skipped(key) {
			continue
		}
		if !e.budgetLeft(0.6) {
			logger.Print("schedule: new-library share of the budget spent; more tomorrow")
			break
		}
		var err error
		job("add "+key, func() error {
			l, rerr := e.resolve(key, "", 1)
			if rerr != nil {
				e.a.SetFlag("skip:"+key, archive.Now()) // not on OverDrive any more: don't ask again for a month
				return rerr
			}
			err = e.add(l)
			return err
		})
		if e.stop("add "+key, err) {
			break
		}
		added++
	}
	if added > 0 {
		logger.Printf("schedule: %d libraries added today", added)
	}
	// 3. availability, stalest first
	if libs, err := e.libStates(); err == nil {
		sort.SliceStable(libs, func(i, j int) bool { return parseAt(libs[i].availAt).Before(parseAt(libs[j].availAt)) })
		for _, l := range libs {
			if time.Since(parseAt(l.availAt)) < 20*time.Hour {
				continue
			}
			if !e.budgetLeft(0.8) {
				logger.Print("schedule: availability share of the budget spent; the stalest libraries go first tomorrow")
				break
			}
			var err error
			job("availability "+l.Slug, func() error { err = e.availability(l.ID); return err })
			if e.stop("availability "+l.Slug, err) {
				break
			}
		}
	}
	// 4. rolling full re-crawls
	if libs, err := e.libStates(); err == nil {
		sort.SliceStable(libs, func(i, j int) bool {
			return parseAt(e.a.LastCrawl(libs[i].Key, "full")).Before(parseAt(e.a.LastCrawl(libs[j].Key, "full")))
		})
		for _, l := range libs {
			if time.Since(parseAt(e.a.LastCrawl(l.Key, "full"))) < time.Duration(refreshDays)*24*time.Hour {
				continue
			}
			if !e.budgetLeft(0.9) {
				break
			}
			var err error
			job("refresh "+l.Slug, func() error { err = e.crawl(l.ID, "full", 0, true); return err })
			if e.stop("refresh "+l.Slug, err) {
				break
			}
		}
	}
	job("details", func() error { return index.Details(e.ctx, e.db, e.a, e.od, false, logger) })
	if e.memberCheckDue() {
		job("consortia", func() error { return e.consortia(true) })
	}
	job("publish", e.publish)
}

// skipped: a scope key that failed to resolve in the last 30 days.
func (e *env) skipped(key string) bool {
	var v string
	if e.a.DB.QueryRow("SELECT v FROM meta WHERE k=?", "skip:"+key).Scan(&v) != nil {
		return false
	}
	return time.Since(parseAt(v)) < 30*24*time.Hour
}
