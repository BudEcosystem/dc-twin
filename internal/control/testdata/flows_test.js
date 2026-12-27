// The console's page in its demo mode, on a browser with a clock and a frame rate of the test's
// choosing, for TestConsoleFlowsHoldStillWhereTheyCannotKeepUp: node flows_test.js CONSOLE_DIR
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const dir = process.argv[2], MIN = 60000, LONG = 15000; // ms: LONG is time enough to decide

class Node {
  constructor(tag) {
    this.tag = tag; this.kids = []; this.parentNode = null; this.style = { cssText: '' }; this.attr = {}; this.isConnected = true;
    this.classList = { add() {}, remove() {} };
  }
  get firstChild() { return this.kids[0] || null; }
  get nextSibling() { const k = this.parentNode.kids; return k[k.indexOf(this) + 1] || null; }
  insertBefore(n, ref) { if (n.parentNode) n.parentNode.removeChild(n); this.kids.splice(ref ? this.kids.indexOf(ref) : this.kids.length, 0, n); n.parentNode = this; return n; }
  appendChild(n) { return this.insertBefore(n, null); }
  removeChild(n) { this.kids.splice(this.kids.indexOf(n), 1); n.parentNode = null; return n; }
  replaceChild(n, o) { this.insertBefore(n, o); this.removeChild(o); }
  set textContent(v) { this.kids = []; }
  setAttribute(k, v) { this.attr[k] = v; }
  removeAttribute(k) { delete this.attr[k]; }
  addEventListener() {}
  *all() { yield this; for (const k of this.kids) yield* k.all(); }
  get text() { return this.tag ? this.kids.map((k) => k.text).join('') : this.nodeValue; }
  querySelector(q) { assert(q[0] === '.'); for (const n of this.all()) if (n.attr.class === q.slice(1)) return n; return null; }
}

// open loads the page. fps(t) is the frame rate at t ms; stored is the tab's session.
async function open({ fps = () => 60, reduce = false, stored = {}, hidden = false, view = 'iso' } = {}) {
  let now = 0, id = 0, frame = -MIN, frames = new Map();
  const timers = new Map(), heard = [], root = new Node('div'), b = { asked: 0 };
  const at = (f, ms, every) => { timers.set(++id, { f, t: now + (ms || 0), every }); return id; };
  const g = {
    console, URLSearchParams, fetch: async () => { throw new Error('no twin'); }, performance: { now: () => now },
    setTimeout: (f, ms) => at(f, ms), setInterval: (f, ms) => at(f, ms, ms), clearTimeout: (i) => timers.delete(i), clearInterval: (i) => timers.delete(i),
    requestAnimationFrame: (f) => { b.asked++; frames.set(++id, f); return id; }, cancelAnimationFrame: (i) => frames.delete(i),
    matchMedia: () => ({ matches: reduce }), addEventListener() {}, removeEventListener() {}, ResizeObserver: class { observe() {} disconnect() {} },
    sessionStorage: { getItem: (k) => (k in stored ? stored[k] : null), setItem: (k, v) => { stored[k] = v; } },
    location: { search: '?view=' + view, hash: '', pathname: '/' },
    document: {
      hidden, getElementById: () => root, createElement: (t) => new Node(t), createElementNS: (_, t) => new Node(t),
      createTextNode: (v) => Object.assign(new Node(''), { nodeValue: v }), addEventListener: (k, f) => { if (k === 'visibilitychange') heard.push(f); },
    },
  };
  g.window = g; vm.createContext(g);
  for (const [, f] of fs.readFileSync(dir + '/index.html', 'utf8').matchAll(/<script src="([^?"]+)/g)) vm.runInContext(fs.readFileSync(`${dir}/${f}`, 'utf8'), g, { filename: f });
  while (!g.TC.app) await new Promise(setImmediate);
  // run passes ms of the page's time: its timers when due, and frames at the rate, none while hidden
  b.run = (ms) => {
    for (const end = now + ms; ;) {
      let due = null; for (const [i, t] of timers) if (!due || t.t < due[1].t) due = [i, t];
      const next = frames.size && !g.document.hidden ? Math.max(now, frame + 1000 / fps(frame)) : Infinity;
      const t = Math.min(due ? due[1].t : Infinity, next);
      if (t > end) { now = end; return b; }
      now = Math.max(now, t);
      if (next <= t) { frame = now; const fs = frames; frames = new Map(); for (const f of fs.values()) f(now); continue; }
      if (due[1].every) due[1].t += due[1].every; else timers.delete(due[0]);
      due[1].f();
    }
  };
  b.hide = (h) => { g.document.hidden = h; for (const f of heard) f(); return b; };
  b.app = g.TC.app;
  b.flows = () => [...root.all()].filter((n) => n.attr.class === 'tc-flow').map((n) => / paused/.test(n.style.cssText));
  b.styles = () => [...root.all()].map((n) => n.style.cssText);
  b.moving = () => { const f = b.flows(); assert(f.length > 5 && f.every((x) => x === f[0]), 'flows: ' + f); return !f[0]; };
  b.button = () => [...root.all()].find((n) => n.tag === 'button' && /flows/.test(n.text));
  b.click = () => { b.button()._h.click({}); return b.run(1500); };
  return b.run(100);
}
const slow = () => 8;

