package index

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"database/sql"
	_ "embed"
	"encoding/gob"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"gonum.org/v1/gonum/mat"

	"github.com/fenndev/shelf-crawler/internal/text"
)

// Similar-book vectors for the web app's "similar to this" (src/lib/server/similar.js reads table `embed`: 256 int8 per work).
//
//	block A  TF-IDF of title + subtitle + description (scikit-learn TfidfVectorizer settings: letters-only tokens of 3+,
//	         English stop words, min_df 3, max_df 8%, 150k features, sublinear tf, smoothed idf, L2 rows)
//	block B  binary category tokens (subjects, every BISAC prefix, audience; min_df 2, max_df 60%) * idf^0.5, L2 rows
//	X = [A, 0.35*B] -> randomized truncated SVD (256 dims, 5 power iterations) -> U*S^0.5, mean-centred, L2, int8.
//
// The fitted model (vocabularies, weights, components) is saved so works added later are embedded in the same space.
const (
	EmbDim  = 256
	wCats   = 0.35
	idfPow  = 0.5
	svdPow  = 0.5
	nIter   = 5
	oversmp = 10
)

//go:embed stopwords.txt
var stopwordsTxt string

var stopwords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(stopwordsTxt) {
		m[w] = true
	}
	return m
}()

var stopAud = map[string]string{"generalcontent": "adult", "juvenile": "juvenile", "youngadult": "ya", "adultonly": "adult"}

// Model is everything needed to embed a new work.
type Model struct {
	VocabA []string
	IdfA   []float32
	VocabB []string
	BW     []float32
	V      []float32 // (len(VocabA)+len(VocabB)) x EmbDim, row-major
	Sdiv   []float32
	Mean   []float32
	Scale  float32
	idxA   map[string]int
	idxB   map[string]int
}

func (m *Model) index() {
	m.idxA, m.idxB = map[string]int{}, map[string]int{}
	for i, w := range m.VocabA {
		m.idxA[w] = i
	}
	for i, w := range m.VocabB {
		m.idxB[w] = i
	}
}

func SaveModel(m *Model, path string) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	z := gzip.NewWriter(f)
	if err := gob.NewEncoder(z).Encode(m); err != nil {
		f.Close()
		return err
	}
	z.Close()
	f.Close()
	return os.Rename(tmp, path)
}

func LoadModel(path string) (*Model, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	var m Model
	if err := gob.NewDecoder(z).Decode(&m); err != nil {
		return nil, err
	}
	m.index()
	return &m, nil
}

// ------------------------------------------------------------------ documents

type doc struct {
	id   int
	text string
	cats []string
}

var reNonWord = regexp.MustCompile(`[^\p{L}\p{N}_]+`)

func catTok(s string) string { return strings.Trim(reNonWord.ReplaceAllString(text.Fold(s), "_"), "_") }

func catTokens(subjects, bisac []string, maturity string) []string {
	var out []string
	for _, s := range subjects {
		out = append(out, "s:"+catTok(s))
	}
	for _, b := range bisac {
		parts := strings.Split(b, " / ")
		for i := range parts {
			parts[i] = catTok(parts[i])
		}
		for i := range parts {
			out = append(out, "b:"+strings.Join(parts[:i+1], ">"))
		}
	}
	if a, ok := stopAud[maturity]; ok {
		out = append(out, "a:"+a)
	}
	return out
}

func inflate(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	r, err := zlib.NewReader(bytes.NewReader(b))
	if err != nil {
		return ""
	}
	out, _ := io.ReadAll(r)
	return string(out)
}

// docs loads (id, text, category tokens); only is nil for every work.
func docs(db *sql.DB, only map[int]bool) ([]doc, error) {
	subj, bis := map[int][]string{}, map[int][]string{}
	load := func(q string, into map[int][]string) error {
		rows, err := db.Query(q)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var b int
			var n sql.NullString
			rows.Scan(&b, &n)
			if only == nil || only[b] {
				into[b] = append(into[b], n.String)
			}
		}
		return rows.Err()
	}
	if err := load("SELECT bs.book_id, s.name FROM book_subject bs JOIN subject s ON s.id=bs.subject_id", subj); err != nil {
		return nil, err
	}
	if err := load("SELECT bt.book_id, t.name FROM book_tags bt JOIN tag t ON t.id=bt.tag_id WHERE t.type='bisac'", bis); err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT b.id, b.title, coalesce(b.subtitle,''), coalesce(b.maturity,''), t.description FROM book b LEFT JOIN book_text t ON t.book_id=b.id ORDER BY b.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []doc
	for rows.Next() {
		var id int
		var ti, st, mat string
		var d []byte
		rows.Scan(&id, &ti, &st, &mat, &d)
		if only != nil && !only[id] {
			continue
		}
		out = append(out, doc{id, ti + " " + st + " " + inflate(d), catTokens(subj[id], bis[id], mat)})
	}
	return out, rows.Err()
}

