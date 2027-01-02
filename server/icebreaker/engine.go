// Package icebreaker is the server's copy of the Ice Breaker engine and rules
// (system_3 #15473), ported from aspirant-client src/lib/iceBreaker: rng.js,
// shatter.js, board.js and rules.js. The server rebuilds a board from its
// seed and replays a submitted move list before it records a score, so the
// port must reproduce the JS boards bit for bit.
//
// Two rules keep it bit-identical:
//   - Every floating-point product is wrapped in float64(). The Go spec lets
//     the compiler fuse x*y+z into one rounding (an FMA); an explicit
//     conversion forbids that ("Floating-point operators"). JavaScript never
//     fuses.
//   - Operations run in the JS order, one at a time: only + - * / and
//     math.Sqrt, each correctly rounded by IEEE 754 on both sides.
//
// testdata/golden.json, written by scripts/ice-breaker-golden.mjs from the
// client's engine, pins the result: each board's digest must match.
package icebreaker

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

// ---- rng.js ----

// HashSeed is FNV-1a over the seed's UTF-16 code units.
func HashSeed(seed string) uint32 {
	h := uint32(0x811c9dc5)
	for _, u := range utf16.Encode([]rune(seed)) {
		h ^= uint32(u)
		h *= 0x01000193 // Math.imul: the low 32 bits of the product
	}
	return h
}

// Mulberry32 returns floats in [0, 1), each a multiple of 2^-32.
func Mulberry32(state uint32) func() float64 {
	a := state
	return func() float64 {
		a += 0x6d2b79f5
		t := a
		t = (t ^ (t >> 15)) * (t | 1)
		// t ^= t + Math.imul(...): the sum is exact in a double and ToInt32
		// keeps its low 32 bits, which is what uint32 addition wraps to.
		t ^= t + (t^(t>>7))*(t|61)
		return float64(t^(t>>14)) / 4294967296
	}
}

// NewRng is createRng: the seeded stream for a board.
func NewRng(seed string) func() float64 {
	return Mulberry32(HashSeed(seed))
}

// ---- shatter.js ----

// Point is an impact point or a site.
type Point struct {
	X, Y float64
}

// Vertex is a polygon corner and the label of the edge that leaves it: a
// board side (< 0) or the index of the neighbouring site.
type Vertex struct {
	X, Y  float64
	Label int
}

// Params are the generator's parameters (shatter.js DEFAULT_PARAMS).
type Params struct {
	Width, Height float64
	CellCount     int
	Falloff       float64
	Impact        *Point // nil: drawn from the seed
	MinEdgeLength float64
}

// DefaultParams is shatter.js DEFAULT_PARAMS.
func DefaultParams() Params {
	return Params{Width: 100, Height: 60, CellCount: 40, Falloff: 6, Impact: nil, MinEdgeLength: 1}
}

// The engine's limits (shatter.js LIMITS).
const (
	MaxCellCount = 400
	MaxFalloff   = 100
)

// Board sides as edge labels (shatter.js SIDE).
const (
	SideBottom = -1
	SideRight  = -2
	SideTop    = -3
	SideLeft   = -4
)

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// Validate is resolveParams's checks.
func (p Params) Validate() error {
	switch {
	case !finite(p.Width) || p.Width <= 0:
		return errors.New("width must be a positive number")
	case !finite(p.Height) || p.Height <= 0:
		return errors.New("height must be a positive number")
	case p.CellCount < 1 || p.CellCount > MaxCellCount:
		return fmt.Errorf("cellCount must be a whole number from 1 to %d", MaxCellCount)
	case !finite(p.Falloff) || p.Falloff < 0 || p.Falloff > MaxFalloff:
		return fmt.Errorf("falloff must be a number from 0 to %d", MaxFalloff)
	case !finite(p.MinEdgeLength) || p.MinEdgeLength < 0:
		return errors.New("minEdgeLength must be a number of at least 0")
	}
	if p.Impact != nil {
		x, y := p.Impact.X, p.Impact.Y
		if !finite(x) || !finite(y) || x < 0 || x > p.Width || y < 0 || y > p.Height {
			return errors.New("impact must be null or a point { x, y } on the board")
		}
	}
	return nil
}

