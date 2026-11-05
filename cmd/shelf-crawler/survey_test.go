package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fenndev/shelf-crawler/internal/archive"
	"github.com/fenndev/shelf-crawler/internal/overdrive"
	"github.com/fenndev/shelf-crawler/internal/registry"
)

func TestSurveyCacheAndSummary(t *testing.T) {
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                 string
		age                  time.Duration
		known, refresh, want bool
	}{
		{"fresh zero", 29 * 24 * time.Hour, true, false, false},
		{"boundary", 30 * 24 * time.Hour, true, false, true},
		{"older", 31 * 24 * time.Hour, true, false, true},
		{"missing", 0, false, false, true},
		{"refresh", 0, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := surveyDue(archive.CollectionSize{At: now.Add(-tc.age).Format(time.RFC3339)}, tc.known, tc.refresh, now)
			if got != tc.want {
				t.Fatalf("due=%v want %v", got, tc.want)
			}
		})
	}
	dir := t.TempDir()
	a, err := archive.Open(filepath.Join(dir, "archive.db"), dir, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	state := "WA"
	entries := []registry.Entry{{Key: "a", Type: "public", State: &state}, {Key: "b", Type: "school", State: &state}, {Key: "c", Type: "public"}}
	for _, row := range []archive.CollectionSize{{Key: "a", At: now.Add(-40 * 24 * time.Hour).Format(time.RFC3339), Ebooks: 99}, {Key: "a", At: now.Add(-time.Hour).Format(time.RFC3339), Ebooks: 0}, {Key: "b", At: now.Add(-31 * 24 * time.Hour).Format(time.RFC3339), Ebooks: 2}} {
		if err := a.PutCollectionSize(row); err != nil {
			t.Fatal(err)
		}
	}
	latest, err := a.LatestCollectionSizes()
	if err != nil {
		t.Fatal(err)
	}
	var called []string
	var output bytes.Buffer
	items, err := collectSurvey(context.Background(), entries, latest, false, now, func(_ context.Context, k string) (int, error) {
		called = append(called, k)
		if k == "b" {
			return 10, nil
		}
		return 20, nil
	}, a.PutCollectionSize, &output)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(called) != "[b c]" {
		t.Fatalf("calls=%v; fresh zero must be skipped", called)
	}
	total, kinds, states := summarizeSurvey(items)
	if total != (surveyTotals{3, 30, 1}) || kinds["public"] != (surveyTotals{2, 20, 1}) || states["WA"] != (surveyTotals{2, 10, 1}) {
		t.Fatalf("wrong totals: %+v kinds=%+v states=%+v", total, kinds, states)
	}
	latest, err = a.LatestCollectionSizes()
	if err != nil || latest["b"].Ebooks != 10 || latest["a"].Ebooks != 0 {
		t.Fatalf("latest=%v err=%v", latest, err)
	}
	printSurvey(&output, items, 3, 2)
	for _, s := range []string{"measured=3 matching=3 ebooks=30 zeros=1 requests=2", "top 1: c", "kind public: collections=2 ebooks=20 zeros=1", "state WA: collections=2 ebooks=10 zeros=1"} {
		if !strings.Contains(output.String(), s) {
			t.Errorf("missing %q in %s", s, output.String())
		}
	}
}
func TestSurveyFiltersAndBudget(t *testing.T) {
	wa, or := "WA", "OR"
	entries := []registry.Entry{{Key: "a", Type: "public", State: &wa, OverDrive: true}, {Key: "a", Type: "public", State: &wa, OverDrive: true}, {Key: "b", Type: "school", State: &or, OverDrive: true}, {Key: "m", Type: "public", State: &wa, OverDrive: true, ViaConsortium: "shared"}}
	got := surveyEntries(entries, "WA", "public")
	if len(got) != 1 || got[0].Key != "a" {
		t.Fatalf("filter=%v", got)
	}
	calls := 0
	_, err := collectSurvey(context.Background(), entries, nil, false, time.Now(), func(context.Context, string) (int, error) {
		calls++
		return 0, fmt.Errorf("wrapped: %w", overdrive.ErrBudget)
	}, func(archive.CollectionSize) error { t.Fatal("budget refusal stored"); return nil }, io.Discard)
	if !errors.Is(err, overdrive.ErrBudget) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	r := &surveyRecorder{}
	if err := r.Allow("host", false); err != nil {
		t.Fatal(err)
	}
	r.Record("host", "ep", 200, 1, 1)
	if !errors.Is(r.Allow("host", false), errSurveyAttempt) {
		t.Fatal("retry allowed")
	}
	r.attempted = false
	r.used = 1500
	if !errors.Is(r.Allow("host", false), overdrive.ErrBudget) {
		t.Fatal("run limit ignored")
	}
}

func TestSurveyCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	_, err := collectSurvey(ctx, []registry.Entry{{Key: "a"}, {Key: "b"}}, nil, false, time.Now(), func(context.Context, string) (int, error) { calls++; cancel(); return 1, nil }, func(archive.CollectionSize) error { t.Fatal("cancelled result stored"); return nil }, io.Discard)
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
