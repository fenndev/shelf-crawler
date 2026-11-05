package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/fenndev/shelf-crawler/internal/archive"
	"github.com/fenndev/shelf-crawler/internal/overdrive"
	"github.com/fenndev/shelf-crawler/internal/registry"
)

// surveyRecorder keeps the normal budget/log while enforcing a lifetime run cap
// and one HTTP attempt per collection (including failed requests; no retries).
type surveyRecorder struct {
	base      overdrive.Recorder
	used      int
	attempted bool
}

var errSurveyAttempt = errors.New("collection already attempted in this survey")

func (r *surveyRecorder) Allow(host string, interactive bool) error {
	if r.used >= 1500 {
		return overdrive.ErrBudget
	}
	if r.attempted {
		return errSurveyAttempt
	}
	if r.base != nil {
		if err := r.base.Allow(host, interactive); err != nil {
			return err
		}
	}
	r.attempted = true
	return nil
}
func (r *surveyRecorder) Record(host, endpoint string, status, bytes int, ms int64) {
	r.used++
	if r.base != nil {
		r.base.Record(host, endpoint, status, bytes, ms)
	}
}

type surveyItem struct {
	entry registry.Entry
	size  archive.CollectionSize
}
type surveyTotals struct{ collections, ebooks, zeros int }

func surveyDue(row archive.CollectionSize, known, refresh bool, now time.Time) bool {
	at, err := time.Parse(time.RFC3339, row.At)
	return refresh || !known || err != nil || !at.After(now.Add(-30*24*time.Hour))
}
func surveyEntries(entries []registry.Entry, states, kinds string) []registry.Entry {
	set := func(s string) map[string]bool {
		m := map[string]bool{}
		for _, v := range strings.Split(strings.ToLower(s), ",") {
			m[strings.TrimSpace(v)] = true
		}
		return m
	}
	ss, ks := set(states), set(kinds)
	seen := map[string]bool{}
	var out []registry.Entry
	for _, e := range entries {
		if !e.Own() || seen[e.Key] || !(ss["all"] || ss[strings.ToLower(e.Str(e.State))]) || !(ks["all"] || ks[e.Kind()]) {
			continue
		}
		seen[e.Key] = true
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func collectSurvey(ctx context.Context, entries []registry.Entry, latest map[string]archive.CollectionSize, refresh bool, now time.Time,
	count func(context.Context, string) (int, error), put func(archive.CollectionSize) error, out io.Writer) ([]surveyItem, error) {
	var items []surveyItem
	for _, e := range entries {
		row, known := latest[e.Key]
		if surveyDue(row, known, refresh, now) {
			n, err := count(ctx, e.Key)
			if ctx.Err() != nil {
				return items, ctx.Err()
			}
			if errors.Is(err, overdrive.ErrBudget) {
				return items, err
			}
			if err != nil {
				fmt.Fprintf(out, "survey: %s failed: %v\n", e.Key, err)
				if known {
					items = append(items, surveyItem{e, row})
				}
				continue
			}
			row = archive.CollectionSize{Key: e.Key, At: time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z"), Ebooks: n}
			if err := put(row); err != nil {
				return items, err
			}
			fmt.Fprintf(out, "survey: %s ebooks=%d\n", e.Key, n)
		}
		items = append(items, surveyItem{e, row})
	}
	return items, nil
}
func summarizeSurvey(items []surveyItem) (surveyTotals, map[string]surveyTotals, map[string]surveyTotals) {
	var total surveyTotals
	kinds, states := map[string]surveyTotals{}, map[string]surveyTotals{}
	add := func(t surveyTotals, n int) surveyTotals {
		t.collections++
		t.ebooks += n
		if n == 0 {
			t.zeros++
		}
		return t
	}
	for _, x := range items {
		n := x.size.Ebooks
		total = add(total, n)
		k := x.entry.Kind()
		s := x.entry.Str(x.entry.State)
		if s == "" {
			s = "unknown"
		}
		kinds[k] = add(kinds[k], n)
		states[s] = add(states[s], n)
	}
	return total, kinds, states
}
func printSurvey(out io.Writer, items []surveyItem, matching, requests int) {
	total, kinds, states := summarizeSurvey(items)
	fmt.Fprintf(out, "survey summary: measured=%d matching=%d ebooks=%d zeros=%d requests=%d\n", total.collections, matching, total.ebooks, total.zeros, requests)
	printGroups := func(label string, m map[string]surveyTotals) {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := m[k]
			fmt.Fprintf(out, "%s %s: collections=%d ebooks=%d zeros=%d\n", label, k, v.collections, v.ebooks, v.zeros)
		}
	}
	printGroups("kind", kinds)
	printGroups("state", states)
	ranked := append([]surveyItem(nil), items...)
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].size.Ebooks != ranked[j].size.Ebooks {
			return ranked[i].size.Ebooks > ranked[j].size.Ebooks
		}
		return ranked[i].entry.Key < ranked[j].entry.Key
	})
	for i, x := range ranked[:min(20, len(ranked))] {
		fmt.Fprintf(out, "top %d: %s | %s | %s | %d\n", i+1, x.entry.Key, x.entry.Name, x.entry.Str(x.entry.State), x.size.Ebooks)
	}
	fmt.Fprintln(out, "Counts are collection-title totals, not distinct titles across libraries; cached observations may be included.")
}
func (e *env) survey(states, kinds string, refresh bool) error {
	raw := e.a.Registry()
	if raw == nil {
		return errors.New("import the registry before survey")
	}
	entries, err := registry.Parse(raw)
	if err != nil {
		return err
	}
	entries = surveyEntries(entries, states, kinds)
	latest, err := e.a.LatestCollectionSizes()
	if err != nil {
		return err
	}
	c := *e.od
	if c.Gap < 500*time.Millisecond {
		c.Gap = 500 * time.Millisecond
	}
	rec := &surveyRecorder{base: c.Rec}
	c.Rec = rec
	c.Cache = nil
	items, err := collectSurvey(e.ctx, entries, latest, refresh, time.Now(), func(ctx context.Context, key string) (int, error) {
		rec.attempted = false
		return overdrive.EbookCount(ctx, &c, key)
	}, e.a.PutCollectionSize, logger.Writer())
	printSurvey(logger.Writer(), items, len(entries), rec.used)
	if errors.Is(err, overdrive.ErrBudget) {
		fmt.Fprintln(logger.Writer(), "survey: request budget spent; stopped cleanly")
		return nil
	}
	return err
}
