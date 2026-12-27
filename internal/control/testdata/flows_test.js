// The console's flow lines in its demo mode (page.js), for
// TestConsoleFlowsHoldStillWhereTheyCannotKeepUp: node flows_test.js CONSOLE_DIR
const assert = require('assert'), page = require('./page.js');
const MIN = page.MIN, LONG = 15000; // ms: LONG is time enough to decide
const open = (o) => page.open(process.argv[2], o);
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
page.run(tests);