// clipHalfPlane clips a convex polygon to nx*x + ny*y <= c (Sutherland-Hodgman).
func clipHalfPlane(poly []Vertex, nx, ny, c float64, label int) []Vertex {
	out := make([]Vertex, 0, len(poly)+1)
	n := len(poly)
	for k := 0; k < n; k++ {
		a := poly[k]
		b := poly[(k+1)%n]
		fa := float64(nx*a.X) + float64(ny*a.Y) - c
		fb := float64(nx*b.X) + float64(ny*b.Y) - c
		aIn := fa <= 0
		bIn := fb <= 0
		if aIn {
			out = append(out, a)
		}
		if aIn != bIn {
			t := fa / (fa - fb)
			q := Vertex{X: a.X + float64(t*(b.X-a.X)), Y: a.Y + float64(t*(b.Y-a.Y)), Label: a.Label}
			if aIn {
				q.Label = label
			}
			out = append(out, q)
		}
	}
	return out
}

// dropShortEdges drops a vertex that starts a (near) zero-length edge.
func dropShortEdges(poly []Vertex, eps2 float64) []Vertex {
	cur := poly
	changed := true
	for changed && len(cur) > 2 {
		changed = false
		for k := 0; k < len(cur); k++ {
			a := cur[k]
			b := cur[(k+1)%len(cur)]
			dx := b.X - a.X
			dy := b.Y - a.Y
			if float64(dx*dx)+float64(dy*dy) <= eps2 {
				next := make([]Vertex, 0, len(cur)-1)
				next = append(next, cur[:k]...)
				cur = append(next, cur[k+1:]...)
				changed = true
				break
			}
		}
	}
	return cur
}

func drawImpact(rng func() float64, p Params) Point {
	if p.Impact != nil {
		return *p.Impact
	}
	x := p.Width * (0.2 + float64(0.6*rng()))
	y := p.Height * (0.2 + float64(0.6*rng()))
	return Point{X: x, Y: y}
}

func drawSites(rng func() float64, p Params, impact Point) ([]Point, error) {
	W, H := p.Width, p.Height
	diag2 := float64(W*W) + float64(H*H)
	short := W
	if !(W < H) {
		short = H
	}
	spacing := 1e-3 * short
	spacing2 := spacing * spacing
	sites := make([]Point, 0, p.CellCount)
	maxAttempts := p.CellCount * 10000
	for attempt := 0; len(sites) < p.CellCount; attempt++ {
		if attempt >= maxAttempts {
			return nil, errors.New("could not place the pieces; lower cellCount or falloff")
		}
		x := float64(rng() * W)
		y := float64(rng() * H)
		dx := x - impact.X
		dy := y - impact.Y
		keep := 1 / (1 + float64(p.Falloff*(float64(dx*dx)+float64(dy*dy)))/diag2)
		if rng() >= keep {
			continue
		}
		crowded := false
		for _, s := range sites {
			sx := s.X - x
			sy := s.Y - y
			if float64(sx*sx)+float64(sy*sy) < spacing2 {
				crowded = true
				break
			}
		}
		if !crowded {
			sites = append(sites, Point{X: x, Y: y})
		}
	}
	return sites, nil
}

// Shattered is shatter()'s result.
type Shattered struct {
	Params Params
	Impact Point
	Sites  []Point
	Cells  [][]Vertex
}

// Shatter cracks the board into one convex cell per site, counter-clockwise
// with y up.
func Shatter(seed string, p Params) (*Shattered, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	rng := NewRng(seed)
	impact := drawImpact(rng, p)
	sites, err := drawSites(rng, p, impact)
	if err != nil {
		return nil, err
	}
	W, H := p.Width, p.Height
	scale := H
	if W > H {
		scale = W
	}
	eps := 1e-9 * scale
	eps2 := eps * eps
	cells := make([][]Vertex, len(sites))
	for i, si := range sites {
		poly := []Vertex{
			{X: 0, Y: 0, Label: SideBottom},
			{X: W, Y: 0, Label: SideRight},
			{X: W, Y: H, Label: SideTop},
			{X: 0, Y: H, Label: SideLeft},
		}
		for j, sj := range sites {
			if j == i {
				continue
			}
			nx := sj.X - si.X
			ny := sj.Y - si.Y
			c := (float64(sj.X*sj.X) + float64(sj.Y*sj.Y) - (float64(si.X*si.X) + float64(si.Y*si.Y))) / 2
			poly = dropShortEdges(clipHalfPlane(poly, nx, ny, c, j), eps2)
			if len(poly) < 3 {
				return nil, fmt.Errorf("piece %d vanished while clipping", i)
			}
		}
		cells[i] = poly
	}
	return &Shattered{Params: p, Impact: impact, Sites: sites, Cells: cells}, nil
}

// ---- board.js ----

// Edge is a shared edge between pieces A < B, the thing a mend acts on.
type Edge struct {
	ID, A, B int
	From, To Point
	Length   float64
}

