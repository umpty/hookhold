import { spawn } from "node:child_process";
import { createHmac } from "node:crypto";
import { mkdirSync, mkdtempSync, readFileSync } from "node:fs";
import { createServer } from "node:http";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";

const [binary, modules, shots] = process.argv.slice(2);
const require = createRequire(join(modules, "x.js"));
const playwright = require("playwright");
const axe = readFileSync(require.resolve("axe-core/axe.min.js"), "utf8");
const phrase = "a quiet lamp in june";
const problems = [];

const app = createServer((request, response) => {
  request.resume();
  request.on("end", () => {
    response.statusCode = request.url.startsWith("/broken") ? 502 : 200;
    response.end(response.statusCode === 200 ? "ok" : "<h1>Bad gateway</h1>");
  });
});
await new Promise((done) => app.listen(0, "127.0.0.1", done));
const appAddress = `http://127.0.0.1:${app.address().port}`;

const server = spawn(binary, ["serve", "--listen", "127.0.0.1:18090", "--data", mkdtempSync(join(tmpdir(), "screens-"))], {
  stdio: ["ignore", "ignore", "pipe"],
});
let notes = "";
server.stderr.on("data", (data) => (notes += data));
while (!/Setup code: (\S+)/.test(notes)) {
  await new Promise((done) => setTimeout(done, 50));
}
const code = /Setup code: (\S+)/.exec(notes)[1];
const base = "http://127.0.0.1:18090";

function expect(what, holds) {
  if (!holds) {
    problems.push(what);
  }
}

async function look(page, name) {
  const wide = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(`${name}: ${wide} pixels too wide`, wide <= 0);
  await page.evaluate(axe);
  const found = await page.evaluate(() => axe.run());
  for (const violation of found.violations) {
    problems.push(`${name}: ${violation.id}: ${violation.nodes.map((node) => node.target.join(" ")).join(", ")}`);
  }
  if (shots) {
    mkdirSync(shots, { recursive: true });
    await page.screenshot({ path: join(shots, `${name}.png`), fullPage: true });
  }
}

async function until(what, holds) {
  for (let tries = 0; tries < 300; tries++) {
    if (await holds()) {
      return;
    }
    await new Promise((done) => setTimeout(done, 100));
  }
  throw new Error(`waited in vain for ${what}`);
}

const rows = (page) => page.locator("tbody tr").count();

async function send(address, body, headers = {}, method = "POST") {
  const answer = await fetch(address, { method, body, headers });
  return answer.headers.get("hookhold-id");
}

function github(body) {
  return { "X-Hub-Signature-256": `sha256=${createHmac("sha256", "geheim").update(body).digest("hex")}` };
}

const first = await playwright.chromium.launch();
const setup = await first.newPage({ viewport: { width: 1024, height: 768 } });
setup.on("console", (message) => message.type() === "error" && problems.push(`console: ${message.text()}`));
await setup.goto(base);
await look(setup, "setup");
await setup.fill("#code", "wrong");
await setup.fill("#password", phrase);
await setup.click("button.primary");
expect("a wrong code is refused", await setup.locator("[role=alert]").isVisible());
problems.splice(0, problems.length, ...problems.filter((text) => !text.includes("status of 422")));
await setup.fill("#code", code.toLowerCase());
await setup.fill("#password", phrase);
await setup.click("button.primary");
await setup.fill("#name", "Repository events");
await setup.selectOption("#provider", "github");
await setup.fill("#secrets", "geheim");
await setup.click("button.primary");
const hooks = await setup.locator("#address").textContent();
for (const [name, path] of [
  ["Deploy", "/hooks/deploy"],
  ["A target with quite a long name that has to wrap somewhere", "/broken/and/long"],
]) {
  await setup.goto(`${base}/inboxes/1/targets`);
  await setup.fill("#name", name);
  await setup.fill("#url", appAddress + path);
  await setup.click("button.primary");
  expect("an internal address is refused", (await setup.locator("#url-error").textContent()).includes("internal"));
  await setup.check("#internal");
  await setup.click("button.primary");
}
problems.splice(0, problems.length, ...problems.filter((text) => !text.includes("status of 422")));
await setup.goto(`${base}/inboxes/1/targets`);
await setup.fill("#name", "Laptop");
await setup.selectOption("#kind", "connection");
expect("a connection needs no address", !(await setup.locator("#url").isVisible()));
await setup.click("button.primary");
await setup.click("#token button:not([data-copy])");
await look(setup, "token");
await setup.goto(`${base}/targets/3/delete`);
await look(setup, "confirm");
await setup.click("button.danger");
await setup.goto(`${base}/?inbox=1`);
await look(setup, "empty");

