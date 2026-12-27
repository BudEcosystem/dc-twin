// The console's ISO floor turned by hand, for TestConsoleFloorComesToRestAfterAFlick:
// node floor_test.js CONSOLE_DIR
const assert = require('assert'), page = require('./page.js');
const open = (rate) => page.open(process.argv[2], { fps: () => rate, stored: { 'dctwin-flows': 'on' } }); // no frames counted for the flows

page.run({
  async 'a flick coasts about 30° at most, comes to rest and asks for no more frames'() {
    for (const rate of [144, 60, 30]) for (const [dx, dy] of [[40, 0], [-40, 0], [15, 10], [0, 40]]) {
      const b = await open(rate), idle = await open(rate), S = b.app.S, what = `${rate} frames a second, ${dx},${dy} a move`;
      b.drag([0, 1, 2, 3, 4, 5].map((i) => [400 + i * dx, 200 + i * dy]));
      // the turn asked for by the hand; the rest is the coast
      const hand = -32 - 5 * dx * 0.3;
      assert.strictEqual(S.dragging, 'coast', what); assert(S.rx >= 0 && S.rx <= 80, what);
      b.run(2000);
      const coast = Math.abs(S.rz - hand);
      assert.strictEqual(S.dragging, false, `${what}: still turning after 2 s, ${coast.toFixed(0)}° on`);
      assert(coast < 35, `${what}: coasted ${coast.toFixed(1)}°`);
      if (Math.abs(dx) === 40) assert(coast > 25, `${what}: coasted only ${coast.toFixed(1)}°`);
      const { rx, rz } = S; idle.run(20000); b.run(18000); b.asked = idle.asked = 0;
      b.run(page.MIN); idle.run(page.MIN);
      assert.deepStrictEqual([S.rx, S.rz], [rx, rz], what);
      assert(Math.abs(b.asked - idle.asked) <= 5, `${what}: ${b.asked} frames asked for in a minute, ${idle.asked} on a floor never touched`);
    }
  },
});
