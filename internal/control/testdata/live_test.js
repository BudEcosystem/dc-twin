// The console's own client (console/js/live.js) against a running twin, for
// TestConsoleClientFollowsTheTwin: node live_test.js CONSOLE_DIR http://ADDR TOKEN
// It checks the cache that every screen is drawn from against the API's full lists.
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const [dir, base, token] = process.argv.slice(2);
const sleep = (ms) => new Promise((ok) => setTimeout(ok, ms));
const auth = { Authorization: 'Bearer ' + token };
const api = async (path, body) => {
  const r = await fetch(base + '/v1' + path, body ? { method: 'POST', headers: { ...auth, 'Content-Type': 'application/json' }, body: JSON.stringify(body) } : { headers: auth });
  assert(r.ok, `${path}: ${r.status}`);
  return r.json();
};

// net is the page's network: what a test puts between the console and the twin.
const net = { via: (url, opt) => fetch(url, opt), open: {}, most: {}, sent: [] };
async function pageFetch(path, opt) {
  const what = path.replace(/^\/v1/, '').replace(/\?.*/, '');
  net.sent.push(path);
  net.open[what] = (net.open[what] || 0) + 1; net.most[what] = Math.max(net.most[what] || 0, net.open[what]);
  try { return await net.via(base + path, opt); } finally { net.open[what]--; }
}
const el = { style: {}, classList: { add() {}, remove() {} } };
function page(stall) {
  const g = { console, setTimeout, clearTimeout, setInterval, clearInterval, performance, URLSearchParams, AbortController, TransformStream, TextDecoderStream, Response,
    fetch: pageFetch, location: { host: 'twin' }, document: { hidden: false, getElementById: () => el, createElement: () => el, body: { appendChild() {} } } };
  g.window = g; vm.createContext(g);
  for (const f of ['data.js', 'live.js']) {
    let src = fs.readFileSync(`${dir}/js/${f}`, 'utf8');
    if (stall && f === 'live.js') { assert(src.includes('STALL = 20000')); src = src.replace('STALL = 20000', 'STALL = ' + stall); }
    vm.runInContext(src, g);
  }
  return new g.window.TC.Live(token);
}
const until = async (what, ok, ms = 60000) => { for (const t = Date.now(); !ok(); await sleep(20)) if (Date.now() - t > ms) assert.fail('never: ' + what); };
const idle = (live) => until('an idle console', () => !live.flushT && !live.flushing && !Object.keys(live.dirty).length);

const same = (a, b, what) => { try { assert.deepStrictEqual(JSON.parse(JSON.stringify(a)), b); } catch (e) { e.message = what + ': ' + e.message; throw e; } };
async function check(live, when) {
  const devs = await api('/devices?select=**'), links = await api('/links');
  // indexDevices is what the screens read: the same from the console's cache as from the full list
  const got = live.devs, views = live.views;
  // and so is what else the client reads of a device: the faults and the points it offers
  const offers = () => JSON.parse(JSON.stringify([Object.values(live.devs).map((D) => live.faultsFor(D)), Object.values(live.racks).map((R) => live.rackFaults(R)), live.bmsPoints()]));
  live.views = {}; for (const v of devs) live.views[v.path] = v;
  live.indexDevices(); const want = JSON.parse(JSON.stringify(live.devs)), offered = offers();
  live.views = Object.fromEntries(devs.map((v) => [v.path, views[v.path]])); live.indexDevices(); same(offers(), offered, when + ': offered');
  live.views = views; live.indexDevices();
  assert.strictEqual(Object.keys(got).length, devs.length, when);
  for (const p of Object.keys(want)) { want[p].faults = want[p].faults.length; const g = { ...got[p], faults: got[p].faults.length }; same(g, want[p], `${when}: ${p}`); }
  const end = (e) => ({ ref: e.ref, device: e.device, rack: e.rack || '', class: e.class });
  const drawn = (l) => ({ id: l.id, kind: l.kind, fabric: l.fabric, up: l.up, a: end(l.a), b: end(l.b) });
  same(live.links.map(drawn), links.map(drawn), when + ': links');
}