// Piece is one shattered cell.
type Piece struct {
	ID         int
	Site       Point
	Polygon    []Vertex
	Area       float64
	Centroid   Point
	Neighbours []int
}

// Board is generateBoard()'s result.
type Board struct {
	Seed   string
	Params Params
	Impact Point
	Pieces []Piece
	Edges  []Edge
}

// PolygonArea is the signed (shoelace) area: positive counter-clockwise.
func PolygonArea(poly []Vertex) float64 {
	twice := 0.0
	for k := range poly {
		a := poly[k]
		b := poly[(k+1)%len(poly)]
		twice += float64(a.X*b.Y) - float64(b.X*a.Y)
	}
	return twice / 2
}

// PolygonCentroid is the polygon's centroid.
func PolygonCentroid(poly []Vertex) Point {
	twice, cx, cy := 0.0, 0.0, 0.0
	for k := range poly {
		a := poly[k]
		b := poly[(k+1)%len(poly)]
		cross := float64(a.X*b.Y) - float64(b.X*a.Y)
		twice += cross
		cx += float64((a.X + b.X) * cross)
		cy += float64((a.Y + b.Y) * cross)
	}
	d := float64(3 * twice)
	return Point{X: cx / d, Y: cy / d}
}

type sideEdge struct {
	from, to Point
	length   float64
}

// bisectorEdges lists a cell's neighbour-made edges in first-seen order, as a
// JS Map iterates (a repeated label keeps its place and takes the new value).
func bisectorEdges(cell []Vertex) ([]int, map[int]sideEdge) {
	order := []int{}
	byNeighbour := map[int]sideEdge{}
	for k := range cell {
		a := cell[k]
		if a.Label < 0 {
			continue
		}
		b := cell[(k+1)%len(cell)]
		dx := b.X - a.X
		dy := b.Y - a.Y
		if _, seen := byNeighbour[a.Label]; !seen {
			order = append(order, a.Label)
		}
		byNeighbour[a.Label] = sideEdge{
			from:   Point{X: a.X, Y: a.Y},
			to:     Point{X: b.X, Y: b.Y},
			length: math.Sqrt(float64(dx*dx) + float64(dy*dy)),
		}
	}
	return order, byNeighbour
}

// GenerateBoard shatters the board and builds the piece graph.
func GenerateBoard(seed string, p Params) (*Board, error) {
	s, err := Shatter(seed, p)
	if err != nil {
		return nil, err
	}
	n := len(s.Cells)
	orders := make([][]int, n)
	sides := make([]map[int]sideEdge, n)
	for i, cell := range s.Cells {
		orders[i], sides[i] = bisectorEdges(cell)
	}
	edges := []Edge{}
	neighbours := make([][]int, n)
	for a := 0; a < n; a++ {
		for _, b := range orders[a] {
			if b < a {
				continue
			}
			mine := sides[a][b]
			length := 0.0
			if theirs, ok := sides[b][a]; ok {
				length = math.Min(mine.length, theirs.length)
			}
			if !(length > s.Params.MinEdgeLength) {
				continue
			}
			edges = append(edges, Edge{ID: len(edges), A: a, B: b, From: mine.from, To: mine.to, Length: length})
			neighbours[a] = append(neighbours[a], b)
			neighbours[b] = append(neighbours[b], a)
		}
	}
	pieces := make([]Piece, n)
	for id, cell := range s.Cells {
		nb := append([]int{}, neighbours[id]...)
		sort.Ints(nb)
		pieces[id] = Piece{
			ID:         id,
			Site:       s.Sites[id],
			Polygon:    append([]Vertex{}, cell...),
			Area:       PolygonArea(cell),
			Centroid:   PolygonCentroid(cell),
			Neighbours: nb,
		}
	}
	return &Board{Seed: seed, Params: s.Params, Impact: s.Impact, Pieces: pieces, Edges: edges}, nil
}

// ---- serializeBoard, for the golden digest ----

// jsNumber formats a float64 as JavaScript's Number.prototype.toString does
// (ECMA-262 Number::toString): the shortest digits that round-trip, laid out
// plain between 1e-7 and 1e21 and in exponent form outside. Both languages
// pick the same shortest digits. JSON.stringify writes -0 as 0.
func jsNumber(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "null"
	}
	if f == 0 {
		return "0"
	}
	sign := ""
	if f < 0 {
		sign = "-"
		f = -f
	}
	e := strconv.FormatFloat(f, 'e', -1, 64) // d.ddde±XX
	mant, expText, _ := strings.Cut(e, "e")
	digits := strings.Replace(mant, ".", "", 1)
	exp, _ := strconv.Atoi(expText)
	k := len(digits)
	n := exp + 1
	var out string
	switch {
	case k <= n && n <= 21:
		out = digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		out = digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		out = "0." + strings.Repeat("0", -n) + digits
	default:
		es := "+"
		if n-1 < 0 {
			es = "-"
		}
		abs := n - 1
		if abs < 0 {
			abs = -abs
		}
		if k == 1 {
			out = digits + "e" + es + strconv.Itoa(abs)
		} else {
			out = digits[:1] + "." + digits[1:] + "e" + es + strconv.Itoa(abs)
		}
	}
	return sign + out
}

