package export

import (
	"container/heap"
	"math"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/fenndev/shelf-crawler/internal/match"
)

// Similar books, precomputed for every work: a port of the web app's similar.js ranking (dense neighbours in the embedding
// space + same-series / same-author candidates + the popular books of the seed's BISAC shelf, fused by reciprocal rank,
// deduplicated and capped per author and series). Differences from the query-time version: the list is not filtered by
// library (the reader keeps the neighbours its libraries hold), and the brute-force scan is an inverted-file index for large
// languages so this stays feasible at national scale.

const dim = 256

type simWork struct {
	id         int
	lang       int // language code (0 = none)
	vec        []int8
	norm       float32
	pop        int
	seriesID   int64
	seriesName string
	authors    []int // credited authors (role Author; all roles when none)
	authorLow  string
	key        string
	tw         []string
	subjects   []int
	bisac      []int
}

type simInput struct {
	works       []*simWork
	subjectName map[int]string
	subjectN    map[int]int
	bisacName   map[int]string
	bisacN      map[int]int
	k           int
}

type neighbour struct {
	id  int
	why string
}

var genericName = regexp.MustCompile(`(?i)\b(guides?|notes|dummies|idiot|literature|classics?|library|eyewitness|handbooks?|companions?|readers?|for beginners|quick ?review|made easy)\b`)

type simIndex struct {
	in        *simInput
	byID      map[int]int
	bySeries  map[int64][]int
	bySerName map[string][]int
	byAuthor  map[int][]int
	generic   map[int64]bool
	byTag     map[int][]int    // bisac tag -> works, most popular first
	bySubject map[int][]int    // subject -> works, most popular first
	tails     map[string][]int // BISAC heading suffix ("Fantasy / Epic") -> tags named "... / Fantasy / Epic" (n < 60000)
	langs     map[int]*langIndex
}

type langIndex struct {
	rows      []int // works of this language with a vector
	centroids [][]float32
	cells     [][]int
}

func buildSimIndex(in *simInput) *simIndex {
	x := &simIndex{in: in, byID: map[int]int{}, bySeries: map[int64][]int{}, bySerName: map[string][]int{}, byAuthor: map[int][]int{},
		generic: map[int64]bool{}, byTag: map[int][]int{}, bySubject: map[int][]int{}, tails: map[string][]int{}, langs: map[int]*langIndex{}}
	for i, w := range in.works {
		x.byID[w.id] = i
		if w.seriesID != 0 {
			x.bySeries[w.seriesID] = append(x.bySeries[w.seriesID], i)
		} else if w.seriesName != "" {
			x.bySerName[w.seriesName] = append(x.bySerName[w.seriesName], i)
		}
		for _, a := range w.authors {
			x.byAuthor[a] = append(x.byAuthor[a], i)
		}
		for _, t := range w.bisac {
			x.byTag[t] = append(x.byTag[t], i)
		}
		for _, s := range w.subjects {
			x.bySubject[s] = append(x.bySubject[s], i)
		}
	}
	byPop := func(l []int) {
		sort.SliceStable(l, func(a, b int) bool { return in.works[l[a]].pop > in.works[l[b]].pop })
	}
	for _, l := range x.byTag {
		byPop(l)
	}
	for _, l := range x.bySubject {
		byPop(l)
	}
	for sid, l := range x.bySeries {
		n, authors := 0, map[int]bool{}
		name := in.works[l[0]].seriesName
		for _, i := range l {
			if len(in.works[i].authors) == 0 {
				n++
			}
			for _, a := range in.works[i].authors {
				n++
				authors[a] = true
			}
		}
		a := len(authors)
		x.generic[sid] = (n >= 3 && float64(a)/float64(n) >= 0.6) || (n >= 3 && genericName.MatchString(name) && a >= 2)
	}
	for t, name := range in.bisacName {
		if in.bisacN[t] >= 60000 {
			continue
		}
		x.tails[name] = append(x.tails[name], t)
		parts := strings.Split(name, " / ")
		for i := 1; i < len(parts); i++ {
			suf := strings.Join(parts[i:], " / ")
			x.tails["/"+suf] = append(x.tails["/"+suf], t)
		}
	}
	for _, l := range x.tails {
		sort.Ints(l)
	}
	for i, w := range in.works {
		if w.vec == nil {
			continue
		}
		li := x.langs[w.lang]
		if li == nil {
			li = &langIndex{}
			x.langs[w.lang] = li
		}
		li.rows = append(li.rows, i)
	}
	for _, li := range x.langs {
		x.cluster(li)
	}
	return x
}

