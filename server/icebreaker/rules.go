package icebreaker

// The Ice Breaker rules, ported from aspirant-client src/lib/iceBreaker
// rules.js (system_3 #15471), and the ten fixed levels from levels.js.
//
// The penguin starts on the start bank, off the board, and wins by standing
// on a piece that touches the far bank. Each turn it moves one tile or mends
// one shared edge; both count as one move. A piece holds the penguin when its
// group's area reaches SupportArea, summed in ascending piece id order as the
// JS sums it. Moving onto a piece that cannot hold it sinks the penguin.

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Mend modes (rules.js MEND_MODES).
const (
	MendWeight = "weight" // a group shares its weight; the penguin moves piece by piece
	MendTile   = "tile"   // a group is one tile
)

// Rules are rules.js's rule parameters.
type Rules struct {
	SupportArea float64
	StartSide   string
	GoalSide    string
	Mend        string
}

// DefaultRules is rules.js DEFAULT_RULES.
func DefaultRules() Rules {
	return Rules{SupportArea: 150, StartSide: "left", GoalSide: "right", Mend: MendWeight}
}

var sideLabels = map[string]int{"left": SideLeft, "right": SideRight, "top": SideTop, "bottom": SideBottom}

// Validate is resolveRules's checks.
func (r Rules) Validate() error {
	switch {
	case !finite(r.SupportArea) || r.SupportArea <= 0:
		return errors.New("supportArea must be a positive number")
	case sideLabels[r.StartSide] == 0:
		return errors.New("startSide must be one of left, right, top, bottom")
	case sideLabels[r.GoalSide] == 0:
		return errors.New("goalSide must be one of left, right, top, bottom")
	case r.StartSide == r.GoalSide:
		return errors.New("startSide and goalSide must differ")
	case r.Mend != MendWeight && r.Mend != MendTile:
		return errors.New("mend must be one of weight, tile")
	}
	return nil
}

// Bank is where the penguin is before its first move (rules.js BANK).
const Bank = -1

// SidePieces lists the pieces touching a side along an edge longer than the
// board's minEdgeLength, in ascending id order.
func SidePieces(b *Board, side string) []int {
	label := sideLabels[side]
	out := []int{}
	for _, piece := range b.Pieces {
		poly := piece.Polygon
		for k := range poly {
			if poly[k].Label != label {
				continue
			}
			next := poly[(k+1)%len(poly)]
			dx := next.X - poly[k].X
			dy := next.Y - poly[k].Y
			if math.Sqrt(float64(dx*dx)+float64(dy*dy)) > b.Params.MinEdgeLength {
				out = append(out, piece.ID)
				break
			}
		}
	}
	return out
}

type round struct {
	rules      Rules
	n          int
	areas      []float64
	neighbours [][]int
	edges      [][2]int
	isStart    []bool
	isGoal     []bool
}

func prepareRound(b *Board, r Rules) *round {
	n := len(b.Pieces)
	rd := &round{rules: r, n: n, areas: make([]float64, n), neighbours: make([][]int, n),
		edges: make([][2]int, len(b.Edges)), isStart: make([]bool, n), isGoal: make([]bool, n)}
	for i, p := range b.Pieces {
		rd.areas[i] = p.Area
		rd.neighbours[i] = p.Neighbours
	}
	for i, e := range b.Edges {
		rd.edges[i] = [2]int{e.A, e.B}
	}
	for _, i := range SidePieces(b, r.StartSide) {
		rd.isStart[i] = true
	}
	for _, i := range SidePieces(b, r.GoalSide) {
		rd.isGoal[i] = true
	}
	return rd
}

// groupArea sums the group's areas in ascending piece id order.
func (rd *round) groupArea(label []int, piece int) float64 {
	g := label[piece]
	sum := 0.0
	for i := 0; i < rd.n; i++ {
		if label[i] == g {
			sum += rd.areas[i]
		}
	}
	return sum
}

