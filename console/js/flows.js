// flows.js — finds out whether this browser keeps up with the moving flow lines. They repaint the
// floor every frame: nothing much for a GPU, about a core without one, at a few frames a second.
// The frames of a few seconds are counted once per view (ISO and 2D cost differently), then
// nothing runs any more. It only ever says "too slow", once, so the page cannot go back and forth.
window.TC = window.TC || {};
TC.flowWatch = (() => {
  const SETTLE = 3000; // ms: loading, a view change or a tab coming back is not the flows' doing
  const SPAN = 1000, SPANS = 5; // the median of five spans of a second: one long frame, or two bad seconds, decide nothing
  const SLOW = 27; // frames a second; under the 30 that a browser saving power is held to

  // busy() says that something else is moving (the camera); slow(fps) is called at most once.
  return ({ busy, slow }) => {
    const known = new Set();
    let view = null, timer = 0, raf = 0, t0 = 0, n = 0, rates = [];
    function stop() { clearTimeout(timer); cancelAnimationFrame(raf); }
    function start() {
      stop();
      if (view === null || document.hidden) return;
      rates = [];
      timer = setTimeout(() => { raf = requestAnimationFrame((t) => { t0 = t; n = 0; raf = requestAnimationFrame(frame); }); }, SETTLE);
    }
    function frame(t) {
      if (busy()) { start(); return; }
      n++;
      if (t - t0 >= SPAN) { rates.push((n * 1000) / (t - t0)); t0 = t; n = 0; }
      if (rates.length < SPANS) { raf = requestAnimationFrame(frame); return; }
      const fps = rates.sort((a, b) => a - b)[SPANS >> 1];
      known.add(view); view = null;
      if (fps < SLOW) slow(fps);
    }
    document.addEventListener('visibilitychange', start); // a hidden tab draws no frames: begin again when it is back
    // see(view) after each render: the view whose flows are moving now, or null
    return { see(v) { if (known.has(v)) v = null; if (v !== view) { view = v; start(); } } };
  };
})();