// wordsA: scikit-learn's analyzer for block A: lower, strip accents, (?u)\b[^\W\d_]{3,}\b, minus stop words.
func wordsA(s string) []string {
	f := text.Fold(s)
	var out []string
	start := -1
	letters := true
	flush := func(end int) {
		if start >= 0 && letters && len([]rune(f[start:end])) >= 3 {
			if w := f[start:end]; !stopwords[w] {
				out = append(out, w)
			}
		}
		start, letters = -1, true
	}
	for i, r := range f {
		word := unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Nl, r) || unicode.Is(unicode.No, r) || r == '_'
		if !word {
			flush(i)
			continue
		}
		if start < 0 {
			start = i
		}
		if !unicode.IsLetter(r) {
			letters = false
		}
	}
	flush(len(f))
	return out
}

// ------------------------------------------------------------------ sparse matrices (CSR, float32)

type csr struct {
	rows, cols int
	ptr        []int
	idx        []int32
	val        []float32
}

func (x *csr) row(i int) ([]int32, []float32) {
	return x.idx[x.ptr[i]:x.ptr[i+1]], x.val[x.ptr[i]:x.ptr[i+1]]
}

// mul: X (n x m) * B (m x l, row-major) -> n x l.
func (x *csr) mul(b []float32, l int) []float32 {
	out := make([]float32, x.rows*l)
	for i := 0; i < x.rows; i++ {
		ix, v := x.row(i)
		o := out[i*l : (i+1)*l]
		for k, j := range ix {
			w, bj := v[k], b[int(j)*l:(int(j)+1)*l]
			for c := range o {
				o[c] += w * bj[c]
			}
		}
	}
	return out
}

// tmul: Xᵀ (m x n) * Q (n x l) -> m x l.
func (x *csr) tmul(q []float32, l int) []float32 {
	out := make([]float32, x.cols*l)
	for i := 0; i < x.rows; i++ {
		ix, v := x.row(i)
		qi := q[i*l : (i+1)*l]
		for k, j := range ix {
			w, o := v[k], out[int(j)*l:(int(j)+1)*l]
			for c := range o {
				o[c] += w * qi[c]
			}
		}
	}
	return out
}

// orth orthonormalises the columns of Y (n x l, row-major) in place: CholeskyQR2, falling back to modified Gram-Schmidt.
func orth(y []float32, n, l int) {
	for pass := 0; pass < 2; pass++ {
		g := mat.NewSymDense(l, nil)
		acc := make([]float64, l*l)
		for i := 0; i < n; i++ {
			r := y[i*l : (i+1)*l]
			for a := 0; a < l; a++ {
				ra := float64(r[a])
				if ra == 0 {
					continue
				}
				row := acc[a*l:]
				for b := a; b < l; b++ {
					row[b] += ra * float64(r[b])
				}
			}
		}
		for a := 0; a < l; a++ {
			for b := a; b < l; b++ {
				g.SetSym(a, b, acc[a*l+b])
			}
		}
		var ch mat.Cholesky
		if !ch.Factorize(g) {
			gramSchmidt(y, n, l)
			return
		}
		var u mat.TriDense
		ch.UTo(&u)
		var inv mat.TriDense
		if inv.InverseTri(&u) != nil {
			gramSchmidt(y, n, l)
			return
		}
		// Y <- Y * U^-1
		ui := make([]float64, l*l)
		for a := 0; a < l; a++ {
			for b := a; b < l; b++ {
				ui[a*l+b] = inv.At(a, b)
			}
		}
		tmp := make([]float64, l)
		for i := 0; i < n; i++ {
			r := y[i*l : (i+1)*l]
			for b := range tmp {
				tmp[b] = 0
			}
			for a := 0; a < l; a++ {
				ra := float64(r[a])
				if ra == 0 {
					continue
				}
				row := ui[a*l:]
				for b := a; b < l; b++ {
					tmp[b] += ra * row[b]
				}
			}
			for b := range r {
				r[b] = float32(tmp[b])
			}
		}
	}
}