func (rd *round) supports(label []int, piece int) bool {
	return rd.groupArea(label, piece) >= rd.rules.SupportArea
}

func (rd *round) groupHas(label []int, piece int, flags []bool) bool {
	g := label[piece]
	for i := 0; i < rd.n; i++ {
		if label[i] == g && flags[i] {
			return true
		}
	}
	return false
}

func (rd *round) groupsAdjacent(label []int, a, b int) bool {
	ga, gb := label[a], label[b]
	for _, e := range rd.edges {
		x, y := e[0], e[1]
		if (label[x] == ga && label[y] == gb) || (label[x] == gb && label[y] == ga) {
			return true
		}
	}
	return false
}

func (rd *round) canStep(label []int, from, to int) bool {
	if to < 0 || to >= rd.n {
		return false
	}
	if rd.rules.Mend == MendTile {
		if from == Bank {
			return rd.groupHas(label, to, rd.isStart)
		}
		return label[from] != label[to] && rd.groupsAdjacent(label, from, to)
	}
	if from == Bank {
		return rd.isStart[to]
	}
	if to == from {
		return false
	}
	for _, nb := range rd.neighbours[from] {
		if nb == to {
			return true
		}
	}
	return false
}

func (rd *round) hasWon(label []int, position int) bool {
	if position == Bank {
		return false
	}
	if rd.rules.Mend == MendTile {
		return rd.groupHas(label, position, rd.isGoal)
	}
	return rd.isGoal[position]
}

func joinLabels(label []int, a, b int) []int {
	la, lb := label[a], label[b]
	if la == lb {
		return label
	}
	keep, drop := la, lb
	if lb < la {
		keep, drop = lb, la
	}
	out := append([]int{}, label...)
	for i := range out {
		if out[i] == drop {
			out[i] = keep
		}
	}
	return out
}

// MaxMovesLength bounds a submitted move string before it is split. The
// longest level's fewest moves is 12; this leaves room for hundreds.
const MaxMovesLength = 4096

var moveToken = regexp.MustCompile(`^([me])(0|[1-9][0-9]{0,3})$`)

// Result is a replay's verdict. When Valid is false, At is the zero-based
// index of the refused move and Reason is a fixed sentence that never quotes
// the submitted text.
type Result struct {
	Valid  bool
	Moves  int
	At     int
	Reason string
}

type step struct {
	mend bool
	id   int
}

func readMoves(text string) ([]step, *Result) {
	if len(text) > MaxMovesLength {
		return nil, &Result{At: 0, Reason: fmt.Sprintf("the move list is longer than %d characters", MaxMovesLength)}
	}
	if text == "" {
		return nil, nil
	}
	tokens := strings.Split(text, ",")
	steps := make([]step, 0, len(tokens))
	for i, tok := range tokens {
		m := moveToken.FindStringSubmatch(tok)
		if m == nil {
			return nil, &Result{At: i, Reason: fmt.Sprintf("move %d is not m<piece> or e<edge>", i+1)}
		}
		id, _ := strconv.Atoi(m[2])
		steps = append(steps, step{mend: m[1] == "e", id: id})
	}
	return steps, nil
}