func (x *simIndex) unit(i int) []float32 {
	w := x.in.works[i]
	v := make([]float32, dim)
	for j := range v {
		v[j] = float32(w.vec[j]) / w.norm
	}
	return v
}

// cluster partitions a large language into cells (k-means on unit vectors) so a query scans a few cells, not everything.
func (x *simIndex) cluster(li *langIndex) {
	n := len(li.rows)
	if n <= 20000 {
		return // brute force is fast enough
	}
	nlist := min(4096, int(4*math.Sqrt(float64(n))))
	sample := li.rows
	if len(sample) > 64*nlist {
		step := float64(len(sample)) / float64(64*nlist)
		s := make([]int, 0, 64*nlist)
		for f := 0.0; int(f) < len(sample); f += step {
			s = append(s, sample[int(f)])
		}
		sample = s
	}
	units := make([][]float32, len(sample))
	for i, r := range sample {
		units[i] = x.unit(r)
	}
	cent := make([][]float32, nlist)
	for c := range cent {
		cent[c] = append([]float32(nil), units[c*len(units)/nlist]...)
	}
	assign := make([]int, len(units))
	for iter := 0; iter < 8; iter++ {
		parallel(len(units), func(i int) { assign[i] = nearest(cent, units[i]) })
		sum := make([][]float32, nlist)
		cnt := make([]int, nlist)
		for i, c := range assign {
			if sum[c] == nil {
				sum[c] = make([]float32, dim)
			}
			for j, v := range units[i] {
				sum[c][j] += v
			}
			cnt[c]++
		}
		for c := range cent {
			if cnt[c] == 0 {
				continue
			}
			var s float32
			for j := range sum[c] {
				s += sum[c][j] * sum[c][j]
			}
			s = float32(math.Sqrt(float64(s)))
			if s == 0 {
				continue
			}
			for j := range sum[c] {
				cent[c][j] = sum[c][j] / s
			}
		}
	}
	li.centroids = cent
	li.cells = make([][]int, nlist)
	cells := make([]int, n)
	parallel(n, func(i int) { cells[i] = nearest(cent, x.unit(li.rows[i])) })
	for i, c := range cells {
		li.cells[c] = append(li.cells[c], li.rows[i])
	}
}

func nearest(cent [][]float32, v []float32) int {
	best, bs := 0, float32(-2)
	for c, ct := range cent {
		var s float32
		for j := range v {
			s += v[j] * ct[j]
		}
		if s > bs {
			best, bs = c, s
		}
	}
	return best
}

func parallel(n int, fn func(i int)) {
	workers := runtime.NumCPU()
	var wg sync.WaitGroup
	ch := make(chan int, 256)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range ch {
				fn(i)
			}
		}()
	}
	for i := 0; i < n; i++ {
		ch <- i
	}
	close(ch)
	wg.Wait()
}

type scored struct {
	i   int
	cos float32
}

type minHeap []scored

func (h minHeap) Len() int { return len(h) }
func (h minHeap) Less(a, b int) bool {
	return h[a].cos < h[b].cos || (h[a].cos == h[b].cos && h[a].i > h[b].i)
}
func (h minHeap) Swap(a, b int) { h[a], h[b] = h[b], h[a] }
func (h *minHeap) Push(v any)   { *h = append(*h, v.(scored)) }
func (h *minHeap) Pop() any     { o := *h; v := o[len(o)-1]; *h = o[:len(o)-1]; return v }

func (x *simIndex) dotQ(q []float32, i int) float32 {
	w := x.in.works[i]
	var s float32
	for j := 0; j < dim; j += 4 {
		s += q[j]*float32(w.vec[j]) + q[j+1]*float32(w.vec[j+1]) + q[j+2]*float32(w.vec[j+2]) + q[j+3]*float32(w.vec[j+3])
	}
	return s / w.norm
}