func gramSchmidt(y []float32, n, l int) {
	for c := 0; c < l; c++ {
		for p := 0; p < c; p++ {
			var d float64
			for i := 0; i < n; i++ {
				d += float64(y[i*l+c]) * float64(y[i*l+p])
			}
			for i := 0; i < n; i++ {
				y[i*l+c] -= float32(d) * y[i*l+p]
			}
		}
		var s float64
		for i := 0; i < n; i++ {
			s += float64(y[i*l+c]) * float64(y[i*l+c])
		}
		s = math.Sqrt(s)
		if s < 1e-12 {
			s = 1
		}
		for i := 0; i < n; i++ {
			y[i*l+c] = float32(float64(y[i*l+c]) / s)
		}
	}
}

// ------------------------------------------------------------------ fit / transform

type counts map[string]int

func (m *Model) matrix(ds []doc) *csr {
	x := &csr{rows: len(ds), cols: len(m.VocabA) + len(m.VocabB), ptr: []int{0}}
	for _, d := range ds {
		tf := map[int]float64{}
		for _, w := range wordsA(d.text) {
			if j, ok := m.idxA[w]; ok {
				tf[j]++
			}
		}
		var cols []int
		for j := range tf {
			cols = append(cols, j)
		}
		sort.Ints(cols)
		var na float64
		vals := make([]float64, len(cols))
		for k, j := range cols {
			vals[k] = (1 + math.Log(tf[j])) * float64(m.IdfA[j])
			na += vals[k] * vals[k]
		}
		na = math.Sqrt(na)
		for k, j := range cols {
			x.idx = append(x.idx, int32(j))
			x.val = append(x.val, float32(vals[k]/math.Max(na, 1e-300)))
		}
		seen := map[int]bool{}
		var bc []int
		for _, t := range d.cats {
			if j, ok := m.idxB[t]; ok && !seen[j] {
				seen[j] = true
				bc = append(bc, j)
			}
		}
		sort.Ints(bc)
		var nb float64
		for _, j := range bc {
			nb += float64(m.BW[j]) * float64(m.BW[j])
		}
		nb = math.Sqrt(nb)
		for _, j := range bc {
			x.idx = append(x.idx, int32(len(m.VocabA)+j))
			x.val = append(x.val, float32(wCats*float64(m.BW[j])/math.Max(nb, 1e-300)))
		}
		x.ptr = append(x.ptr, len(x.idx))
	}
	return x
}

// vocabulary builds a vocabulary with document-frequency limits; maxFeat > 0 keeps the most frequent terms.
func vocabulary(docsTok [][]string, minDF int, maxDF float64, maxFeat int) ([]string, map[string]int) {
	df, tf := counts{}, counts{}
	for _, ts := range docsTok {
		seen := map[string]bool{}
		for _, t := range ts {
			tf[t]++
			if !seen[t] {
				seen[t] = true
				df[t]++
			}
		}
	}
	maxCount := int(maxDF * float64(len(docsTok)))
	var keep []string
	for t, d := range df {
		if d >= minDF && d <= maxCount {
			keep = append(keep, t)
		}
	}
	if maxFeat > 0 && len(keep) > maxFeat {
		sort.Slice(keep, func(i, j int) bool {
			return tf[keep[i]] > tf[keep[j]] || (tf[keep[i]] == tf[keep[j]] && keep[i] < keep[j])
		})
		keep = keep[:maxFeat]
	}
	sort.Strings(keep)
	return keep, df
}

