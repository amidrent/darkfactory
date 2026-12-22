// Black-box verification of the single binary, including a signed 15-second sample.
import { spawn } from "node:child_process";
import { randomBytes, createHmac } from "node:crypto";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import assert from "node:assert/strict";
import { setTimeout as sleep } from "node:timers/promises";
const home = await mkdtemp(join(tmpdir(), "df-smoke-")),
  addr = "127.0.0.1:17319",
  base = "http://" + addr,
  children = [],
  key = () => randomBytes(32).toString("hex"),
  token = "1:" + key(),
  owner = key(),
  machine = key();
const launch = (args, extra) => {
  const child = spawn(
    new URL("../../bin/dfc", import.meta.url).pathname,
    args,
    { env: { HOME: home, PATH: "/usr/bin:/bin", ...extra }, stdio: "ignore" },
  );
  children.push(child);
  return child;
};
const rss = async (child) =>
  Number(
    (await readFile(`/proc/${child.pid}/status`, "utf8")).match(
      /VmHWM:\s+(\d+)/,
    )[1],
  );
const h = (k, s) => createHmac("sha256", k).update(s).digest();
try {
  const server = launch(
    [
      "serve",
      "--demo",
      "--addr",
      addr,
      "--write",
      "--book",
      join(home, "live.db"),
    ],
    {
      DF_MACHINE_KEYS: JSON.stringify({ lab: machine }),
      DF_OWNER_KEY: owner,
      TELEGRAM_BOT_TOKEN: token,
      TELEGRAM_OWNER_USER_ID: "1",
    },
  );
  for (let i = 0; i < 60; i++) {
    if (await fetch(base).catch(() => null)) break;
    await sleep(100);
  }
  assert.equal(server.exitCode, null);
  const agent = launch(
    [
      "agent",
      "--write",
      "--runs",
      home,
      "--host",
      "lab",
      "--endpoint",
      base + "/api/sample",
    ],
    { DF_MACHINE_KEY: machine, GOMAXPROCS: "1" },
  );
  const auth = { Authorization: `Bearer ${owner}` },
    state = await (await fetch(base + "/api/state")).json();
  assert.equal(Object.keys(state.Tasks).length, 14);
  assert.equal(state.Hosts.reserve, null);
  assert.equal(state.Tasks.T11.Release, "verified_in_book");
  assert(!state.Leases);
  for (const [i, m] of state.History.entries()) {
    const p = await (
      await fetch(base + "/api/state?at=" + new Date(m.At).toISOString())
    ).json();
    assert.deepEqual(p.History, state.History.slice(0, i + 1));
  }
  const events = (
    await fetch(base + "/api/events", { signal: AbortSignal.timeout(5000) })
  ).body.getReader();
  assert.match(
    new TextDecoder().decode((await events.read()).value),
    /data: 37/,
  );
  assert.equal(
    (
      await fetch(base + "/api/request?mode=demo", {
        method: "POST",
        headers: { ...auth, "Content-Type": "application/json" },
        body: JSON.stringify({
          Project: "sound",
          Text: "Срез",
          Outcome: "Сравнение",
        }),
      })
    ).status,
    204,
  );
  assert.match(
    new TextDecoder().decode((await events.read()).value),
    /data: 38/,
  );
  await events.cancel();
  const raw = new URLSearchParams({
    auth_date: String(Math.floor(Date.now() / 1000)),
    user: JSON.stringify({ id: 1 }),
  });
  raw.set(
    "hash",
    h(
      h("WebAppData", token),
      [...raw].map(([k, v]) => k + "=" + v).join("\n"),
    ).toString("hex"),
  );
  for (const [a, code] of [
    ["", 403],
    ["tma " + raw, 200],
  ]) {
    const r = await fetch(base + "/miniapp/api/state", {
      headers: { Authorization: a },
    });
    assert.equal(r.status, code);
    assert.match(
      r.headers.get("content-security-policy"),
      /script-src 'self'; style-src 'self'/,
    );
    if (code === 200) assert.equal((await r.json()).Writable, false);
  }
  const html = await (await fetch(base + "/api/snapshot")).text();
  assert.match(html, /Выпуск подтверждён/);
  assert.doesNotMatch(html, /<script|https?:|[\w.+-]+@[\w.-]+\.[a-z]{2,}/i);
  assert.match(html, /Content-Security-Policy/);
  let got = false;
  for (let i = 0; i < 45; i++) {
    const live = await (
      await fetch(base + "/api/state?mode=live", { headers: auth })
    ).json();
    if (live.Hosts.lab) {
      got = true;
      break;
    }
    await sleep(500);
  }
  assert(got);
  const a = await rss(agent),
    s = await rss(server);
  console.log(
    `replay=${state.History.length} SSE=37→38 mini=403/200 snapshot=ok signed=ok VmHWM server=${s}KiB agent=${a}KiB`,
  );
  assert(a * 1024 < 10000000);
  assert(s * 1024 < 40000000);
} finally {
  for (const c of children) {
    if (c.exitCode === null) {
      c.kill();
      await new Promise((r) => c.once("exit", r));
    }
  }
  await rm(home, { recursive: true, force: true });
}