const push = JSON.stringify({ ref: "refs/heads/main", commits: [{ id: "6dcb09b5b57875f334f61aebed695e2e4193db5e", message: "Fix \u202e retry" }], total: 12345678901234567890n.toString() });
const uid = await send(`${hooks}/push?token=geheim&attempt=1`, push, {
  ...github(push),
  "Content-Type": "application/json",
  "X-GitHub-Delivery": "72d3162e-cc78-11e3-81ab-4c9367dc0958",
  Authorization: "Bearer geheim",
  "X-Long": "long".repeat(80),
});
await setup.locator(`#r-${uid}`).waitFor();
await send(hooks, push, { ...github(push), "X-GitHub-Delivery": "72d3162e-cc78-11e3-81ab-4c9367dc0958" });
await send(`${hooks}/${"a-very-long-path/".repeat(12)}`, "plain text\nin two lines", github("plain text\nin two lines"));
await send(hooks, "forged", { "X-Hub-Signature-256": "sha256=00" });
const bytes = Buffer.from([0, 1, 2, 255, 254, 10, 13, 60, 115]);
const raw = await send(hooks, bytes, github(bytes), "PUT");
await send(hooks, undefined, {}, "GET");

await until("six requests", async () => (await rows(setup)) === 6);
await setup.check(`#pick-${uid}`);
await send(hooks, "one more", github("one more"));
await until("a seventh request", async () => (await rows(setup)) === 7);
expect("a tick survives new requests", await setup.isChecked(`#pick-${uid}`));
await setup.selectOption("#target", { label: "Deploy" });
await setup.click("#replay-selected");
await setup.goto(`${base}/requests/${uid}`);
await until("the replay", async () => (await rows(setup)) === 3 && !(await setup.locator("#deliveries").textContent()).includes("None"));
expect("no value that gives access is shown", !(await setup.content()).includes("geheim"));

const state = await setup.context().storageState();
await first.close();

const pages = {
  requests: "/?inbox=1",
  request: `/requests/${uid}`,
  bytes: `/requests/${raw}?show=all`,
  search: "/?q=nothing",
  inboxes: "/inboxes",
  inbox: "/inboxes/1",
  "new-inbox": "/inboxes/new",
  target: "/targets/2",
  replay: "/replay?target=1&all=yes&inbox=1",
  "replay-failed": "/replay?target=2&all=yes&inbox=1&show=waiting",
  delete: "/delete?all=yes",
  settings: "/settings",
  missing: "/nothing",
};

for (const engine of ["chromium", "webkit", "firefox"]) {
  const browser = await playwright[engine].launch();
  for (const colorScheme of ["light", "dark"]) {
    for (const width of [320, 390, 1024, 1440]) {
      const context = await browser.newContext({ viewport: { width, height: 900 }, colorScheme, storageState: state });
      const page = await context.newPage();
      for (const [name, path] of Object.entries(pages)) {
        await page.goto(base + path);
        await look(page, `${engine}-${colorScheme}-${width}-${name}`);
      }
      await context.close();
      const stranger = await browser.newContext({ viewport: { width, height: 900 }, colorScheme });
      const login = await stranger.newPage();
      await login.goto(`${base}/requests/${uid}`);
      await look(login, `${engine}-${colorScheme}-${width}-login`);
      if (width === 1024) {
        await login.fill("#password", phrase);
        await login.keyboard.press("Enter");
        await login.waitForURL(`**/requests/${uid}`);
        for (let press = 0; press < 40; press++) {
          await login.keyboard.press("Tab");
        }
        await login.goto(`${base}/`);
        const before = await rows(login);
        await send(hooks, "live", github("live"));
        await until("a new request", async () => (await rows(login)) > before);
      }
      await stranger.close();
    }
  }
  await browser.close();
}

server.kill("SIGTERM");
app.close();
for (const problem of problems) {
  console.error(problem);
}
console.log(`${problems.length} problems`);
process.exit(problems.length ? 1 : 0);
