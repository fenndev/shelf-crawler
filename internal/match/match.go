// Package match decides whether two catalogue records are the same work, the same person, or near-identical twins. It is a
// port of the rules the Shelf web app used to apply at query time (src/lib/server/util.js: titleKey, sameWork, sameAuthorish,
// sameTitleLoose, isBundle, nearTwin), pinned by golden tests generated from that JavaScript (testdata/golden.json.gz).
//
// The port is deliberately literal, including JavaScript's regex semantics: `\s` covers Unicode spaces, `.` stops at line
// terminators, `\b` and `\d` are ASCII-only, and lengths count UTF-16 code units.
package match

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"

	"golang.org/x/text/unicode/norm"
)

// JavaScript's \s and "." (non-dotAll) as RE2 classes.
const (
	jsSpace = `[\t\n\v\f\r \x{00A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}\x{FEFF}]`
	jsDot   = `[^\n\r\x{2028}\x{2029}]`
)

func re(s string) *regexp.Regexp {
	s = strings.ReplaceAll(s, `\s`, jsSpace)
	s = strings.ReplaceAll(s, `.*?`, jsDot+`*?`)
	return regexp.MustCompile(s)
}

var (
	reWord      = regexp.MustCompile(`[\p{L}\p{N}]+`)
	reBrackets  = re(`\(.*?\)|\[.*?\]`)
	reSep       = re(`\s*(?::|;| - | — )\s*`)
	reNovel     = regexp.MustCompile(`\b(a|an) (novel|memoir|story|thriller|mystery|romance)\b`)
	reUnabr     = regexp.MustCompile(`\bunabridged\b`)
	reLeadArt   = regexp.MustCompile(`^(the|a|an) `)
	reOrdinal   = re(`\b\d+\s*(?:st|nd|rd|th)\b`)
	reNumber    = regexp.MustCompile(`\d+(?:\.\d+)?`)
	reNumWord   = re(`\b(?:vol(?:ume|umen|\.)?|book|part|tome|tomo|no\.?|#)\s*(one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|uno|dos|tres|un|deux|trois)\b`)
	reDigits    = regexp.MustCompile(`^\d+$`)
	reParenAlt  = regexp.MustCompile(`\([^)]+\)`)
	reParenLead = re(`^[^\n\r\x{2028}\x{2029}]*\(([^)]*)\)\s*`)
	reNotAZ     = regexp.MustCompile(`[^a-z ]+`)
	reSpaces    = re(`\s+`)
	reApos      = regexp.MustCompile(`['’]`)
	reNotWord   = regexp.MustCompile(`[^\p{L}\p{N}]+`)
	reBundle    = regexp.MustCompile(`(?i)\b(box(ed)? ?set|bundle|collection|omnibus|\d+[- ]books?\b|books? \d+` + jsSpace + `*[-–&]` + jsSpace + `*\d+|\d+[- ]pack|series|trilogy|saga)\b`)
	reSlash     = re(`\s/\s`)
	reHalves    = re(`\s+/\s+`)
)

// Fold is the web app's fold(): NFKD, drop every combining mark (\p{M}), lower-case.
func Fold(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range norm.NFKD.String(s) {
		if !unicode.Is(unicode.M, r) {
			b.WriteRune(r)
		}
	}
	return jsLower(b.String())
}

// jsLower is String.prototype.toLowerCase for the cases that differ from Go (İ keeps its dot as a combining mark).
func jsLower(s string) string {
	if !strings.ContainsRune(s, 'İ') {
		return strings.ToLower(s)
	}
	return strings.ToLower(strings.ReplaceAll(s, "İ", "i̇"))
}

func jsLen(s string) int { return len(utf16.Encode([]rune(s))) }

// units is s as UTF-16 code units (JavaScript string indexing).
func units(s string) []uint16 { return utf16.Encode([]rune(s)) }

func words(s string) []string { return reWord.FindAllString(s, -1) }

