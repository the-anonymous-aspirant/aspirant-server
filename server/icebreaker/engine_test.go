package icebreaker

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// golden.json is written by scripts/ice-breaker-golden.mjs from the client's
// engine (system_3 #15473): the JS side's board digests and solver moves.
type goldenCase struct {
	Name   string `json:"name"`
	Mode   string `json:"mode"`
	Seed   string `json:"seed"`
	Params struct {
		Width         *float64 `json:"width"`
		Height        *float64 `json:"height"`
		CellCount     *int     `json:"cellCount"`
		Falloff       *float64 `json:"falloff"`
		Impact        *Point   `json:"impact"`
		MinEdgeLength *float64 `json:"minEdgeLength"`
	} `json:"params"`
	Rules struct {
		SupportArea *float64 `json:"supportArea"`
		StartSide   string   `json:"startSide"`
		GoalSide    string   `json:"goalSide"`
		Mend        string   `json:"mend"`
	} `json:"rules"`
	Digest string  `json:"digest"`
	Pieces int     `json:"pieces"`
	Edges  int     `json:"edges"`
	Moves  *string `json:"moves"`
	Count  *int    `json:"count"`
}

func (g goldenCase) params() Params {
	p := DefaultParams()
	if v := g.Params.Width; v != nil {
		p.Width = *v
	}
	if v := g.Params.Height; v != nil {
		p.Height = *v
	}
	if v := g.Params.CellCount; v != nil {
		p.CellCount = *v
	}
	if v := g.Params.Falloff; v != nil {
		p.Falloff = *v
	}
	if v := g.Params.Impact; v != nil {
		p.Impact = &Point{X: v.X, Y: v.Y}
	}
	if v := g.Params.MinEdgeLength; v != nil {
		p.MinEdgeLength = *v
	}
	return p
}

func (g goldenCase) rules() Rules {
	r := DefaultRules()
	if v := g.Rules.SupportArea; v != nil {
		r.SupportArea = *v
	}
	if g.Rules.StartSide != "" {
		r.StartSide = g.Rules.StartSide
	}
	if g.Rules.GoalSide != "" {
		r.GoalSide = g.Rules.GoalSide
	}
	if g.Rules.Mend != "" {
		r.Mend = g.Rules.Mend
	}
	return r
}

func loadGolden(t *testing.T) []goldenCase {
	t.Helper()
	raw, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	var g struct {
		Cases []goldenCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatalf("parse golden: %v", err)
	}
	if len(g.Cases) < 10 {
		t.Fatalf("golden has %d cases, want at least the ten levels", len(g.Cases))
	}
	return g.Cases
}