const tests = {
  async 'a browser that keeps up sees no change'() {
    for (const rate of [144, 60, 30]) for (const view of ['iso', '2d']) {
      const b = await open({ fps: () => rate, view });
      b.run(LONG);
      assert(b.moving(), `${rate} frames a second, ${view}`); assert.strictEqual(b.button().text, '❚❚ flows');
    }
  },
  async 'on one that does not, the lines stay, still, and the button says why'() {
    for (const view of ['iso', '2d']) for (const rate of [0.7, 8, 26]) {
      const b = await open({ fps: () => rate, view }), n = b.flows().length;
      b.run(rate < 1 ? 16000 : 10000);
      assert(!b.moving(), `${rate} ${view}`); assert.strictEqual(b.flows().length, n);
      assert.strictEqual(b.button().text, '▶ flows paused'); assert.match(b.button().attr.title, new RegExp(`at ${Math.max(1, Math.round(rate))} frames a second`));
    }
  },
  async 'a critical fault blinks where the flows move, and shows without blinking where they do not'() {
    for (const [fps, blinks] of [[() => 60, true], [slow, false]]) {
      const b = await open({ fps }); b.run(LONG);
      b.app.src.inject('nvidia/xid/xid-79', 'a01/compute-tray-07', 'gpu-1'); b.run(5000);
      const lit = b.styles().filter((s) => s.includes('box-shadow:0 0 8px #ec7575'));
      assert(lit.length > 0, 'the light is on'); assert(lit.every((s) => /dcBlink/.test(s) === blinks), lit[0]);
    }
  },
  async 'once decided, it counts no frames'() {
    for (const rate of [60, 8]) {
      const said = await open({ fps: () => rate, stored: { 'dctwin-flows': 'on' } }), b = await open({ fps: () => rate });
      said.run(20000); b.run(20000); said.asked = b.asked = 0;
      said.run(MIN); b.run(MIN);
      assert(Math.abs(b.asked - said.asked) <= 5 && b.asked < 5 * 60, `${rate}: ${b.asked} frames asked for in a minute, ${said.asked} with nothing to decide`);
    }
  },
  async 'it does not go back and forth'() {
    let rate = 8; const b = await open({ fps: () => rate });
    b.run(10000); assert(!b.moving());
    for (const r of [60, 8, 60]) { rate = r; b.run(MIN); assert(!b.moving()); }
    b.app.set({ view: '2d' }); b.run(MIN); assert(!b.moving(), 'the other view');
  },
  async 'each view is timed when it is first seen'() {
    let rate = 60; const b = await open({ fps: () => rate });
    b.run(MIN); rate = 8; b.run(MIN); assert(b.moving(), 'ISO kept up when it was timed');
    b.app.set({ view: '2d' }); b.run(10000); assert(!b.moving());
  },
  async 'a screen without flows is not timed'() {
    const b = await open({ fps: slow }); b.app.set({ screen: 'facility' }); b.run(MIN);
    b.app.set({ screen: 'cockpit' }); b.run(1000); assert(b.moving()); b.run(10000); assert(!b.moving());
  },
  async 'the user has the last word, in this tab'() {
    const stored = {}; let b = await open({ fps: slow, stored });
    b.run(10000); assert(!b.moving());
    b.click(); assert(b.moving()); b.run(MIN); assert(b.moving(), 'played by the user');
    b = await open({ fps: slow, stored }); b.run(MIN); assert(b.moving(), 'and after a reload');
    b.click(); assert.strictEqual(b.flows().length, 0); assert.strictEqual(b.button().text, '▶ flows');
    b = await open({ stored }); b.run(MIN); assert.strictEqual(b.flows().length, 0, 'switched off by the user');
  },
  async 'reduced motion holds them still from the first frame, unless the user plays them'() {
    const b = await open({ reduce: true });
    assert(!b.moving()); assert.match(b.button().attr.title, /reduced motion/);
    b.click(); b.run(MIN); assert(b.moving());
  },
  async 'a hidden tab is not a slow one'() {
    let b = await open({ hidden: true }); b.run(MIN).hide(false).run(LONG); assert(b.moving(), 'opened in the background');
    for (const at of [1000, 3500, 6000]) for (const away of [500, 5000, MIN]) {
      const back = 100 + at + away; b = await open({ fps: (t) => (t >= back && t < back + 4500 ? 5 : 60) });
      b.run(at).hide(true).run(away).hide(false).run(LONG); assert(b.moving(), `hidden at ${at} for ${away} ms, and busy when back`);
    }
    b = await open({ fps: slow, hidden: true }); b.run(MIN).hide(false).run(11000); assert(!b.moving(), 'a slow browser is still found out');
  },
  async 'a busy load, a busy moment and a long frame decide nothing'() {
    let b = await open({ fps: (t) => (t < 4800 ? 4 : 60) }); b.run(LONG); assert(b.moving(), 'busy while loading');
    for (let at = 0; at < 9000; at += 500) {
      b = await open({ fps: (t) => (t >= at && t < at + 1000 ? 5 : 60) }); b.run(LONG); assert(b.moving(), `busy at ${at}`);
      let done = false; b = await open({ fps: (t) => (t >= at && !done ? ((done = true), 1 / 6) : 60) }); b.run(LONG); assert(b.moving(), `a frame of 6 s at ${at}`);
    }
  },
  async 'a camera in motion is not timed'() {
    let rate = 5; const b = await open({ fps: () => rate });
    b.app.S.dragging = 'orbit'; b.run(MIN); b.app.set({ dragging: false }); rate = 60; b.run(LONG); assert(b.moving());
  },
};
(async () => {
  let bad = 0;
  for (const [name, f] of Object.entries(tests)) { try { await f(); console.log('ok   ' + name); } catch (e) { bad++; console.log('FAIL ' + name + '\n' + e.stack); } }
  process.exit(bad ? 1 : 0);
})();
