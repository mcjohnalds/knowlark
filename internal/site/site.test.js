const test = require("node:test");
const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const { randomUUID } = require("node:crypto");
const vm = require("node:vm");

const source = readFileSync(join(__dirname, "site.js"), "utf8");

function loadSite(fetch, storage = new Map()) {
  const context = vm.createContext({
    window: { location: { pathname: "/" } },
    document: { querySelectorAll: () => [] },
    crypto: { randomUUID },
    sessionStorage: {
      getItem: (key) => storage.get(key) || null,
      setItem: (key, value) => storage.set(key, value),
    },
    fetch,
    setTimeout: (resolve) => resolve(),
  });
  vm.runInContext(source, context);
  return context;
}

test("homepage sends no event; retries and reloads share one start event", async () => {
  const calls = [];
  const storage = new Map();
  const fetch = async (url, options) => {
    calls.push({ url, options });
    return { ok: calls.length > 1, status: calls.length > 1 ? 204 : 502 };
  };
  const context = loadSite(fetch, storage);
  assert.equal(calls.length, 0);
  await context.sendStartEvent();
  assert.equal(calls.length, 2);
  assert.equal(calls[0].url, "/events/start");
  assert.equal(calls[0].options.body, calls[1].options.body);
  assert.equal(calls[0].options.method, "POST");
  assert.equal(calls[0].options.keepalive, true);
  await loadSite(fetch, storage).sendStartEvent();
  assert.equal(calls.length, 2);
});

test("failed delivery keeps the ID for a later page load", async () => {
  const bodies = [];
  const storage = new Map();
  const fetch = async (_, options) => {
    bodies.push(options.body);
    throw new Error("offline");
  };
  await loadSite(fetch, storage).sendStartEvent();
  assert.equal(bodies.length, 3);
  await loadSite(fetch, storage).sendStartEvent();
  assert.equal(bodies.length, 6);
  assert.equal(new Set(bodies).size, 1);
  assert.equal(JSON.parse(storage.get("start-event")).sent, undefined);
});

test("unavailable storage still allows delivery", async () => {
  let calls = 0;
  const context = loadSite(async () => {
    calls++;
    return { ok: true, status: 204 };
  });
  context.sessionStorage = {
    getItem() {
      throw new Error("disabled");
    },
    setItem() {
      throw new Error("disabled");
    },
  };
  await context.sendStartEvent();
  assert.equal(calls, 1);
});

test("invalid requests do not retry", async () => {
  let calls = 0;
  const context = loadSite(async () => {
    calls++;
    return { ok: false, status: 400 };
  });
  await context.sendStartEvent();
  assert.equal(calls, 1);
});