func goldenByName(t *testing.T, name string) goldenCase {
	t.Helper()
	for _, c := range loadGolden(t) {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("golden has no case %q", name)
	return goldenCase{}
}

func TestRngMatchesMulberry32(t *testing.T) {
	// Values from the JS: hashSeed('') is the FNV offset basis, and
	// createRng('a')'s first draw times 2^32.
	if got := HashSeed(""); got != 0x811c9dc5 {
		t.Errorf("HashSeed(\"\") = %#x, want 0x811c9dc5", got)
	}
	if got := HashSeed("a"); got != 0xe40c292c {
		t.Errorf("HashSeed(\"a\") = %#x, want 0xe40c292c", got)
	}
	if got := NewRng("a")() * 4294967296; got != 2670119670 {
		t.Errorf("createRng('a')() * 2^32 = %v, want 2670119670", got)
	}
}

func TestBoardsMatchTheJSBitForBit(t *testing.T) {
	for _, c := range loadGolden(t) {
		b, err := GenerateBoard(c.Seed, c.params())
		if err != nil {
			t.Errorf("%s: %v", c.Name, err)
			continue
		}
		if len(b.Pieces) != c.Pieces || len(b.Edges) != c.Edges {
			t.Errorf("%s: %d pieces, %d edges; the JS has %d and %d", c.Name, len(b.Pieces), len(b.Edges), c.Pieces, c.Edges)
		}
		if got := Digest(b); got != c.Digest {
			t.Errorf("%s: board digest %s, the JS has %s", c.Name, got, c.Digest)
		}
	}
}

func TestSolverMovesReplayAsWins(t *testing.T) {
	solved := 0
	for _, c := range loadGolden(t) {
		if c.Moves == nil {
			continue
		}
		solved++
		b, err := GenerateBoard(c.Seed, c.params())
		if err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		res := Replay(b, c.rules(), *c.Moves)
		if !res.Valid || res.Moves != *c.Count {
			t.Errorf("%s: replay = %+v, want a win in %d", c.Name, res, *c.Count)
		}
	}
	if solved < 12 {
		t.Errorf("only %d golden cases carry a solution", solved)
	}
}

func TestLevelsMatchTheGoldenAndTheirMinimum(t *testing.T) {
	for _, l := range Levels {
		c := goldenByName(t, "level "+itoa(l.Level))
		if c.Mode != "level-"+itoa(l.Level) || c.Seed != l.Seed || *c.Params.CellCount != l.CellCount ||
			*c.Rules.SupportArea != l.SupportArea || c.Rules.Mend != MendWeight {
			t.Errorf("level %d: the server's row differs from levels.js (golden %+v)", l.Level, c)
		}
		if c.Count == nil || *c.Count != l.MinMoves {
			t.Errorf("level %d: the JS solver's count is not minMoves %d", l.Level, l.MinMoves)
		}
		res, err := ReplayMode(c.Mode, *c.Moves)
		if err != nil || !res.Valid || res.Moves != l.MinMoves {
			t.Errorf("level %d: ReplayMode = %+v, %v; want a win in %d", l.Level, res, err, l.MinMoves)
		}
	}
}

func TestRandomModeUsesTheDefaults(t *testing.T) {
	for _, c := range loadGolden(t) {
		if !strings.HasPrefix(c.Mode, "seed-") || c.Name == "changed cellCount" {
			continue
		}
		rd, err := RoundForMode(c.Mode)
		if err != nil {
			t.Fatalf("%s: %v", c.Mode, err)
		}
		b, _ := GenerateBoard(rd.Seed, rd.Params)
		if Digest(b) != c.Digest {
			t.Errorf("%s: random mode's board is not the JS default board", c.Mode)
		}
		if c.Moves != nil {
			if res, _ := ReplayMode(c.Mode, *c.Moves); !res.Valid {
				t.Errorf("%s: %+v", c.Mode, res)
			}
		}
	}
}

// A real win on a board with a changed cellCount replays on the mode's own
// board, where it is not a win (system_3 c101798).
func TestAWinOnAChangedBoardIsRefusedUnderItsSeedsMode(t *testing.T) {
	c := goldenByName(t, "changed cellCount")
	b, _ := GenerateBoard(c.Seed, c.params())
	if res := Replay(b, c.rules(), *c.Moves); !res.Valid {
		t.Fatalf("the changed board's own win does not replay: %+v", res)
	}
	res, err := ReplayMode(c.Mode, *c.Moves)
	if err != nil {
		t.Fatal(err)
	}
	if res.Valid {
		t.Errorf("a win on a %d-piece board was accepted as %s", *c.Params.CellCount, c.Mode)
	}
}

func TestReplayRefusals(t *testing.T) {
	c := goldenByName(t, "level 3")
	b, _ := GenerateBoard(c.Seed, c.params())
	r := c.rules()
	win := *c.Moves
	tokens := strings.Split(win, ",")
	// Find the first move onto a piece and a piece that cannot hold the
	// penguin from the bank, for the illegal-step and sink cases.
	rd := prepareRound(b, r)
	sinkFrom := -1
	label := make([]int, rd.n)
	for i := range label {
		label[i] = i
	}
	for i := 0; i < rd.n; i++ {
		if rd.isStart[i] && !rd.supports(label, i) {
			sinkFrom = i
			break
		}
	}
	notStart := -1
	for i := 0; i < rd.n; i++ {
		if !rd.isStart[i] {
			notStart = i
			break
		}
	}

	cases := []struct {
		name, moves string
		at          int
		reason      string
	}{
		{"empty", "", 0, "the moves do not reach the far bank"},
		{"unfinished", strings.Join(tokens[:len(tokens)-1], ","), len(tokens) - 1, "the moves do not reach the far bank"},
		{"move after the win", win + ",m0", len(tokens), "the level is already won"},
		{"not a step away", "m" + itoa(notStart), 0, "piece " + itoa(notStart) + " is not a step away"},
		{"no such piece", "m9999", 0, "piece 9999 is not a step away"},
		{"no such edge", "e9999", 0, "there is no edge 9999"},
		{"edge mended twice", "e0,e0", 1, "edge 0 is already mended"},
		{"malformed", "m1,x2", 1, "move 2 is not m<piece> or e<edge>"},
		{"leading zero", "m01", 0, "move 1 is not m<piece> or e<edge>"},
		{"five digits", "m10000", 0, "move 1 is not m<piece> or e<edge>"},
		{"trailing comma", win + ",", len(tokens), "move " + itoa(len(tokens)+1) + " is not m<piece> or e<edge>"},
		{"too long", strings.Repeat("e0,", MaxMovesLength/3+1), 0, "the move list is longer than 4096 characters"},
	}
	if sinkFrom >= 0 {
		cases = append(cases, struct {
			name, moves string
			at          int
			reason      string
		}{"sink", "m" + itoa(sinkFrom), 0, "the penguin sank on piece " + itoa(sinkFrom)})
	} else {
		t.Errorf("level 3 has no start piece too small to hold the penguin; pick another board for the sink case")
	}
	for _, tc := range cases {
		res := Replay(b, r, tc.moves)
		if res.Valid || res.At != tc.at || res.Reason != tc.reason {
			t.Errorf("%s: %+v, want refused at %d: %q", tc.name, res, tc.at, tc.reason)
		}
		if strings.Contains(res.Reason, "x2") {
			t.Errorf("%s: the reason quotes the submitted text", tc.name)
		}
	}
}

func TestRoundForModeRefusesOtherModes(t *testing.T) {
	for _, m := range []string{"", "level-0", "level-11", "level-01", "seed-", "seed-" + strings.Repeat("a", 25), "seed-a b", "other"} {
		if _, err := RoundForMode(m); err == nil {
			t.Errorf("mode %q resolved to a round", m)
		}
	}
}

func TestJSNumberFormatting(t *testing.T) {
	// Expected strings are what String(x) prints in JavaScript.
	for _, tc := range []struct {
		f    float64
		want string
	}{
		{0, "0"}, {100, "100"}, {-4, "-4"}, {0.1, "0.1"}, {1.5, "1.5"},
		{123456789012345680000, "123456789012345680000"}, {1e21, "1e+21"}, {1.5e22, "1.5e+22"},
		{0.000001, "0.000001"}, {1e-7, "1e-7"}, {1.25e-7, "1.25e-7"}, {3.552713678800501e-15, "3.552713678800501e-15"},
		{59.99999999999999, "59.99999999999999"}, {-0.5, "-0.5"},
	} {
		if got := jsNumber(tc.f); got != tc.want {
			t.Errorf("jsNumber(%v) = %q, want %q", tc.f, got, tc.want)
		}
	}
}

// The largest board the server builds is level 10 (76 pieces); the engine
// allows 400. Both are logged, so the PR can quote them.
func TestBoardBuildTime(t *testing.T) {
	for _, tc := range []struct {
		name, seed string
		cells      int
	}{{"level 10", "floe-10-0", 76}, {"random default", "penguin", 40}, {"engine maximum", "largest", 400}} {
		p := DefaultParams()
		p.CellCount = tc.cells
		const n = 5
		start := time.Now()
		for i := 0; i < n; i++ {
			if _, err := GenerateBoard(tc.seed, p); err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("%s (%d pieces): %.2f ms per board", tc.name, tc.cells, float64(time.Since(start).Microseconds())/1000/n)
	}
}

func BenchmarkLevel10Board(b *testing.B) {
	p := Levels[9].Params()
	for i := 0; i < b.N; i++ {
		GenerateBoard(Levels[9].Seed, p)
	}
}

func itoa(i int) string { return strconv.Itoa(i) }