// Fit learns the model on every work and returns it with the embeddings (ids in order).
func Fit(db *sql.DB, logger *log.Logger) (*Model, []int, []int8, error) {
	t0 := time.Now()
	ds, err := docs(db, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	n := len(ds)
	if n < 10 {
		return nil, nil, nil, fmt.Errorf("only %d works: nothing to learn from", n)
	}
	toksA, toksB := make([][]string, n), make([][]string, n)
	for i, d := range ds {
		toksA[i], toksB[i] = wordsA(d.text), d.cats
	}
	m := &Model{}
	var dfA, dfB counts
	m.VocabA, dfA = vocabulary(toksA, 3, 0.08, 150000)
	m.VocabB, dfB = vocabulary(toksB, 2, 0.6, 0)
	m.IdfA = make([]float32, len(m.VocabA))
	for i, w := range m.VocabA {
		m.IdfA[i] = float32(math.Log(float64(1+n)/float64(1+dfA[w])) + 1)
	}
	m.BW = make([]float32, len(m.VocabB))
	for i, w := range m.VocabB {
		m.BW[i] = float32(math.Pow(math.Log(float64(n)/math.Max(float64(dfB[w]), 1)), idfPow))
	}
	m.index()
	x := m.matrix(ds)
	logger.Printf("similar: %d works, %d text terms, %d category tokens, %d non-zeros (%.0fs)", n, len(m.VocabA), len(m.VocabB), len(x.val), time.Since(t0).Seconds())

	// randomized range finder (Halko et al.), as scikit-learn's TruncatedSVD(algorithm="randomized", n_iter=5)
	k := min(EmbDim, x.cols-1, n-1)
	l := k + oversmp
	rng := rand.New(rand.NewPCG(1, 2))
	q := make([]float32, x.cols*l)
	for i := range q {
		q[i] = float32(rng.NormFloat64())
	}
	for it := 0; it < nIter; it++ {
		y := x.mul(q, l)
		orth(y, n, l)
		q = x.tmul(y, l)
		orth(q, x.cols, l)
	}
	y := x.mul(q, l)
	orth(y, n, l)                // Q: n x l
	bt := x.tmul(y, l)           // Bᵀ = Xᵀ Q: m x l
	c := mat.NewSymDense(l, nil) // B Bᵀ
	acc := make([]float64, l*l)
	for i := 0; i < x.cols; i++ {
		r := bt[i*l : (i+1)*l]
		for a := 0; a < l; a++ {
			ra := float64(r[a])
			if ra == 0 {
				continue
			}
			for b := a; b < l; b++ {
				acc[a*l+b] += ra * float64(r[b])
			}
		}
	}
	for a := 0; a < l; a++ {
		for b := a; b < l; b++ {
			c.SetSym(a, b, acc[a*l+b])
		}
	}
	var eig mat.EigenSym
	if !eig.Factorize(c, true) {
		return nil, nil, nil, fmt.Errorf("similar: eigendecomposition failed")
	}
	vals := eig.Values(nil) // ascending
	var w mat.Dense
	eig.VectorsTo(&w)
	sv := make([]float64, k)
	wk := make([]float64, l*k) // top-k eigenvectors, descending
	for j := 0; j < k; j++ {
		src := l - 1 - j
		sv[j] = math.Sqrt(math.Max(vals[src], 0))
		for a := 0; a < l; a++ {
			wk[a*k+j] = w.At(a, src)
		}
	}
	// V = Bᵀ W / S  (m x k)
	m.V = make([]float32, x.cols*k)
	for i := 0; i < x.cols; i++ {
		r := bt[i*l : (i+1)*l]
		o := m.V[i*k : (i+1)*k]
		for a := 0; a < l; a++ {
			ra := float64(r[a])
			if ra == 0 {
				continue
			}
			for j := 0; j < k; j++ {
				o[j] += float32(ra * wk[a*k+j])
			}
		}
		for j := 0; j < k; j++ {
			o[j] = float32(float64(o[j]) / math.Max(sv[j], 1e-12))
		}
	}
	m.Sdiv = make([]float32, k)
	for j := range m.Sdiv {
		m.Sdiv[j] = float32(math.Pow(sv[j], svdPow))
	}
	zs := x.mul(m.V, k) // = U S
	var total float64
	for j := 0; j < k; j++ {
		total += sv[j] * sv[j]
	}
	// mean of Zs / sdiv, then the int8 scale from the 99.99th percentile of |Z|
	m.Mean = make([]float32, k)
	mean := make([]float64, k)
	for i := 0; i < n; i++ {
		for j := 0; j < k; j++ {
			mean[j] += float64(zs[i*k+j]) / float64(m.Sdiv[j])
		}
	}
	for j := range mean {
		mean[j] /= float64(n)
		m.Mean[j] = float32(mean[j])
	}
	z := m.finish(zs, n, k)
	abs := make([]float64, len(z))
	for i, v := range z {
		abs[i] = math.Abs(float64(v))
	}
	sort.Float64s(abs)
	pos := 0.9999 * float64(len(abs)-1)
	lo := int(pos)
	p := abs[lo]
	if lo+1 < len(abs) {
		p += (abs[lo+1] - abs[lo]) * (pos - float64(lo))
	}
	m.Scale = float32(127 / p)
	ids := make([]int, n)
	for i, d := range ds {
		ids[i] = d.id
	}
	logger.Printf("similar: svd %dx%d (top singular value %.2f) in %.0fs", n, k, sv[0], time.Since(t0).Seconds())
	return m, ids, quantize(z, m.Scale), nil
}

// finish: Zs / sdiv - mean, L2-normalised rows (float).
func (m *Model) finish(zs []float32, n, k int) []float32 {
	z := make([]float32, n*k)
	for i := 0; i < n; i++ {
		var s float64
		for j := 0; j < k; j++ {
			v := float64(zs[i*k+j])/float64(m.Sdiv[j]) - float64(m.Mean[j])
			z[i*k+j] = float32(v)
			s += v * v
		}
		s = math.Max(math.Sqrt(s), 1e-6)
		for j := 0; j < k; j++ {
			z[i*k+j] = float32(float64(z[i*k+j]) / s)
		}
	}
	return z
}

func quantize(z []float32, scale float32) []int8 {
	out := make([]int8, len(z))
	for i, v := range z {
		out[i] = int8(math.Max(-127, math.Min(127, math.RoundToEven(float64(v*scale)))))
	}
	return out
}

// Embed projects works into an existing model.
func (m *Model) Embed(ds []doc) []int8 {
	k := len(m.Sdiv)
	x := m.matrix(ds)
	return quantize(m.finish(x.mul(m.V, k), len(ds), k), m.Scale)
}

func saveEmbeddings(db *sql.DB, ids []int, e []int8, k int, replace bool) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	if replace {
		if _, err := tx.Exec("DELETE FROM embed"); err != nil {
			tx.Rollback()
			return err
		}
	}
	st, err := tx.Prepare("INSERT OR REPLACE INTO embed VALUES(?,?)")
	if err != nil {
		tx.Rollback()
		return err
	}
	for i, id := range ids {
		b := make([]byte, k)
		for j := 0; j < k; j++ {
			b[j] = byte(e[i*k+j])
		}
		if _, err := st.Exec(id, b); err != nil {
			tx.Rollback()
			return err
		}
	}
	st.Close()
	v := fmt.Sprintf("%.6f", float64(time.Now().UnixNano())/1e9)
	tx.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES('embed_version', ?)", v)
	if replace {
		tx.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES('similar_built', datetime('now'))")
	}
	return tx.Commit()
}