func stripBrackets(s string) string { return reBrackets.ReplaceAllString(s, " ") }

// TitleKey: normalised title for "same book, different edition" (drops subtitle, "(Unabridged)", "A Novel", articles, punctuation).
func TitleKey(t string) string {
	s := reSep.Split(stripBrackets(Fold(t)), 2)[0]
	s = reNovel.ReplaceAllString(s, " ")
	s = reUnabr.ReplaceAllString(s, " ")
	return reLeadArt.ReplaceAllString(strings.Join(words(s), " "), "")
}

// TW is the web app's tw(): lower-cased words of 2+ characters, apostrophes removed.
func TW(t string) []string {
	parts := reNotWord.Split(reApos.ReplaceAllString(jsLower(t), ""), -1)
	out := parts[:0]
	for _, p := range parts {
		if jsLen(p) > 1 {
			out = append(out, p)
		}
	}
	return out
}

func prefix4(u []uint16) []uint16 { return u[:min(4, len(u))] }

func eq16(a, b []uint16) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func hasPrefix16(s, p []uint16) bool { return len(p) <= len(s) && eq16(s[:len(p)], p) }

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// NearTwin: another edition of the seed under a slightly different title (Hobbit / Hobbitus Ille): a 5+ letter title word
// within 2 edits of one of the seed's words, sharing its first 4 letters, while not being the same word.
func NearTwin(seedWords, title []string) bool {
	for _, ws := range title {
		w := units(ws)
		for _, ts := range seedWords {
			t := units(ts)
			if ws == ts || len(w) < 5 || len(t) < 5 || !eq16(prefix4(w), prefix4(t)) {
				continue
			}
			if abs(len(w)-len(t)) <= 3 && (hasPrefix16(w, t) || hasPrefix16(t, w) || editLe2(w, t)) {
				return true
			}
		}
	}
	return false
}

func editLe2(a, b []uint16) bool {
	if abs(len(a)-len(b)) > 2 {
		return false
	}
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, 1, len(b)+1)
		cur[0] = i
		m := i
		for j := 1; j <= len(b); j++ {
			c := 1
			if a[i-1] == b[j-1] {
				c = 0
			}
			v := min(prev[j]+1, cur[j-1]+1, prev[j-1]+c)
			cur = append(cur, v)
			if v < m {
				m = v
			}
		}
		if m > 2 {
			return false
		}
		prev = cur
	}
	return prev[len(b)] <= 2
}

// DL is optimal-string-alignment distance with early exit (returns max+1 once it exceeds max).
func DL(as, bs string, max int) int {
	if as == bs {
		return 0
	}
	a, b := units(as), units(bs)
	la, lb := len(a), len(b)
	if abs(la-lb) > max {
		return max + 1
	}
	var prev2 []int
	prev := make([]int, lb+1)
	for j := range prev {
		prev[j] = j
	}
	cur := make([]int, lb+1)
	for i := 1; i <= la; i++ {
		cur[0] = i
		rowMin := i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			v := min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if prev2 != nil && i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				v = min(v, prev2[j-2]+1)
			}
			cur[j] = v
			if v < rowMin {
				rowMin = v
			}
		}
		if rowMin > max {
			return max + 1
		}
		if prev2 == nil {
			prev2 = make([]int, lb+1)
		}
		prev2, prev, cur = prev, cur, prev2
	}
	return prev[lb]
}

// ------------------------------------------------------------------ authors

// SameAuthorish: the same person written two ways ("Mary W. Shelley" ~ "Mary Shelly", "L.M. Montgomery" ~ "Lucy Maud
// Montgomery"). First names must agree and surnames be equal or one typo apart (5+ letters).
func SameAuthorish(a, b string) bool {
	if sameAuthor1(a, b) {
		return true
	}
	alt := func(x string) (string, bool) {
		if !reParenAlt.MatchString(x) {
			return "", false
		}
		return reParenLead.ReplaceAllString(x, "${1} "), true
	}
	if ax, ok := alt(a); ok && sameAuthor1(ax, b) {
		return true
	}
	bx, ok := alt(b)
	return ok && sameAuthor1(a, bx)
}

