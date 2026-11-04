package export

import (
	"sort"
	"strconv"
	"strings"

	"github.com/fenndev/shelf-crawler/internal/match"
)

type work struct {
	books  []*book // representative first
	id     int
	key    string // match.TitleKey of the representative
	family int
	twinOf int
	bundle bool
	nLibs  int
	pop    int
}

func (w *work) rep() *book { return w.books[0] }

func rec(b *book) match.Rec {
	return match.Rec{Title: b.title, Subtitle: b.subtitle, SeriesPos: b.seriesPos}
}

// sameWork: the web app's edition collapse (titleKey + language, sameWork, and authors agreeing). For very short title keys
// ("emma", "it") the author spelling must match exactly: a typo-tolerant author match is too weak there.
func sameWork(a, b *book) bool {
	if !match.SameWork(rec(a), rec(b)) || !match.SameAuthorish(a.author, b.author) {
		return false
	}
	if len([]rune(match.TitleKey(a.title))) <= 6 {
		return strings.EqualFold(strings.TrimSpace(a.author), strings.TrimSpace(b.author))
	}
	return true
}

// better: the representative of a group (most libraries, then most popular, then the oldest id).
func better(a, b *book) bool {
	if a.nLibs != b.nLibs {
		return a.nLibs > b.nLibs
	}
	if a.pop != b.pop {
		return a.pop > b.pop
	}
	return a.id < b.id
}

// clusterWorks groups v1 books (in id order) into works.
func clusterWorks(books []*book) []*work {
	keys := make(map[*book]string, len(books))
	for _, b := range books {
		k := match.TitleKey(b.title)
		if k == "" {
			k = "#" + strconv.Itoa(b.id) // nothing to compare on: a work of its own
		}
		keys[b] = k + "|" + b.lang
	}
	var works []*work
	for _, cl := range match.Cluster(books, func(b *book) string { return keys[b] }, sameWork) {
		sort.SliceStable(cl, func(i, j int) bool { return better(cl[i], cl[j]) })
		works = append(works, &work{books: cl, key: match.TitleKey(cl[0].title)})
	}
	return works
}

// families: the same title by the same author in several languages ("Dune" x3). The representative is English when there is
// one, else the work in most libraries. Every work gets family = the representative's id (its own id when alone).
func families(works []*work) {
	var cand []*work
	for _, w := range works {
		w.family = w.id
		if len([]rune(w.key)) > 3 {
			cand = append(cand, w)
		}
	}
	same := func(a, b *work) bool {
		return match.SameWork(rec(a.rep()), rec(b.rep())) && match.SameAuthorish(a.rep().author, b.rep().author)
	}
	for _, g := range match.Cluster(cand, func(w *work) string { return w.key }, same) {
		if len(g) < 2 {
			continue
		}
		rep := g[0]
		for _, w := range g[1:] {
			if langBetter(w, rep) {
				rep = w
			}
		}
		for _, w := range g {
			w.family = rep.id
		}
	}
}

func langBetter(a, b *work) bool {
	ae, be := a.rep().lang == "en", b.rep().lang == "en"
	if ae != be {
		return ae
	}
	if a.nLibs != b.nLibs {
		return a.nLibs > b.nLibs
	}
	if a.pop != b.pop {
		return a.pop > b.pop
	}
	return a.id < b.id
}

// twins: on a series page, the same book at the same position under a slightly different title (Hobbit / Hobbitus Ille, a
// bundle containing it) shows once. The kept work is the single book rather than a bundle, else the one in most libraries.
func twins(works []*work) {
	type gk struct {
		series int64
		lang   string
		author int64
		name   string // author string when there is no author id
	}
	groups := map[gk][]*work{}
	var order []gk
	for _, w := range works {
		b := w.rep()
		if !b.seriesID.Valid || b.seriesPos == nil {
			continue
		}
		k := gk{b.seriesID.Int64, b.lang, -1, b.author}
		if b.authorID.Valid {
			k.author, k.name = b.authorID.Int64, ""
		}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], w)
	}
	for _, k := range order {
		g := groups[k]
		if len(g) < 2 {
			continue
		}
		sort.SliceStable(g, func(i, j int) bool {
			a, b := g[i], g[j]
			if *a.rep().seriesPos != *b.rep().seriesPos {
				return *a.rep().seriesPos < *b.rep().seriesPos
			}
			if a.nLibs != b.nLibs {
				return a.nLibs > b.nLibs
			}
			if a.pop != b.pop {
				return a.pop > b.pop
			}
			return a.id < b.id
		})
		var keep []*work
		folded := map[*work][]*work{}
		for _, w := range g {
			i := -1
			for j, x := range keep {
				if *x.rep().seriesPos == *w.rep().seriesPos && (match.SameWork(rec(x.rep()), rec(w.rep())) || match.SameTitleLoose(rec(x.rep()), rec(w.rep()))) {
					i = j
					break
				}
			}
			if i < 0 {
				keep = append(keep, w)
				continue
			}
			x := keep[i]
			if match.IsCombo(x.rep().title) && !match.IsCombo(w.rep().title) { // a bundle folds into the book it contains
				keep[i] = w
				folded[w] = append(append(folded[w], x), folded[x]...)
				delete(folded, x)
			} else {
				folded[x] = append(folded[x], w)
			}
		}
		for kept, ws := range folded {
			for _, w := range ws {
				w.twinOf = kept.id
			}
		}
	}
}