type jsWriter struct{ strings.Builder }

func (w *jsWriter) num(f float64) { w.WriteString(jsNumber(f)) }
func (w *jsWriter) int(i int)     { w.WriteString(strconv.Itoa(i)) }
func (w *jsWriter) point(p Point) {
	w.WriteString(`{"x":`)
	w.num(p.X)
	w.WriteString(`,"y":`)
	w.num(p.Y)
	w.WriteString(`}`)
}

// SerializeBoard is board.js serializeBoard (JSON.stringify of the board),
// byte for byte, with the keys in the JS construction order.
func SerializeBoard(b *Board) string {
	var w jsWriter
	seed, _ := jsonString(b.Seed)
	w.WriteString(`{"seed":` + seed + `,"params":{"width":`)
	w.num(b.Params.Width)
	w.WriteString(`,"height":`)
	w.num(b.Params.Height)
	w.WriteString(`,"cellCount":`)
	w.int(b.Params.CellCount)
	w.WriteString(`,"falloff":`)
	w.num(b.Params.Falloff)
	w.WriteString(`,"impact":`)
	if b.Params.Impact == nil {
		w.WriteString("null")
	} else {
		w.point(*b.Params.Impact)
	}
	w.WriteString(`,"minEdgeLength":`)
	w.num(b.Params.MinEdgeLength)
	w.WriteString(`},"width":`)
	w.num(b.Params.Width)
	w.WriteString(`,"height":`)
	w.num(b.Params.Height)
	w.WriteString(`,"impact":`)
	w.point(b.Impact)
	w.WriteString(`,"pieces":[`)
	for i, p := range b.Pieces {
		if i > 0 {
			w.WriteString(",")
		}
		w.WriteString(`{"id":`)
		w.int(p.ID)
		w.WriteString(`,"site":`)
		w.point(p.Site)
		w.WriteString(`,"polygon":[`)
		for k, v := range p.Polygon {
			if k > 0 {
				w.WriteString(",")
			}
			w.WriteString(`{"x":`)
			w.num(v.X)
			w.WriteString(`,"y":`)
			w.num(v.Y)
			w.WriteString(`,"label":`)
			w.int(v.Label)
			w.WriteString(`}`)
		}
		w.WriteString(`],"area":`)
		w.num(p.Area)
		w.WriteString(`,"centroid":`)
		w.point(p.Centroid)
		w.WriteString(`,"neighbours":[`)
		for k, nb := range p.Neighbours {
			if k > 0 {
				w.WriteString(",")
			}
			w.int(nb)
		}
		w.WriteString(`]}`)
	}
	w.WriteString(`],"edges":[`)
	for i, e := range b.Edges {
		if i > 0 {
			w.WriteString(",")
		}
		w.WriteString(`{"id":`)
		w.int(e.ID)
		w.WriteString(`,"a":`)
		w.int(e.A)
		w.WriteString(`,"b":`)
		w.int(e.B)
		w.WriteString(`,"from":`)
		w.point(e.From)
		w.WriteString(`,"to":`)
		w.point(e.To)
		w.WriteString(`,"length":`)
		w.num(e.Length)
		w.WriteString(`}`)
	}
	w.WriteString(`]}`)
	return w.String()
}

// jsonString quotes a seed as JSON.stringify does. Seeds reaching the server
// are [A-Za-z0-9_-] (the mode grammar) or the fixed level seeds, which need
// no escapes; anything else is refused rather than escaped differently.
func jsonString(s string) (string, error) {
	for _, r := range s {
		if r < 0x20 || r == '"' || r == '\\' || r > 0x7e {
			return "", fmt.Errorf("seed has a character this serializer does not escape")
		}
	}
	return `"` + s + `"`, nil
}

// Digest is the sha256 of SerializeBoard, hex: the golden file's key.
func Digest(b *Board) string {
	sum := sha256.Sum256([]byte(SerializeBoard(b)))
	return hex.EncodeToString(sum[:])
}