func jsTrim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r == 0xFEFF })
}

// nickname: common English diminutives -> the formal first name, for authors whose surnames already match. Only names with
// one usual expansion (not Pat, Sam, Alex, Chris); prefixes (Dan / Daniel) are matched by the prefix rule already.
var nickname = func() map[string]string {
	m := map[string]string{}
	for formal, nicks := range map[string]string{
		"frances": "fanny", "william": "bill billy will willy", "robert": "bob bobby rob robbie", "richard": "dick rick ricky",
		"james": "jim jimmy", "michael": "mike mickey", "thomas": "tom tommy", "elizabeth": "liz lizzie beth betty eliza bess",
		"margaret": "peggy maggie meg", "sarah": "sally", "david": "dave", "joseph": "joe joey", "edward": "ted ned eddie",
		"charles": "chuck charlie", "anthony": "tony", "john": "jack johnny", "jennifer": "jen jenny", "stephen": "steve steven",
		"katherine": "kate katie kathy catherine", "henry": "hank harry", "theodore": "teddy", "lawrence": "larry",
	} {
		for _, n := range strings.Fields(nicks) {
			m[n] = formal
		}
	}
	return m
}()

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func nameParts(x string) []string {
	f := strings.ReplaceAll(strings.ReplaceAll(Fold(x), "ø", "o"), "æ", "ae")
	var out []string
	for _, p := range reSpaces.Split(reNotAZ.ReplaceAllString(f, " "), -1) {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func sameAuthor1(a, b string) bool {
	a, b = jsTrim(jsLower(a)), jsTrim(jsLower(b))
	if a == b {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	pa, pb := nameParts(a), nameParts(b)
	if len(pa) < 2 || len(pb) < 2 {
		return false
	}
	sa, sb := pa[len(pa)-1], pb[len(pb)-1]
	pa, pb = pa[:len(pa)-1], pb[:len(pb)-1]
	if sa != sb && !(len(sa) >= 5 && len(sb) >= 5 && DL(sa, sb, 1) <= 1) {
		return false
	}
	fa, fb := pa[0], pb[0]
	if fa == fb || (len(fa) >= 5 && len(fb) >= 5 && DL(fa, fb, 1) <= 1) ||
		(min(len(fa), len(fb)) >= 3 && (strings.HasPrefix(fa, fb) || strings.HasPrefix(fb, fa))) {
		return true
	}
	if ca, cb := nickname[fa], nickname[fb]; (ca != "" || cb != "") && or(ca, fa) == or(cb, fb) {
		return true // Fanny / Frances Burney, Bill / William, Tom / Thomas (a crawler rule: util.js splits these)
	}
	lead := func(p []string) (string, bool) {
		i := 0
		for i < len(p) && len(p[i]) == 1 {
			i++
		}
		if i >= 2 {
			return strings.Join(p[:i], ""), true
		}
		return "", false
	}
	if l, ok := lead(pb); len(fa) <= 3 && ok && l == fa {
		return true
	}
	if l, ok := lead(pa); len(fb) <= 3 && ok && l == fb {
		return true
	}
	if len(fa) == 1 || len(fb) == 1 {
		if fa[0] != fb[0] || len(pa) != len(pb) {
			return false
		}
		for i := range pa {
			if pa[i][0] != pb[i][0] {
				return false
			}
		}
		return true
	}
	return false
}

// ------------------------------------------------------------------ works

// Rec is what the work rules look at.
type Rec struct {
	Title, Subtitle string
	SeriesPos       *float64
}

var numWords = map[string]float64{"one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8, "nine": 9,
	"ten": 10, "eleven": 11, "twelve": 12, "uno": 1, "dos": 2, "tres": 3, "un": 1, "deux": 2, "trois": 3}

var subNoise = set(strings.Fields(`a an the and or of in to for with from by edition editions unabridged abridged annotated illustrated
complete text novel memoir story stories anniversary collectors collector original revised classic classics special deluxe paperback
hardcover large print library audiobook ebook new updated expanded movie tie book books volume vol volumen tome tomo part number no band
issue teil heft numero light manga graphic omnibus`))

func set(xs []string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// VolNums: the volume / issue numbers in a title ("50th Anniversary" is not a volume; numbers in brackets count).
func VolNums(t string) map[float64]bool {
	f := reOrdinal.ReplaceAllString(Fold(t), " ")
	f = reBrackets.ReplaceAllStringFunc(f, func(m string) string {
		u := units(m)
		return " " + string(utf16.Decode(u[1:len(u)-1])) + " "
	})
	out := map[float64]bool{}
	for _, m := range reNumber.FindAllString(f, -1) {
		if n, err := strconv.ParseFloat(m, 64); err == nil && n < 1000 {
			out[n] = true
		}
	}
	for _, m := range reNumWord.FindAllStringSubmatch(f, -1) {
		out[numWords[m[1]]] = true
	}
	for n := range volMarkers(t) {
		out[n] = true
	}
	return out
}

// volMarkers: volume markers util.js does not read, so the crawler's rules differ from the web app's here (match_test.go):
// CJK 上 / 中 / 下 alone in brackets or as the last word ("三体（上）", "三体 下"; not inside a word: 天下), and Roman
// numerals in brackets ("Rome (II)"; bare ones are left alone: "I" is a word).
func volMarkers(t string) map[float64]bool {
	out := map[float64]bool{}
	for _, m := range reCJKVol.FindAllStringSubmatch(t, -1) {
		out[cjkVol[m[1]+m[2]]] = true
	}
	for _, m := range reRomanBr.FindAllStringSubmatch(Fold(t), -1) {
		if n := roman(m[1]); n > 0 {
			out[float64(n)] = true
		}
	}
	return out
}

var (
	reCJKVol  = regexp.MustCompile(`[（(【\[]\s*([上中下])\s*[）)】\]]|(?:^|\s)([上中下])\s*$`)
	cjkVol    = map[string]float64{"上": 1, "中": 2, "下": 3}
	reRomanBr = regexp.MustCompile(`[（(\[]\s*([ivxlc]+)\s*[）)\]]`)
	reGradeK  = regexp.MustCompile(`(?i)\b(?:grade\s*k|kindergarten)\b`)
	rePreK    = regexp.MustCompile(`(?i)\bpre-?k\b`)
)

// roman: the value of a lower-case Roman numeral (0 if it is not a well-formed one below 400).
func roman(s string) int {
	v := map[byte]int{'i': 1, 'v': 5, 'x': 10, 'l': 50, 'c': 100}
	n := 0
	for i := 0; i < len(s); i++ {
		c := v[s[i]]
		if i+1 < len(s) && v[s[i+1]] > c {
			n -= c
		} else {
			n += c
		}
	}
	if n <= 0 || n >= 400 || toRoman(n) != s {
		return 0
	}
	return n
}

func toRoman(n int) string {
	vals := []int{100, 90, 50, 40, 10, 9, 5, 4, 1}
	syms := []string{"c", "xc", "l", "xl", "x", "ix", "v", "iv", "i"}
	out := ""
	for i, v := range vals {
		for n >= v {
			out += syms[i]
			n -= v
		}
	}
	return out
}

// subVols: the volume or grade numbers in a subtitle ("Book 2", "Grade 3", "Grade K" = 0, "Pre-K" = -1).
func subVols(s string) map[float64]bool {
	out := VolNums(s)
	if reGradeK.MatchString(s) {
		out[0] = true
	}
	if rePreK.MatchString(s) {
		out[-1] = true
	}
	return out
}

func tokset(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range words(s) {
		if !subNoise[w] && !reDigits.MatchString(w) {
			out[w] = true
		}
	}
	return out
}

func tailTokens(t string) map[string]bool {
	full := stripBrackets(Fold(t))
	if loc := reSep.FindStringIndex(full); loc != nil {
		return tokset(full[loc[0]:])
	}
	return tokset("")
}

func subTokens(r Rec) map[string]bool {
	out := tailTokens(r.Title)
	for w := range tokset(stripBrackets(Fold(r.Subtitle))) {
		out[w] = true
	}
	return out
}

func common(x, y map[string]bool) int {
	n := 0
	for w := range x {
		if y[w] {
			n++
		}
	}
	return n
}

func disjoint(x, y map[string]bool) bool {
	return len(x) > 0 && len(y) > 0 && float64(common(x, y))/float64(min(len(x), len(y))) <= 0.5
}

func sameSet(x, y map[float64]bool) bool {
	if len(x) != len(y) {
		return false
	}
	for v := range x {
		if !y[v] {
			return false
		}
	}
	return true
}

func flat(t string) string { return strings.Join(words(stripBrackets(Fold(t))), " ") }

// blurb: words that make a subtitle describe an edition rather than name a book.
var blurb = set(strings.Fields(`edition editions illustrated illustrations annotated edited editor introduction notes translated
translation version unabridged abridged complete original revised anniversary deluxe collectors classic classics penguin
enriched html manuscript with by`))

// distinctSubtitles: both subtitles name something (not an edition blurb) and have no word in common.
// blurbish: the subtitle reads as an edition blurb (brackets included: "(2014 Edition)").
func blurbish(s string) bool {
	for _, w := range words(Fold(s)) {
		if blurb[w] {
			return true
		}
	}
	return false
}

func distinctSubtitles(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	for _, s := range []string{a, b} {
		for _, w := range words(stripBrackets(Fold(s))) {
			if blurb[w] {
				return false
			}
		}
	}
	x, y := tokset(stripBrackets(Fold(a))), tokset(stripBrackets(Fold(b)))
	return len(x) > 0 && len(y) > 0 && common(x, y) == 0
}

// SameWork: one work unless different series positions, different volume numbers, or different (non-boilerplate) subtitles.
func SameWork(a, b Rec) bool {
	if TitleKey(a.Title) != TitleKey(b.Title) {
		return false
	}
	if a.SeriesPos != nil && b.SeriesPos != nil && *a.SeriesPos != *b.SeriesPos {
		return false
	}
	na, nb := VolNums(a.Title), VolNums(b.Title)
	if len(na) > 0 && len(nb) > 0 && !sameSet(na, nb) {
		return false
	}
	if (len(na) == 0) != (len(nb) == 0) {
		t := b.Title
		if len(na) > 0 {
			t = a.Title
		}
		if len(VolNums(stripBrackets(t))) > 0 { // "Garfield: Full Course, Volume 4" is not the plain "Garfield"
			return false
		}
	}
	if flat(a.Title) == flat(b.Title) {
		// The very same title: one work, unless both carry a real subtitle and the two share no word ("Libby Loves
		// Science: Mix and Measure" / "…: States of Matter", "The Hallowed Isle: The Book of the Sword" / "…of the Spear").
		// A subtitle that reads as an edition blurb ("A Penguin Enriched eBook Classic", "HTML Edition") never splits.
		// Likewise when both subtitles number a volume or grade and the numbers differ ("Century: Book 1" / "Book 2",
		// "Summer Before: Grade 2" / "Grade K"). These are where the crawler deliberately differs from the web app's
		// util.js (see match_test.go).
		if va, vb := subVols(a.Subtitle), subVols(b.Subtitle); len(va) > 0 && len(vb) > 0 && !sameSet(va, vb) &&
			!blurbish(a.Subtitle) && !blurbish(b.Subtitle) { // "Revised Edition with Over 175 Recipes" is an edition
			return false
		}
		return !distinctSubtitles(a.Subtitle, b.Subtitle)
	}
	if disjoint(tailTokens(a.Title), tailTokens(b.Title)) {
		return false
	}
	sa, sb := subTokens(a), subTokens(b)
	if len(sa) > 0 && len(sb) > 0 && float64(common(sa, sb))/float64(min(len(sa), len(sb))) <= 0.5 {
		return false
	}
	return true
}

// Cluster groups items: same key, then same(m, r) against EVERY member of a cluster (so an unnumbered base title cannot glue
// issues 1..4 together). Input order is kept, within and across clusters.
func Cluster[T any](items []T, key func(T) string, same func(a, b T) bool) [][]T {
	groups := map[string][]int{}
	var out [][]T
	for _, r := range items {
		k := key(r)
		placed := false
		for _, ci := range groups[k] {
			ok := true
			for _, m := range out[ci] {
				if !same(m, r) {
					ok = false
					break
				}
			}
			if ok {
				out[ci] = append(out[ci], r)
				placed = true
				break
			}
		}
		if !placed {
			groups[k] = append(groups[k], len(out))
			out = append(out, []T{r})
		}
	}
	return out
}

// ------------------------------------------------------------------ twins and bundles

var stopLoose = set(strings.Fields("the a an and of or to in on for with by at mr mrs ms dr vol volume book part no"))

// IsBundle: box set, omnibus, "3 books", trilogy ...
func IsBundle(t string) bool { return reBundle.MatchString(t) }

// IsCombo: a bundle, omnibus or double / bilingual title: the single book is the better card.
func IsCombo(t string) bool { return IsBundle(t) || reSlash.MatchString(t) }

func content(t string) []string {
	var out []string
	for _, w := range TW(stripBrackets(Fold(t))) {
		w = strings.TrimSuffix(w, "s")
		if jsLen(w) > 1 && !stopLoose[w] {
			out = append(out, w)
		}
	}
	return out
}

func wordMatch(ws, ts string) bool {
	if ws == ts {
		return true
	}
	w, t := units(ws), units(ts)
	return len(w) >= 5 && len(t) >= 5 && eq16(prefix4(w), prefix4(t)) && abs(len(w)-len(t)) <= 3 &&
		(hasPrefix16(w, t) || hasPrefix16(t, w) || editLe2(w, t))
}

// SameTitleLoose: the same book under a slightly different title at the same series position (Hobbit / Hobbitus Ille, a
// bundle that contains it). Deliberately narrow.
func SameTitleLoose(a, b Rec) bool {
	for _, p := range [][2]Rec{{a, b}, {b, a}} {
		x, y := p[0], p[1]
		halves := reHalves.Split(y.Title, -1)
		if len(halves) > 1 {
			for _, h := range halves {
				yy := y
				yy.Title = h
				if sameTitleLoose1(x, yy) {
					return true
				}
			}
		}
	}
	return sameTitleLoose1(a, b)
}

func sameTitleLoose1(a, b Rec) bool {
	na, nb := VolNums(a.Title), VolNums(b.Title)
	if len(na) > 0 && len(nb) > 0 && !sameSet(na, nb) {
		return false
	}
	if IsBundle(a.Title) || IsBundle(b.Title) {
		return true
	}
	x, y := content(a.Title), content(b.Title)
	if len(x) > len(y) {
		x, y = y, x
	}
	if len(x) == 0 {
		return false
	}
	used := map[int]bool{}
	for _, w := range x {
		j := -1
		for i, t := range y {
			if !used[i] && wordMatch(w, t) {
				j = i
				break
			}
		}
		if j < 0 {
			return false
		}
		used[j] = true
	}
	return len(y)-len(x) <= 1
}