// scan: the k nearest works of the seed's language to unit query q (skipping the seed).
func (x *simIndex) scan(q []float32, lang, skip, k int) []scored {
	li := x.langs[lang]
	if li == nil {
		return nil
	}
	h := &minHeap{}
	push := func(i int) {
		if i == skip {
			return
		}
		c := x.dotQ(q, i)
		if h.Len() < k {
			heap.Push(h, scored{i, c})
		} else if c > (*h)[0].cos {
			(*h)[0] = scored{i, c}
			heap.Fix(h, 0)
		}
	}
	if li.centroids == nil {
		for _, i := range li.rows {
			push(i)
		}
	} else {
		probe := 24
		type cs struct {
			c int
			s float32
		}
		all := make([]cs, len(li.centroids))
		for c, ct := range li.centroids {
			var s float32
			for j := range q {
				s += q[j] * ct[j]
			}
			all[c] = cs{c, s}
		}
		sort.Slice(all, func(a, b int) bool { return all[a].s > all[b].s })
		for _, c := range all[:min(probe, len(all))] {
			for _, i := range li.cells[c.c] {
				push(i)
			}
		}
	}
	out := []scored(*h)
	sort.Slice(out, func(a, b int) bool {
		if out[a].cos != out[b].cos {
			return out[a].cos > out[b].cos
		}
		return out[a].i < out[b].i
	})
	return out
}

func jac(a []int, set map[int]bool) float64 {
	if len(a) == 0 || len(set) == 0 {
		return 0
	}
	i := 0
	for _, v := range a {
		if set[v] {
			i++
		}
	}
	return float64(i) / float64(len(a)+len(set)-i)
}

func toSet(a []int) map[int]bool {
	m := make(map[int]bool, len(a))
	for _, v := range a {
		m[v] = true
	}
	return m
}

func firstN(l []int, n, skip int) []int {
	out := make([]int, 0, min(n, len(l)))
	for _, i := range l {
		if len(out) >= n {
			break
		}
		if i != skip {
			out = append(out, i)
		}
	}
	return out
}

