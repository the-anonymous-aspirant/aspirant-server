#!/usr/bin/env node
// Writes server/icebreaker/testdata/golden.json from the client's Ice Breaker
// engine, so the Go port (server/icebreaker) is checked against the JS that
// players run (system_3 #15473).
//
//   node scripts/ice-breaker-golden.mjs <aspirant-client checkout> [out]
//
// For each case it records the board's sha256 over serializeBoard (the JS
// JSON.stringify of the board), its piece and edge counts, and the solver's
// optimal move string with its count. Re-run it whenever the client's
// src/lib/iceBreaker changes, and commit the result with the port's change.

import { createHash } from 'node:crypto';
import { execFileSync } from 'node:child_process';
import { writeFileSync } from 'node:fs';
import { resolve, join } from 'node:path';
import { pathToFileURL } from 'node:url';

const client = process.argv[2];
if (!client) {
  console.error('usage: node scripts/ice-breaker-golden.mjs <aspirant-client checkout> [out]');
  process.exit(2);
}
const out = process.argv[3] ?? 'server/icebreaker/testdata/golden.json';
const lib = join(resolve(client), 'src/lib/iceBreaker');
const load = (name) => import(pathToFileURL(join(lib, name)).href);

const { generateBoard, serializeBoard } = await load('board.js');
const { LEVELS, levelMode } = await load('levels.js');
const { solve } = await load('solver.js');

const commit = execFileSync('git', ['-C', client, 'rev-parse', 'HEAD'], { encoding: 'utf8' }).trim();

const cases = [];
// Levels get the solver's default bound (each is proven winnable). Other cases get a
// bounded search: a case the bound cuts off records no moves.
const OTHER_MAX_STATES = 20000;

function add(name, seed, params, rules, { solveIt = true, mode = null, maxStates = OTHER_MAX_STATES } = {}) {
  const board = generateBoard(seed, params);
  const digest = createHash('sha256').update(serializeBoard(board)).digest('hex');
  const entry = {
    name,
    mode,
    seed,
    params,
    rules,
    digest,
    pieces: board.pieces.length,
    edges: board.edges.length,
    moves: null,
    count: null,
  };
  if (solveIt) {
    const s = solve(board, rules, { maxStates });
    if (s.solved) {
      entry.moves = s.moves;
      entry.count = s.minMoves;
    }
  }
  cases.push(entry);
  console.log(`${name}: ${entry.pieces} pieces, ${entry.edges} edges, count ${entry.count}`);
}

for (const l of LEVELS) {
  add(`level ${l.level}`, l.seed, { ...l.params }, { ...l.rules }, {
    mode: levelMode(l.level),
    maxStates: 200000,
  });
}
// Random mode: the engine's default parameters and rules.
for (const seed of ['penguin', 'floe', 'Z9_-x']) {
  add(`random ${seed}`, seed, {}, {}, { mode: `seed-${seed}` });
}
// The engine's limits and its other paths.
add('largest board', 'largest', { cellCount: 400 }, {}, { solveIt: false });
add('explicit impact', 'impact', { cellCount: 30, impact: { x: 12.5, y: 47.25 }, falloff: 0 }, { supportArea: 120 });
add('tile mode', 'tiles', { cellCount: 24 }, { supportArea: 300, mend: 'tile', startSide: 'top', goalSide: 'bottom' });
add('wide and thin', 'thin', { width: 240, height: 7, cellCount: 60, minEdgeLength: 0.25 }, { supportArea: 30 });
// A real win on a board the admin view changed (cellCount 30, not random
// mode's 40). Submitted as mode seed-abc it must be refused: the server builds
// that mode's board from its own parameters (system_3 c101798).
add('changed cellCount', 'abc', { cellCount: 30 }, {}, { mode: 'seed-abc' });

for (const c of cases) {
  if (c.mode && c.mode.startsWith('level-') && c.moves === null) {
    throw new Error(`${c.name}: the solver found no win, but every level must be winnable`);
  }
}
if (!cases.find((c) => c.name === 'changed cellCount').moves) {
  throw new Error('changed cellCount: pick a seed whose changed board the solver wins');
}

writeFileSync(out, JSON.stringify({ client_commit: commit, cases }, null, 2) + '\n');
console.log(`wrote ${cases.length} cases from aspirant-client ${commit} to ${out}`);
