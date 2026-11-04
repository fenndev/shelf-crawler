// Package text holds the normalisation rules every other package agrees on: folding, work / author keys, ISBNs,
// HTML clean-up, reading levels, series keys. They match the original Python pipeline exactly (golden tests in
// text_test.go were generated from it), because book identity in existing databases depends on them.
package text

import (
	"html"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// ws is Python's Unicode \s (Go's \s is ASCII only).
const ws = `[\t\n\v\f\r \x1c-\x1f\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}]`

// Fold: NFKD, drop combining marks, lower case.
func Fold(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range norm.NFKD.String(s) {
		if norm.NFKD.PropertiesString(string(r)).CCC() != 0 {
			continue
		}
		b.WriteString(pyLower(r))
	}
	return b.String()
}

// pyLower lower-cases one rune like Python's str.lower (İ becomes "i̇", two runes).
func pyLower(r rune) string {
	if r == 'İ' {
		return "i̇"
	}
	return string(unicode.ToLower(r))
}

var (
	reBracket   = regexp.MustCompile(ws + `*[(\[][^)\]]*[)\]]`)
	reNonAlnum  = regexp.MustCompile(`[^a-z0-9 ]+`)
	reNonAlnumS = regexp.MustCompile(`[^a-z0-9]+`)
	reArticle   = regexp.MustCompile(`^(the|a|an) `)
	reSpaces    = regexp.MustCompile(ws + `+`)
	genericSub  = regexp.MustCompile(`^(a |an |the )?(novel|memoir|thriller|mystery|stories|story|short stories|romance|` +
		`a novel of .*|novella|a novella|essays|poems|a memoir|a thriller|a mystery|a love story|` +
		`unabridged|illustrated|large print|a gripping .*|a totally .*|an? .*novel)$`)
)

// Strip is Python's str.strip() (Unicode whitespace).
func Strip(s string) string { return strings.TrimFunc(s, isPySpace) }

func isPySpace(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }

// Fields is Python's str.split() with no argument.
func Fields(s string) []string { return strings.FieldsFunc(s, isPySpace) }

// NormWorkTitle: folded title (+ non-generic subtitle) without brackets, punctuation or a leading article.
func NormWorkTitle(title, subtitle string) string {
	t := reBracket.ReplaceAllString(Fold(title), " ")
	if st := Strip(Fold(subtitle)); st != "" && !genericSub.MatchString(st) {
		t = t + " " + reBracket.ReplaceAllString(st, " ")
	}
	t = strings.ReplaceAll(t, "&", " and ")
	t = reNonAlnum.ReplaceAllString(t, "")
	t = reArticle.ReplaceAllString(Strip(t), "")
	return Strip(reSpaces.ReplaceAllString(t, " "))
}

// NormAuthor: "Last, First" -> "first last", punctuation dropped, initials glued ("J. R. R." -> "jrr").
func NormAuthor(a string) string {
	a = Fold(a)
	if i := strings.Index(a, ","); i >= 0 {
		a = Strip(a[i+1:]) + " " + Strip(a[:i])
	}
	a = reNonAlnum.ReplaceAllString(strings.ReplaceAll(a, ".", ""), " ")
	var out []string
	buf := ""
	for _, t := range Fields(a) {
		if len([]rune(t)) == 1 {
			buf += t
			continue
		}
		if buf != "" {
			out = append(out, buf)
			buf = ""
		}
		out = append(out, t)
	}
	if buf != "" {
		out = append(out, buf)
	}
	return strings.Join(out, " ")
}

var reNotISBN = regexp.MustCompile(`[^0-9Xx]`)

// ISBN13 normalises an ISBN-10/13 to ISBN-13, "" when it is neither.
func ISBN13(x string) string {
	x = strings.ToUpper(reNotISBN.ReplaceAllString(x, ""))
	if len(x) == 13 && isDigits(x) {
		return x
	}
	if len(x) == 10 {
		core := "978" + x[:9]
		if !isDigits(x[:9]) {
			return ""
		}
		s := 0
		for i, c := range core {
			w := 1
			if i%2 == 1 {
				w = 3
			}
			s += int(c-'0') * w
		}
		return core + strconv.Itoa((10-s%10)%10)
	}
	return ""
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

// NormKey: folded, runs of non [a-z0-9] become one space.
func NormKey(s string) string { return Strip(reNonAlnumS.ReplaceAllString(Fold(s), " ")) }

// SortTitle / SortAuthor are the A-Z sort keys.
func SortTitle(t string) string {
	s := reArticle.ReplaceAllString(NormKey(t), "")
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

func SortAuthor(a string) string {
	t := Fields(NormAuthor(a))
	if len(t) == 0 {
		return ""
	}
	s := Strip(t[len(t)-1] + " " + strings.Join(t[:len(t)-1], " "))
	if len(s) > 60 {
		s = s[:60]
	}
	return s
}

// NiceBisac title-cases all-caps BISAC segments ("FICTION / Fantasy / EPIC" -> "Fiction / Fantasy / Epic").
func NiceBisac(d string) string {
	parts := strings.Split(d, " / ")
	for i, p := range parts {
		p = Strip(p)
		if pyIsUpper(p) {
			p = PyTitle(p)
		}
		parts[i] = p
	}
	return strings.Join(parts, " / ")
}

func isCased(r rune) bool { return unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r) }

func pyIsUpper(s string) bool {
	cased := false
	for _, r := range s {
		if unicode.IsLower(r) || unicode.IsTitle(r) {
			return false
		}
		if unicode.IsUpper(r) {
			cased = true
		}
	}
	return cased
}

// PyTitle is Python's str.title(): upper-case a letter after an uncased character, lower-case it after a cased one.
func PyTitle(s string) string {
	var b strings.Builder
	prev := false
	for _, r := range s {
		if prev {
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteRune(unicode.ToTitle(r))
		}
		prev = isCased(r)
	}
	return b.String()
}

// TrimDesc cuts a description to ~1100 characters at a sentence end when there is one late enough.
func TrimDesc(d string) string {
	const limit = 1100
	r := []rune(d)
	if len(r) <= limit {
		return d
	}
	cut := r[:limit]
	cs := string(cut)
	m := -1
	for _, sep := range []string{". ", "! ", "? "} {
		if i := strings.LastIndex(cs, sep); i >= 0 {
			if ri := len([]rune(cs[:i])); ri > m {
				m = ri
			}
		}
	}
	if float64(m) > limit*0.6 {
		return string(cut[:m+1])
	}
	return rsplitSpace(cs) + "…"
}

// rsplitSpace is s.rsplit(" ", 1)[0].
func rsplitSpace(s string) string {
	if i := strings.LastIndex(s, " "); i >= 0 {
		return s[:i]
	}
	return s
}

// Deletes: the word and every one-character deletion of it (SymSpell index), for words of 4+ characters.
func Deletes(t string) []string {
	out := map[string]bool{t: true}
	r := []rune(t)
	if len(r) >= 4 {
		for i := range r {
			out[string(r[:i])+string(r[i+1:])] = true
		}
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	return keys
}

var reToken = regexp.MustCompile(`[\p{L}\p{N}]+`)

// Toks: folded word tokens (Python [^\W_]+).
func Toks(s string) []string { return reToken.FindAllString(Fold(s), -1) }

var (
	reBlockEnd = regexp.MustCompile(`(?i)</(p|div|li|h[0-9])>|<br` + ws + `*/?>`)
	reTag      = regexp.MustCompile(`<[^>]+>`)
)

// CleanHTML: description HTML -> plain text, capped at 2000 characters.
func CleanHTML(s string) string {
	if s == "" {
		return ""
	}
	s = reBlockEnd.ReplaceAllString(s, " ")
	s = reTag.ReplaceAllString(s, "")
	s = Unescape(s)
	s = Strip(reSpaces.ReplaceAllString(s, " "))
	if r := []rune(s); len(r) > 2000 {
		s = rsplitSpace(string(r[:2000])) + "…"
	}
	return s
}

// Unescape decodes HTML entities (Python html.unescape).
func Unescape(s string) string {
	if !strings.Contains(s, "&") {
		return s
	}
	return html.UnescapeString(s)
}

// Level is one OverDrive reading-level entry.
type Level struct {
	ID    string `json:"id"`
	Value any    `json:"value"`
}

var (
	reDigits   = regexp.MustCompile(`[0-9]+`)
	reInterest = regexp.MustCompile(`\(([A-Z+]+)\)`)
	reNumber   = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
)

func grade(g string) (float64, bool) {
	g = strings.ToUpper(Strip(g))
	if g == "K" || g == "PK" || g == "PREK" {
		return 0, true
	}
	if reNumber.MatchString(g) {
		f, _ := strconv.ParseFloat(g, 64)
		return f, true
	}
	return 0, false
}

func levelValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return ""
	}
}

// ParseLevels -> grade (ATOS, else the middle of the reading-level range; -1 when none), lexile (nil when none), interest code.
func ParseLevels(levels []Level) (float64, *int, *string) {
	var g, rl *float64
	var lexile *int
	var interest *string
	for _, lv := range levels {
		val := levelValue(lv.Value)
		switch lv.ID {
		case "atos":
			if f, err := strconv.ParseFloat(Strip(val), 64); err == nil {
				g = &f
			}
		case "lexile":
			if strings.HasPrefix(strings.ToUpper(val), "BR") {
				z := 0
				lexile = &z
			} else if m := reDigits.FindString(val); m != "" {
				n, _ := strconv.Atoi(m)
				lexile = &n
			} else {
				lexile = nil
			}
		case "interest-level":
			if m := reInterest.FindStringSubmatch(val); m != nil {
				s := m[1]
				interest = &s
			} else {
				interest = nil
			}
		case "reading-level":
			lo, hi, _ := strings.Cut(val, "-")
			if hi == "" {
				hi = lo
			}
			a, ok1 := grade(lo)
			b, ok2 := grade(hi)
			if ok1 && ok2 {
				m := (a + b) / 2
				rl = &m
			}
		}
	}
	if g == nil {
		g = rl
	}
	if g == nil {
		return -1, lexile, interest
	}
	return *g, lexile, interest
}

var (
	reSeriesParen = regexp.MustCompile(`\((?:the` + ws + `+)?(?:series|saga|trilogy)\)`)
	reSeriesTail  = regexp.MustCompile(ws + `+(series|saga|trilogy|novels?|books?|cycle|quartet|quintet|duology|universe|collection|chronicles? series)$`)
	reSeriesThe   = regexp.MustCompile(ws + `+(the)$`)
)

// SeriesNorm folds series-name variants ("The Discworld Series", "Discworld (Series)") to one key.
func SeriesNorm(name string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(Unescape(name)) {
		if r < 128 {
			b.WriteRune(r)
		}
	}
	s := strings.ToLower(b.String())
	s = reSeriesParen.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, "&", " and ")
	s = Strip(reNonAlnumS.ReplaceAllString(s, " "))
	s = reArticle.ReplaceAllString(s, "")
	for i := 0; i < 2; i++ {
		s = reSeriesTail.ReplaceAllString(s, "")
	}
	return reSeriesThe.ReplaceAllString(s, "")
}