// neighbours computes one work's list.
func (x *simIndex) neighbours(si int) []neighbour {
	in, w := x.in, x.in.works[si]
	limit := in.k
	cos := map[int]float32{}
	var order []int // insertion order of cos keys (deterministic iteration)
	set := func(i int, c float32) {
		if _, ok := cos[i]; !ok {
			order = append(order, i)
		}
		cos[i] = c
	}
	generic := w.seriesID != 0 && x.generic[w.seriesID]
	var seriesSibs []int
	if !generic {
		if w.seriesID != 0 {
			seriesSibs = firstN(x.bySeries[w.seriesID], 80, si)
		} else if w.seriesName != "" {
			seriesSibs = firstN(x.bySerName[w.seriesName], 80, si)
		}
	}
	authorSet := map[int]bool{}
	var authorSibs []int
	for _, a := range w.authors {
		for _, i := range firstN(x.byAuthor[a], 80, si) {
			if !authorSet[i] {
				authorSet[i] = true
				authorSibs = append(authorSibs, i)
			}
		}
	}
	var q []float32
	if w.vec != nil {
		sib := seriesSibs
		weight := float32(1.5)
		if len(sib) == 0 {
			sib, weight = authorSibs[:min(6, len(authorSibs))], 0.5
		}
		sib = sib[:min(12, len(sib))]
		q = x.unit(si)
		var use []int
		for _, i := range sib {
			if in.works[i].vec != nil {
				use = append(use, i)
			}
		}
		if len(use) > 0 {
			ws := weight / float32(len(use))
			for _, i := range use {
				o := in.works[i]
				f := ws / o.norm
				for j := range q {
					q[j] += float32(o.vec[j]) * f
				}
			}
		}
		var s float32
		for _, v := range q {
			s += v * v
		}
		s = float32(math.Sqrt(float64(s)))
		if s == 0 {
			s = 1
		}
		for j := range q {
			q[j] /= s
		}
		for _, c := range x.scan(q, w.lang, si, max(300, limit*6)) {
			set(c.i, c.cos)
		}
	}
	for _, i := range append(append([]int{}, seriesSibs...), authorSibs...) {
		if _, ok := cos[i]; ok {
			continue
		}
		c := float32(0)
		if w.vec != nil && in.works[i].vec != nil {
			o := in.works[i]
			var s float32
			for j := 0; j < dim; j++ {
				s += float32(w.vec[j]) * float32(o.vec[j])
			}
			c = s / (w.norm * o.norm)
		}
		set(i, c)
	}
	subj, bisac := toSet(w.subjects), toSet(w.bisac)
	if w.vec == nil && len(w.bisac) > 0 { // no embedding: the rarest shared BISAC heading
		rare := w.bisac[0]
		for _, t := range w.bisac[1:] {
			if in.bisacN[t] < in.bisacN[rare] || (in.bisacN[t] == in.bisacN[rare] && t < rare) {
				rare = t
			}
		}
		for _, i := range firstN(x.byTag[rare], 300, si) {
			if _, ok := cos[i]; !ok {
				set(i, 0)
			}
		}
	}
	// pool B: the popular books of the seed's own BISAC shelf
	poolB := map[int]float32{}
	if w.vec != nil {
		group := []int{si}
		if len(seriesSibs) > 0 {
			var mates []int
			for _, i := range seriesSibs {
				if in.works[i].lang == w.lang {
					mates = append(mates, i)
				}
			}
			sort.SliceStable(mates, func(a, b int) bool { return in.works[mates[a]].pop > in.works[mates[b]].pop })
			group = append(group, mates[:min(11, len(mates))]...)
		}
		need := max(1, int(math.Ceil(float64(len(group))*0.25)))
		cnt := map[string]int{}
		for _, gi := range group {
			sufs := map[string]bool{}
			for _, t := range in.works[gi].bisac {
				if in.bisacN[t] >= 30000 {
					continue
				}
				name := in.bisacName[t]
				parts := strings.Split(name, " / ")
				suf := name
				if len(parts) > 1 {
					suf = strings.Join(parts[1:], " / ")
				}
				sufs[suf] = true
			}
			for s := range sufs {
				cnt[s]++
			}
		}
		type sc struct {
			s string
			c int
		}
		var ranked []sc
		for s, c := range cnt {
			if c >= need {
				ranked = append(ranked, sc{s, c})
			}
		}
		sort.Slice(ranked, func(a, b int) bool {
			if ranked[a].c != ranked[b].c {
				return ranked[a].c > ranked[b].c
			}
			return ranked[a].s < ranked[b].s
		})
		var sufs []string
		for _, r := range ranked {
			if float64(r.c) >= 0.75*float64(ranked[0].c) && len(sufs) < 2 {
				sufs = append(sufs, r.s)
			}
		}
		var expanded []string
		seen := map[string]bool{}
		for _, s := range sufs {
			xs := []string{s}
			if strings.Contains(s, " / ") && !strings.HasSuffix(s, " / General") {
				xs = append(xs, strings.Split(s, " / ")[0]+" / General")
			}
			for _, e := range xs {
				if !seen[e] {
					seen[e] = true
					expanded = append(expanded, e)
				}
			}
		}
		tagSeen := map[int]bool{}
		var tagIDs []int
		for _, s := range expanded {
			for _, t := range append(append([]int{}, x.tails[s]...), x.tails["/"+s]...) {
				if !tagSeen[t] {
					tagSeen[t] = true
					tagIDs = append(tagIDs, t)
				}
			}
		}
		lists := x.byTag
		if len(tagIDs) == 0 { // no usable BISAC: the two most specific subjects
			lists = x.bySubject
			var ss []int
			for _, s := range w.subjects {
				if n := in.subjectN[s]; n >= 300 && n <= 100000 {
					ss = append(ss, s)
				}
			}
			sort.Slice(ss, func(a, b int) bool {
				if in.subjectN[ss[a]] != in.subjectN[ss[b]] {
					return in.subjectN[ss[a]] < in.subjectN[ss[b]]
				}
				return ss[a] < ss[b]
			})
			tagIDs = ss[:min(2, len(ss))]
		}
		for _, i := range topByPop(in, lists, tagIDs, w.lang, si, 400) {
			o := in.works[i]
			if o.vec == nil {
				continue
			}
			c := x.dotQ(q, i)
			if c >= 0.05 {
				poolB[i] = c
				if _, ok := cos[i]; !ok {
					set(i, c)
				}
			}
		}
	}

	type cand struct {
		i                      int
		score, bs              float64
		rA, rB                 int
		sameSeries, sameAuthor bool
		fused                  float64
	}
	seedAuthors := toSet(w.authors)
	var cands []*cand
	for _, i := range order {
		o := in.works[i]
		if o.lang != w.lang {
			continue
		}
		if o.key != "" && o.key == w.key {
			continue // another edition / translation of the seed itself
		}
		js, jb := jac(o.subjects, subj), jac(o.bisac, bisac)
		sameSeries := !generic && ((w.seriesID != 0 && o.seriesID == w.seriesID) || (w.seriesID == 0 && w.seriesName != "" && o.seriesName == w.seriesName))
		sameAuthor := false
		for _, a := range o.authors {
			if seedAuthors[a] {
				sameAuthor = true
				break
			}
		}
		if sameAuthor && match.NearTwin(w.tw, o.tw) {
			continue
		}
		pop := float64(max(0, o.pop))
		sc := float64(cos[i]) + 0.12*js + 0.12*jb + 0.015*math.Log10(1+pop) + 0.10*math.Min(1, pop/1100)
		if sameSeries {
			sc += 0.12
		}
		if sameAuthor {
			sc += 0.06
		}
		cands = append(cands, &cand{i: i, score: sc, rB: -1, sameSeries: sameSeries, sameAuthor: sameAuthor})
	}
	sort.SliceStable(cands, func(a, b int) bool { return cands[a].score > cands[b].score })
	var bl []*cand
	for r, c := range cands {
		c.rA = r
		if pc, ok := poolB[c.i]; ok {
			c.bs = math.Min(1, float64(in.works[c.i].pop)/1100) + float64(pc)
			bl = append(bl, c)
		}
	}
	sort.SliceStable(bl, func(a, b int) bool { return bl[a].bs > bl[b].bs })
	for r, c := range bl {
		c.rB = r
	}
	for _, c := range cands {
		c.fused = 1 / float64(10+c.rA)
		if c.rB >= 0 {
			c.fused += 1 / float64(10+c.rB)
		}
	}
	sort.SliceStable(cands, func(a, b int) bool { return cands[a].fused > cands[b].fused })

	seen := map[string]bool{}
	perAuthor, perSeries := map[string]int{}, map[string]int{}
	var out []neighbour
	for _, c := range cands {
		o := in.works[c.i]
		k2 := o.key + "|" + o.authorLow
		if seen[o.key] || seen[k2] {
			continue
		}
		sk := ""
		if o.seriesID != 0 {
			sk = "#" + itoa64(o.seriesID)
		} else if o.seriesName != "" {
			sk = o.seriesName
		}
		if o.authorLow != "" && perAuthor[o.authorLow] >= 3 {
			continue
		}
		if sk != "" && perSeries[sk] >= 3 {
			continue
		}
		seen[o.key], seen[k2] = true, true
		if o.authorLow != "" {
			perAuthor[o.authorLow]++
		}
		if sk != "" {
			perSeries[sk]++
		}
		var why []string
		if c.sameSeries {
			why = append(why, "Same series")
		}
		if c.sameAuthor {
			why = append(why, "Same author")
		}
		best, bestN := -1, -1
		for _, s := range o.subjects {
			if subj[s] && in.subjectN[s] < 100000 && in.subjectN[s] > bestN {
				best, bestN = s, in.subjectN[s]
			}
		}
		if best >= 0 {
			why = append(why, in.subjectName[best])
		} else if len(why) == 0 {
			why = append(why, "Similar description")
		}
		if len(why) > 2 {
			why = why[:2]
		}
		out = append(out, neighbour{o.id, strings.Join(why, " · ")})
		if len(out) >= limit {
			break
		}
	}
	return out
}

// topByPop: up to n distinct works of one language from the union of the given lists (each most popular first).
func topByPop(in *simInput, lists map[int][]int, ids []int, lang, skip, n int) []int {
	pos := make([]int, len(ids))
	seen := map[int]bool{}
	var out []int
	for len(out) < n {
		best, bl := -1, -1
		for li, id := range ids {
			l := lists[id]
			for pos[li] < len(l) {
				i := l[pos[li]]
				if i == skip || seen[i] || in.works[i].lang != lang {
					pos[li]++
					continue
				}
				break
			}
			if pos[li] < len(l) {
				i := l[pos[li]]
				if best < 0 || in.works[i].pop > in.works[best].pop || (in.works[i].pop == in.works[best].pop && i < best) {
					best, bl = i, li
				}
			}
		}
		if best < 0 {
			break
		}
		seen[best] = true
		out = append(out, best)
		pos[bl]++
	}
	return out
}

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// similarAll computes every work's list in parallel.
func similarAll(in *simInput) [][]neighbour {
	x := buildSimIndex(in)
	out := make([][]neighbour, len(in.works))
	parallel(len(in.works), func(i int) { out[i] = x.neighbours(i) })
	return out
}
