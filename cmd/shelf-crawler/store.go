package main

import (
	"context"

	"github.com/fenndev/shelf-crawler/internal/archive"
	"github.com/fenndev/shelf-crawler/internal/overdrive"
	"github.com/fenndev/shelf-crawler/internal/text"
)

// metaStore gives the merge title metadata from the archive, fetching a title from OverDrive at most once, ever
// (offline: never).
type metaStore struct {
	ctx     context.Context
	a       *archive.Archive
	od      *overdrive.Client
	offline bool
	known   map[string]bool
	found   map[string]bool
	bisac   map[string]string
}

func newStore(ctx context.Context, a *archive.Archive, od *overdrive.Client, offline bool) (*metaStore, error) {
	s := &metaStore{ctx: ctx, a: a, od: od, offline: offline}
	return s, s.reload()
}

func (s *metaStore) reload() (err error) {
	if s.known, err = s.a.KnownTitles(); err != nil {
		return
	}
	if s.found, err = s.a.FoundTitles(); err != nil {
		return
	}
	names, err := s.a.BisacNames()
	s.bisac = map[string]string{}
	for c, n := range names {
		s.bisac[c] = text.NiceBisac(n)
	}
	return err
}

func (s *metaStore) Ensure(tids []string) error {
	var todo []string
	seen := map[string]bool{}
	for _, t := range tids {
		if t != "" && !s.known[t] && !seen[t] {
			seen[t] = true
			todo = append(todo, t)
		}
	}
	if len(todo) == 0 || s.offline {
		return nil
	}
	found := 0
	for i := 0; i < len(todo); i += 200 {
		chunk := todo[i:min(i+200, len(todo))]
		items, err := overdrive.Bulk(s.ctx, s.od, chunk)
		if err != nil {
			return err
		}
		if err := s.a.PutTitles(items, chunk); err != nil {
			return err
		}
		found += len(items)
		if (i/200)%20 == 0 {
			logger.Printf("enrich %d/%d  %d found", min(i+200, len(todo)), len(todo), found)
		}
	}
	return s.reload()
}

func (s *metaStore) Found(tid string) bool { return s.found[tid] }

func (s *metaStore) Get(tid string) (overdrive.Meta, bool) {
	if !s.found[tid] {
		return overdrive.Meta{}, false
	}
	return s.a.SlimTitle(tid)
}

func (s *metaStore) BisacName(code string) string {
	if n, ok := s.bisac[code]; ok {
		return n
	}
	return code
}