var (
	reNum      = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)`)
	rePosTitle = regexp.MustCompile(`(?i)(?:#|\bbook` + ws + `+|\bvol(?:ume|\.)?` + ws + `+)([0-9]+(?:\.[0-9]+)?)\b`)
	posWords   = map[string]float64{}
	rePosWord  *regexp.Regexp
)

func init() {
	w := strings.Fields("one two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen")
	for i, x := range w {
		posWords[x] = float64(i + 1)
	}
	rePosWord = regexp.MustCompile(`(?i)\bbook` + ws + `+(` + strings.Join(w, "|") + `)\b`)
}

// ParsePos: reading-order string ("3", "3.5", "1-3", "Volume 2") -> first number, else "#3" / "Book 3" / "Book Three" in the title.
func ParsePos(order, title string) *float64 {
	if order != "" {
		if m := reNum.FindString(order); m != "" {
			f, _ := strconv.ParseFloat(m, 64)
			return &f
		}
	}
	if m := rePosTitle.FindStringSubmatch(title); m != nil {
		if f, _ := strconv.ParseFloat(m[1], 64); f < 200 {
			return &f
		}
	}
	if m := rePosWord.FindStringSubmatch(title); m != nil {
		f := posWords[strings.ToLower(m[1])]
		return &f
	}
	return nil
}

var reCover = regexp.MustCompile(`(?i)ImageType-[0-9]+/([A-Za-z0-9_-]+)/((?:[A-Za-z0-9_]{3}/[A-Za-z0-9_]{3}/[A-Za-z0-9_]{2}/)?)\{([0-9A-Fa-f-]+)\}img`)

// CoverCode: OverDrive cover URL -> (bucket, reserve id); the web app rebuilds the URL from them. ok=false when it doesn't parse.
func CoverCode(url string) (cov, rid string, ok bool) {
	m := reCover.FindStringSubmatch(url)
	if m == nil {
		return "", "", false
	}
	cov = m[1]
	if m[2] != "" {
		cov += "!"
	}
	return cov, strings.ToLower(m[3]), true
}

// Log1p100 is int(100 * log1p(x)), the popularity score.
func Log1p100(x float64) int { return int(100 * math.Log1p(x)) }
