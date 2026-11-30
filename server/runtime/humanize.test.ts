import assert from 'node:assert/strict';
import test from 'node:test';

import {
  budgetScale,
  gaussianDelay,
  mousePath,
  splitWordChunks,
  typingSchedule,
  uniformJitter,
} from './humanize.ts';

// Deterministic generator so path shape assertions are reproducible.
function seeded(seed: number): () => number {
  let state = seed >>> 0;
  return () => {
    state = (state * 1664525 + 1013904223) >>> 0;
    return state / 2 ** 32;
  };
}

test('mousePath curves from the start to exactly the target inside the viewport', () => {
  for (let seed = 1; seed <= 50; seed++) {
    const path = mousePath({ x: 5, y: 590 }, { x: 412.5, y: 7.25 }, { width: 800, height: 600 }, seeded(seed));
    assert.ok(path.length >= 5 && path.length <= 80, `path length ${path.length}`);
    assert.deepEqual(path.at(-1), { x: 412.5, y: 7.25 });
    for (const point of path) {
      assert.ok(point.x >= 0 && point.x <= 799 && point.y >= 0 && point.y <= 599, JSON.stringify(point));
    }
  }
});

test('mousePath is not a straight line', () => {
  const path = mousePath({ x: 0, y: 300 }, { x: 600, y: 300 }, { width: 800, height: 600 }, seeded(7));
  assert.ok(path.some((point) => point.y !== 300));
});

test('delays stay within their documented bounds', () => {
  const random = seeded(3);
  for (let i = 0; i < 1000; i++) {
    const gaussian = gaussianDelay(10, 3, random);
    assert.ok(gaussian >= 3 && gaussian <= 30, `gaussian ${gaussian}`);
    const uniform = uniformJitter(140, 60, 60, random);
    assert.ok(uniform >= 80 && uniform <= 200, `uniform ${uniform}`);
  }
});

test('splitWordChunks keeps trailing whitespace with each word', () => {
  assert.deepEqual(splitWordChunks('Hello world. How  are\tyou?'), ['Hello ', 'world. ', 'How  ', 'are\t', 'you?']);
  assert.deepEqual(splitWordChunks('  lead'), ['  ', 'lead']);
  assert.deepEqual(splitWordChunks(''), []);
});

test('typingSchedule times every code point and pauses longer between words', () => {
  const text = 'Hi. café 😀';
  const schedule = typingSchedule(text, seeded(11));
  assert.equal(schedule.length, [...text].length);
  assert.equal(schedule[0].beforeMs, 0);
  for (const key of schedule) {
    const interval = key.holdMs + key.afterMs;
    assert.ok(interval >= 50 && interval <= 119, `interval ${interval}`);
  }
  // "c" starts the second word, after a sentence end: (80..200) * 1.5.
  assert.ok(schedule[4].beforeMs >= 120 && schedule[4].beforeMs <= 300, `pause ${schedule[4].beforeMs}`);
  assert.equal(schedule[5].beforeMs, 0);
});

test('budgetScale only ever shrinks pauses', () => {
  assert.equal(budgetScale(100, Number.POSITIVE_INFINITY), 1);
  assert.equal(budgetScale(100, 100), 1);
  assert.equal(budgetScale(200, 50), 0.25);
  assert.equal(budgetScale(200, -10), 0);
});

test('mousePath stays bounded for very distant targets', () => {
  const started = Date.now();
  const path = mousePath({ x: 0, y: 0 }, { x: 1e12, y: 5 }, { width: 800, height: 600 }, seeded(5));
  assert.ok(path.length <= 80);
  assert.deepEqual(path.at(-1), { x: 1e12, y: 5 });
  assert.ok(Date.now() - started < 1_000);
});

test('typingSchedule draws a new interval for every key', () => {
  const schedule = typingSchedule('typewriter', seeded(13));
  const intervals = new Set(schedule.map((key) => key.holdMs + key.afterMs));
  const holds = new Set(schedule.map((key) => key.holdMs));
  assert.ok(intervals.size > 5, `only ${intervals.size} distinct intervals`);
  assert.ok(holds.size > 5, `only ${holds.size} distinct holds`);
  for (const key of schedule) {
    const interval = key.holdMs + key.afterMs;
    assert.ok(key.holdMs >= Math.floor(interval * 0.35) && key.holdMs <= interval * 0.65, JSON.stringify(key));
  }
});