// Refit learns a new model on every work, saves it and replaces all vectors.
func Refit(db *sql.DB, modelPath string, logger *log.Logger) error {
	m, ids, e, err := Fit(db, logger)
	if err != nil {
		return err
	}
	if err := SaveModel(m, modelPath); err != nil {
		return err
	}
	if err := saveEmbeddings(db, ids, e, len(m.Sdiv), true); err != nil {
		return err
	}
	logger.Printf("similar: saved %d vectors", len(ids))
	return nil
}

// UpdateSimilar embeds works without a vector; with no saved model it fits one on everything.
func UpdateSimilar(db *sql.DB, modelPath string, logger *log.Logger) error {
	m, err := LoadModel(modelPath)
	if err != nil {
		logger.Printf("similar: no model at %s; fitting one on every work", modelPath)
		return Refit(db, modelPath, logger)
	}
	rows, err := db.Query("SELECT id FROM book WHERE id NOT IN (SELECT book_id FROM embed)")
	if err != nil {
		return err
	}
	need := map[int]bool{}
	for rows.Next() {
		var i int
		rows.Scan(&i)
		need[i] = true
	}
	rows.Close()
	if len(need) == 0 {
		return nil
	}
	ds, err := docs(db, need)
	if err != nil {
		return err
	}
	ids := make([]int, len(ds))
	for i, d := range ds {
		ids[i] = d.id
	}
	if err := saveEmbeddings(db, ids, m.Embed(ds), len(m.Sdiv), false); err != nil {
		return err
	}
	logger.Printf("similar: embedded %d new works", len(ids))
	return nil
}