(async () => {
  let live = page();
  assert(await live.connect(), 'connect');
  assert(!live.linksRead && Object.keys(live.racks).length > 0, 'the floor is drawn before the cabling is read');
  await idle(live);
  await check(live, 'at first');

  // acts, each followed only by what it changed
  const link = live.links.find((l) => l.kind === 'cable'), dev = Object.values(live.devs).find((d) => d.cls === 'server');
  net.sent = [];
  await live.call('POST', '/faults', { select: dev.path, fault: 'generic/bmc/slow' });
  await live.pullLink(link.id);
  await idle(live);
  await check(live, 'after a fault and a pulled cable');
  assert(live.pulled.has(link.id) && live.devs[dev.path].bmcSlow, 'the fault and the pulled cable show');
  await live.pullLink(link.id, true);
  await api('/clock/advance', { duration: '10m' }); // no event need come of it: temperatures and draw move
  live.mark('devices'); await idle(live);
  await check(live, 'after the cable is back and time has passed');
  assert(net.sent.filter((p) => /^\/v1\/(devices|links)/.test(p)).every((p) => /since=\w+\.\d+/.test(p)), 'asked for what changed, not for everything');

  // everything at once: every device of the site changes in one answer
  await live.call('POST', '/power', { select: '**', action: 'off' }); await idle(live);
  await check(live, 'after the whole site is powered off');
  assert(Object.values(live.devs).filter((d) => d.cls === 'server' && d.power === 'Off').length > 0, 'the servers show off');
  await live.call('POST', '/power', { select: '**', action: 'on' }); await api('/clock/advance', { duration: '10m' }); live.mark('devices', 'facility'); await idle(live);

  // the link drops, and while it is down a cable is pulled and one that is no cable goes down with it:
  // the page has them once the twin can be reached, before its stream is back and with no poll's help
  let cut = null, atOpen = null;
  net.via = async (url, opt) => {
    if (cut === 'all' || (cut === 'stream' && url.includes('/events/stream'))) throw new Error('no route');
    if (!url.includes('/events/stream')) return fetch(url, opt);
    if (atOpen) { await idle(live); await atOpen(); atOpen = null; }
    const c = new AbortController(); cut = () => c.abort(); opt.signal.addEventListener('abort', cut); return fetch(url, { ...opt, signal: c.signal });
  };
  live.openStream(); await until('the stream open', () => live.stream === 'open'); await idle(live);
  const drop = cut; cut = 'all'; drop();
  await until('the stream lost', () => live.stream === 'reconnecting');
  const fixed = live.links.find((l) => l.kind !== 'cable'), before = live.faultViews.length;
  await api('/cable', { link: link.id, state: 'pull' });
  if (fixed) await api('/cable', { link: fixed.id, state: 'pull' });
  await sleep(500); assert(!live.pulled.has(link.id), 'nothing comes through while the link is down');
  cut = 'stream'; await until('the pulled cable, once the twin can be reached', () => live.pulled.has(link.id)); await idle(live);
  assert.strictEqual(live.stream, 'reconnecting');
  assert(!fixed || live.pulled.has(fixed.id), 'a downed link that is no cable counts as pulled too');
  // a fault raised after the last refresh and before the stream is open again
  atOpen = () => api('/faults', { select: dev.path, fault: 'generic/bmc/errors' });
  cut = null; await until('the fault raised meanwhile, once the stream is back', () => live.faultViews.length > before); await idle(live);
  await check(live, 'after the stream was down');
  live.closeStream(); net.via = (url, opt) => fetch(url, opt);
  await api('/cable', { link: link.id, state: 'replace' }); live.mark('links'); await idle(live);

  // what is held and is wrong, whatever made it so, does not outlast the next full reread, and that is
  // no restart; one that fails is made again
  const spoil = () => { const v = live.views[dev.path]; v.power = 'Off'; v.name = 'wrong'; delete live.views[Object.keys(live.views).pop()]; live.links[0].up = !live.links[0].up; };
  const gen = live.gen; spoil(); live.mark('devices', 'links'); await idle(live);
  assert.strictEqual(live.views[dev.path].name, 'wrong', 'a poll for what changed does not see it');
  let lost = 0; net.via = (url, opt) => (/view=console/.test(url) ? (lost++, Promise.reject(new Error('lost'))) : fetch(url, opt));
  live.mark('devices', 'links', 'whole'); await until('a reread that fails', () => lost >= 2 && !live.flushing);
  net.via = (url, opt) => fetch(url, opt); await idle(live);
  await check(live, 'after a full reread'); assert.strictEqual(live.gen, gen, 'a full reread is no restart');

  // a storm on a slow link: one refresh in flight, and the last state is what stays
  net.via = async (url, opt) => { await sleep(700); return fetch(url, opt); };
  net.most = {}; net.sent = [];
  for (let i = 0; i < 200; i++) { live.mark('devices', 'facility', 'links', 'faults'); live.pollStatus(); if (i % 20 === 0) await api('/utilisation', { select: dev.path, value: i / 200 }); await sleep(10); }
  await idle(live);
  for (const [what, n] of Object.entries(net.most)) if (what !== '/utilisation') assert.strictEqual(n, 1, `${n} ${what} in flight at once`);
  assert(net.sent.length < 100, `${net.sent.length} requests for 200 marks`);
  net.via = (url, opt) => fetch(url, opt);
  await check(live, 'after a storm');

  // a twin from before versions answers with whole lists
  net.via = (url, opt) => fetch(url.replace(/[?&](view|since)=[^&]*/g, ''), opt);
  live = page(); assert(await live.connect(), 'connect to an old twin');
  await idle(live); await check(live, 'an old twin');
  await live.call('POST', '/faults/clear', { target: '**' }); await idle(live);
  await check(live, 'an old twin after an act');
  net.via = (url, opt) => fetch(url, opt);

  // a connection that goes quiet is given up, and what it was to read is read again
  live = page(2000); assert(await live.connect()); await idle(live);
  let hung = 0;
  net.via = (url, opt) => { hung++; return new Promise((_, no) => opt.signal.addEventListener('abort', () => no(new Error('aborted')))); };
  await api('/faults', { select: dev.path, fault: 'generic/bmc/slow' });
  await api('/cable', { link: link.id, state: 'pull' });
  live.mark('devices', 'links');
  await until('a request that hangs', () => hung >= 2);
  await until('the hung refresh given up', () => live.flushT && !live.flushing);
  net.via = (url, opt) => fetch(url, opt);
  const t = Date.now(); live.mark('faults'); // an event, an act, the stream back: no waiting for the retry
  await idle(live); assert(Date.now() - t < 4500, `read again after ${Date.now() - t} ms`);
  await check(live, 'after a hung connection');

  // someone else's apply: another floor, another engine, and versions this one never gave out
  let was = null; live.onRestart = (x) => { was = x; };
  const rack = Object.values(live.racks).find((r) => r.f === 'cpu') || Object.values(live.racks)[0], etag = live.etag, seen = live.lastSeq;
  await api('/estate/apply', { etag, ops: [{ op: 'rack.remove', name: rack.name }] });
  await until('the estate back', () => { api('/status').then((s) => { was = was || (s.apply && s.apply.state === 'up' ? 'back' : null); }, () => {}); return was === 'back'; }, 60000);
  was = null; live.mark('devices', 'links', 'whole'); // a full reread finds it out as well as a poll does
  await until('the new estate read', () => was); await idle(live);
  assert(!live.racks[rack.name] && !Object.keys(live.devs).some((p) => p.startsWith(rack.path + '/')), 'the removed rack is gone');
  assert(was.etag === etag && live.etag !== etag, 'the designer is told the file changed');
  assert(live.lastSeq > 0 && live.events[0].seq === 1, `the new event log is read from its start (was at ${seen}, now ${live.lastSeq})`);
  await check(live, 'after another client applied');
  process.exit(0);
})().catch((e) => { console.error(e.message.slice(0, 2000), '\n', (e.stack || '').split('\n').filter((l) => l.includes('live')).join('\n')); process.exit(1); });