// Replay plays a move string from a fresh board (rules.js replay). It is
// valid only if every move is legal, none sinks and the last one wins; then
// Moves is the score.
func Replay(b *Board, r Rules, text string) Result {
	if err := r.Validate(); err != nil {
		return Result{Reason: err.Error()}
	}
	steps, refused := readMoves(text)
	if refused != nil {
		return *refused
	}
	rd := prepareRound(b, r)
	label := make([]int, rd.n)
	for i := range label {
		label[i] = i
	}
	position, moves, won := Bank, 0, false
	for i, s := range steps {
		if won {
			return Result{At: i, Reason: "the level is already won"}
		}
		if s.mend {
			if s.id >= len(rd.edges) {
				return Result{At: i, Reason: fmt.Sprintf("there is no edge %d", s.id)}
			}
			a, bb := rd.edges[s.id][0], rd.edges[s.id][1]
			if label[a] == label[bb] {
				return Result{At: i, Reason: fmt.Sprintf("edge %d is already mended", s.id)}
			}
			label = joinLabels(label, a, bb)
			moves++
			won = rd.hasWon(label, position)
			continue
		}
		if !rd.canStep(label, position, s.id) {
			return Result{At: i, Reason: fmt.Sprintf("piece %d is not a step away", s.id)}
		}
		if !rd.supports(label, s.id) {
			return Result{At: i, Reason: fmt.Sprintf("the penguin sank on piece %d", s.id)}
		}
		position = s.id
		moves++
		won = rd.hasWon(label, position)
	}
	if !won {
		return Result{At: len(steps), Reason: "the moves do not reach the far bank"}
	}
	return Result{Valid: true, Moves: moves}
}

// ---- levels.js ----

// Level is one fixed board: a seed, its cellCount (the other parameters are
// the defaults), its support threshold, and the proven fewest moves.
type Level struct {
	Level       int
	Seed        string
	CellCount   int
	SupportArea float64
	MinMoves    int
}

// Levels mirrors levels.js LEVELS. Changing a row changes that level's board,
// and the client and this table must change together: the golden test reads
// both.
var Levels = []Level{
	{1, "floe-1-1", 12, 400, 3},
	{2, "floe-2-1", 18, 333, 5},
	{3, "floe-3-0", 24, 300, 7},
	{4, "floe-4-3", 30, 300, 7},
	{5, "floe-5-4", 36, 283, 10},
	{6, "floe-6-1", 44, 259, 10},
	{7, "floe-7-3", 52, 242, 11},
	{8, "floe-8-0", 60, 230, 11},
	{9, "floe-9-0", 68, 212, 12},
	{10, "floe-10-0", 76, 197, 12},
}

// Params returns the level's board parameters.
func (l Level) Params() Params {
	p := DefaultParams()
	p.CellCount = l.CellCount
	return p
}

// Rules returns the level's rules.
func (l Level) Rules() Rules {
	r := DefaultRules()
	r.SupportArea = l.SupportArea
	r.Mend = MendWeight
	return r
}

var modePattern = regexp.MustCompile(`^(?:level-(10|[1-9])|seed-([A-Za-z0-9_-]{1,24}))$`)

// Round names the board and rules a leaderboard mode is played on. They come
// only from the mode: a level's stored row, or random mode's defaults for
// seed-<s>. Nothing a player sends goes into the board (system_3 c101798).
type Round struct {
	Seed   string
	Params Params
	Rules  Rules
}

// RoundForMode resolves a mode (level-1..level-10 or seed-<1-24 of
// A-Za-z0-9_->) to its round.
func RoundForMode(mode string) (Round, error) {
	m := modePattern.FindStringSubmatch(mode)
	if m == nil {
		return Round{}, errors.New("the mode names no Ice Breaker board")
	}
	if m[1] != "" {
		n, _ := strconv.Atoi(m[1])
		l := Levels[n-1]
		return Round{Seed: l.Seed, Params: l.Params(), Rules: l.Rules()}, nil
	}
	return Round{Seed: m[2], Params: DefaultParams(), Rules: DefaultRules()}, nil
}

// ReplayMode builds the mode's board and replays the moves on it.
func ReplayMode(mode, moves string) (Result, error) {
	rd, err := RoundForMode(mode)
	if err != nil {
		return Result{}, err
	}
	// Refuse an over-long list before building the board.
	if len(moves) > MaxMovesLength {
		_, refused := readMoves(moves)
		return *refused, nil
	}
	b, err := GenerateBoard(rd.Seed, rd.Params)
	if err != nil {
		return Result{}, err
	}
	return Replay(b, rd.Rules, moves), nil
}
