// How often the console asks for its event stream (console/js/live.js), on a clock of the test's own:
// node stream_test.js CONSOLE_DIR
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const { run, MIN } = require('./page.js');
const dir = process.argv[2];

// console_ is the console's client with its event stream open. stream(n) is what becomes of the n-th
// stream asked for: the ms it lasts, or null when it is refused. asked holds when each was asked for.
function console_(stream) {
  let now = 1, id = 0; const timers = new Map(), asked = [];
  const at = (f, ms) => { timers.set(++id, { f, t: now + (ms || 0) }); return id; };
  const events = () => {
    const lasts = stream(asked.push(now) - 1);
    if (lasts === null) return new Response('bad gateway', { status: 502 });
    const body = new ReadableStream({ start(c) { if (lasts) at(() => c.close(), lasts); else c.close(); } });
    return new Response(body, { headers: { 'Content-Type': 'text/event-stream' } });
  };
  const g = {
    console, URLSearchParams, AbortController, TextDecoderStream, performance: { now: () => now }, Date: { now: () => now },
    setTimeout: at, clearTimeout: (i) => timers.delete(i), document: { hidden: false },
    fetch: async (path) => (path.includes('/events/stream') ? events() : new Response('[]', { headers: { 'Content-Type': 'application/json' } })),
  };
  g.window = g; vm.createContext(g);
  for (const f of ['data.js', 'live.js']) vm.runInContext(fs.readFileSync(`${dir}/js/${f}`, 'utf8'), g, { filename: f });
  const live = new g.TC.Live('token');
  live.flush = async () => { live.dirty = {}; return true; }; // what is read again does not matter here
  live.openStream();
  const settle = async () => { for (let i = 0; i < 50; i++) await new Promise(setImmediate); };
  // pass lets ms go by, and all that comes of each timer before the next
  const pass = async (ms) => {
    for (const end = now + ms; ;) {
      await settle();
      let due = null; for (const [i, t] of timers) if (t.t <= end && (!due || t.t < due[1].t)) due = [i, t];
      if (!due) { now = end; return; }
      now = Math.max(now, due[1].t); timers.delete(due[0]); due[1].f();
    }
  };
  return { pass, asked, waits: () => asked.slice(1).map((t, i) => t - asked[i]) };
}

run({
  async 'a stream that ends as soon as it opens is asked for as one that is refused is'() {
    const ends = console_(() => 0), refused = console_(() => null);
    await ends.pass(5 * MIN); await refused.pass(5 * MIN);
    assert.deepStrictEqual(refused.waits().slice(0, 6), [1000, 2000, 4000, 8000, 15000, 15000]);
    assert.deepStrictEqual(ends.waits(), refused.waits(), `${ends.asked.length} streams in 5 minutes, want ${refused.asked.length}`);
  },
  async 'a stream that lasted is asked for again after a second, each time'() {
    const c = console_(() => 6000);
    await c.pass(MIN);
    assert.deepStrictEqual(c.waits().slice(0, 6), Array(6).fill(7000));
  },
  async 'and so is one that lasted after many that failed'() {
    const c = console_((n) => (n < 8 ? (n % 2 ? null : 0) : 10 * MIN));
    await c.pass(12 * MIN);
    assert.strictEqual(c.waits()[8], 10 * MIN + 1000);
  },
});
