// Human-like pointer paths and typing cadence for Browser REPL input. The
// algorithms follow the computer API's server/lib/mousetrajectory and
// server/lib/typinghumanizer, except that typing draws a new interval for
// every key rather than one per word.

export type Random = () => number;

export interface Point {
  x: number;
  y: number;
}

// Bezier control points are drawn from this far beyond the start/end box.
const BOUNDS_PADDING = 80;
const KNOTS_COUNT = 2;
const DISTORTION_MEAN = 1;
const DISTORTION_STDEV = 1;
const DISTORTION_FREQ = 0.5;
const PATH_LENGTH_SCALE = 20;
const MIN_POINTS = 5;
const MAX_POINTS = 80;
// Upper bound on curve samples, which otherwise grow with distance.
const MAX_CURVE_SAMPLES = 2_000;

function normal(random: Random, mean: number, stdDev: number): number {
  const u1 = Math.max(random(), 1e-10);
  const u2 = random();
  return mean + stdDev * Math.sqrt(-2 * Math.log(u1)) * Math.cos(2 * Math.PI * u2);
}

function binomial(n: number, k: number): number {
  let result = 1;
  for (let i = 1; i <= k; i++) result = (result * (n - k + i)) / i;
  return result;
}

function bezierPoint(controls: Point[], t: number): Point {
  const n = controls.length - 1;
  let x = 0;
  let y = 0;
  for (let i = 0; i <= n; i++) {
    const weight = binomial(n, i) * t ** i * (1 - t) ** (n - i);
    x += controls[i].x * weight;
    y += controls[i].y * weight;
  }
  return { x, y };
}

// Returns a curved path from `from` to `to` that ends exactly at `to`. Points
// are eased so movement decelerates into the target, with small jitter along
// the way. Intermediate points are clamped to the viewport.
export function mousePath(
  from: Point,
  to: Point,
  viewport: { width: number; height: number },
  random: Random = Math.random,
): Point[] {
  const left = Math.min(from.x, to.x) - BOUNDS_PADDING;
  const right = Math.max(from.x, to.x) + BOUNDS_PADDING;
  const top = Math.min(from.y, to.y) - BOUNDS_PADDING;
  const bottom = Math.max(from.y, to.y) + BOUNDS_PADDING;
  const knots: Point[] = [];
  for (let i = 0; i < KNOTS_COUNT; i++) {
    knots.push({ x: left + random() * (right - left), y: top + random() * (bottom - top) });
  }
  const controls = [from, ...knots, to];

  const curveCount = Math.min(
    MAX_CURVE_SAMPLES,
    Math.max(Math.ceil(Math.abs(from.x - to.x)), Math.ceil(Math.abs(from.y - to.y)), 2),
  );
  const curve: Point[] = [];
  for (let i = 0; i < curveCount; i++) {
    curve.push(bezierPoint(controls, i / (curveCount - 1)));
  }
  for (let i = 1; i < curve.length - 1; i++) {
    if (random() < DISTORTION_FREQ) {
      const delta = Math.round(normal(random, DISTORTION_MEAN, DISTORTION_STDEV));
      curve[i] = { x: curve[i].x + delta, y: curve[i].y + delta };
    }
  }

  let length = 0;
  for (let i = 1; i < curve.length; i++) {
    length += Math.hypot(curve[i].x - curve[i - 1].x, curve[i].y - curve[i - 1].y);
  }
  const count = Math.min(MAX_POINTS, Math.max(MIN_POINTS, Math.floor(length ** 0.25 * PATH_LENGTH_SCALE)));
  const maxX = Math.max(0, viewport.width - 1);
  const maxY = Math.max(0, viewport.height - 1);
  const points: Point[] = [];
  for (let i = 0; i < count; i++) {
    const t = i / (count - 1);
    const eased = -t * (t - 2);
    const index = Math.min(curve.length - 1, Math.max(0, Math.floor(eased * (curve.length - 1))));
    points.push({
      x: Math.min(maxX, Math.max(0, Math.round(curve[index].x))),
      y: Math.min(maxY, Math.max(0, Math.round(curve[index].y))),
    });
  }
  points[points.length - 1] = { x: to.x, y: to.y };
  return points;
}

// Gaussian delay centered on meanMs with a stddev of 40% of the mean, clamped
// to [minMs, 3 * meanMs], so step timing has natural motor variance.
export function gaussianDelay(meanMs: number, minMs: number, random: Random = Math.random): number {
  const delay = Math.round(normal(random, meanMs, meanMs * 0.4));
  return Math.min(meanMs * 3, Math.max(minMs, delay));
}

// Uniform delay in [baseMs - jitterMs, baseMs + jitterMs], clamped to minMs.
export function uniformJitter(baseMs: number, jitterMs: number, minMs: number, random: Random = Math.random): number {
  const ms = baseMs - jitterMs + Math.floor(random() * (2 * jitterMs + 1));
  return Math.max(minMs, ms);
}

// Splits text into word-sized chunks that keep their trailing whitespace:
// "Hello world. Bye" becomes ["Hello ", "world. ", "Bye"].
export function splitWordChunks(text: string): string[] {
  return text.match(/\S*\s+|\S+$/gu) ?? [];
}

export function isSentenceEnd(chunk: string): boolean {
  return /[.!?]\s*$/u.test(chunk);
}

export interface KeyTiming {
  // Pause before the key goes down: zero within a word, longer between words.
  beforeMs: number;
  // Time the key is held down.
  holdMs: number;
  // Time after the key comes up, before the next key.
  afterMs: number;
}

// Returns the timing of each code point of `text`. Each keystroke takes an
// interval of 50-119 ms, 35-65% of it holding the key and the rest in the gap
// after it; words are separated by a longer pause, and sentences by a longer
// one still.
export function typingSchedule(text: string, random: Random = Math.random): KeyTiming[] {
  const schedule: KeyTiming[] = [];
  let pauseBeforeWord = 0;
  for (const chunk of splitWordChunks(text)) {
    let first = true;
    for (const _ of chunk) {
      const interval = keystrokeInterval(random);
      const holdMs = Math.floor(interval * (0.35 + 0.3 * random()));
      schedule.push({ beforeMs: first ? pauseBeforeWord : 0, holdMs, afterMs: interval - holdMs });
      first = false;
    }
    pauseBeforeWord = uniformJitter(140, 60, 60, random);
    if (isSentenceEnd(chunk)) pauseBeforeWord = Math.floor((pauseBeforeWord * 3) / 2);
  }
  return schedule;
}

export function keystrokeInterval(random: Random = Math.random): number {
  return 50 + Math.floor(random() * 70);
}

// Returns the factor that scales totalMs of pauses down to fit budgetMs, so a
// cell's execution deadline is not spent on cosmetic pauses.
export function budgetScale(totalMs: number, budgetMs: number): number {
  if (totalMs <= budgetMs) return 1;
  return Math.max(0, budgetMs) / totalMs;
}
