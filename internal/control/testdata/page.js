// The console's page in its demo mode, on a browser with a clock and a frame rate of the test's
// choosing, for the page tests beside it (flows_test.js, floor_test.js).
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const MIN = 60000;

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
  get parentElement() { return this.parentNode; }
  getBoundingClientRect() { return { left: 0, top: 0, width: 900, height: 400 }; }
  *all() { yield this; for (const k of this.kids) yield* k.all(); }
  get text() { return this.tag ? this.kids.map((k) => k.text).join('') : this.nodeValue; }
  querySelector(q) { assert(q[0] === '.'); for (const n of this.all()) if (n.attr.class === q.slice(1)) return n; return null; }
}

// open loads the page in dir. fps(t) is the frame rate at t ms; stored is the tab's session.
async function open(dir, { fps = () => 60, reduce = false, stored = {}, hidden = false, view = 'iso' } = {}) {
  let now = 0, id = 0, frame = -MIN, frames = new Map();
  const timers = new Map(), heard = [], mouse = {}, root = new Node('div'), b = { asked: 0 };
  const at = (f, ms, every) => { timers.set(++id, { f, t: now + (ms || 0), every }); return id; };
  const g = {
    console, URLSearchParams, fetch: async () => { throw new Error('no twin'); }, performance: { now: () => now },
    setTimeout: (f, ms) => at(f, ms), setInterval: (f, ms) => at(f, ms, ms), clearTimeout: (i) => timers.delete(i), clearInterval: (i) => timers.delete(i),
    requestAnimationFrame: (f) => { b.asked++; frames.set(++id, f); return id; }, cancelAnimationFrame: (i) => frames.delete(i),
    matchMedia: () => ({ matches: reduce }), addEventListener: (k, f) => { mouse[k] = f; }, removeEventListener: (k) => { delete mouse[k]; }, ResizeObserver: class { observe() {} disconnect() {} },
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
  // drag presses the left button on the floor, moves to each [x, y] a frame apart and lets go
  b.drag = (points) => {
    const at = ([clientX, clientY]) => ({ button: 0, clientX, clientY, preventDefault() {} });
    [...root.all()].find((n) => n._h && n._h.mousedown)._h.mousedown(at(points[0]));
    for (const p of points.slice(1)) { b.run(1000 / 60); mouse.mousemove(at(p)); }
    mouse.mouseup(at(points[points.length - 1])); return b;
  };
  b.flows = () => [...root.all()].filter((n) => n.attr.class === 'tc-flow').map((n) => / paused/.test(n.style.cssText));
  b.styles = () => [...root.all()].map((n) => n.style.cssText);
  b.moving = () => { const f = b.flows(); assert(f.length > 5 && f.every((x) => x === f[0]), 'flows: ' + f); return !f[0]; };
  b.button = () => [...root.all()].find((n) => n.tag === 'button' && /flows/.test(n.text));
  b.click = () => { b.button()._h.click({}); return b.run(1500); };
  return b.run(100);
}

// run runs a file's tests by name and exits with whether they passed.
async function run(tests) {
  let bad = 0;
  for (const [name, f] of Object.entries(tests)) { try { await f(); console.log('ok   ' + name); } catch (e) { bad++; console.log('FAIL ' + name + '\n' + e.stack); } }
  process.exit(bad ? 1 : 0);
}
module.exports = { open, run, MIN };
