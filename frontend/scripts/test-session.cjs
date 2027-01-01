const assert = require("node:assert/strict");
const fs = require("node:fs");
const vm = require("node:vm");
const ts = require("typescript");
const path = require("node:path");

const storage = new Map();
const events = [];
const pending = [];
const uploads = [];
class XHR {
  constructor() { this.upload = {}; this.status = 0; this.responseText = '{"error":"expired"}'; uploads.push(this); }
  open() {} setRequestHeader() {} send() {}
}
const sandbox = {
  exports: {}, Headers, Response, URLSearchParams, FormData, process: { env: {} },
  localStorage: { getItem: key => storage.get(key) || null, setItem: (key,value) => storage.set(key,value), removeItem: key => storage.delete(key) },
  window: { dispatchEvent: event => events.push(event.type) }, Event: class { constructor(type) { this.type = type; } },
  XMLHttpRequest: XHR,
  fetch: () => new Promise(resolve => pending.push(resolve)),
};
const source = fs.readFileSync(path.join(__dirname, "../src/lib/api.ts"), "utf8");
vm.runInNewContext(ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2020 } }).outputText, sandbox);
const api = sandbox.exports.api;

(async () => {
  api.setToken("old");
  const old = api.getPosts();
  api.setToken("new");
  pending.shift()(new Response('{"error":"expired"}', {status:401}));
  await assert.rejects(old);
  assert.equal(api.getToken(), "new", "old401 erased the new login");
  assert.equal(events.length, 0);

  const current = api.getPosts();
  pending.shift()(new Response('{"error":"expired"}', {status:401}));
  await assert.rejects(current);
  assert.equal(api.getToken(), null, "current401 must end the expired session");
  assert.equal(events.length, 1);

  api.setToken("held");
  const held = api.publishPostNow("p");
  pending.shift()(new Response('{"error":"the platform takes no further post","reason":"hết lượt hôm nay","waiting_until":"2026-12-26T08:01:00Z"}', {status:409}));
  await assert.rejects(held, error => error.waitingUntil === "2026-12-26T08:01:00Z" && error.reason === "hết lượt hôm nay", "the refusal says why and until when");

  for (const [said, shown] of [["YouTube only takes files uploaded to PostPilot (channel Kênh B)", "YouTube chỉ nhận tệp tải lên PostPilot."],
    ["TikTok only takes files uploaded to PostPilot (channel Bếp (Nhà))", "TikTok chỉ nhận tệp tải lên PostPilot."], ["post not found", "post not found"]]) {
    const refused = api.createPost({});
    pending.shift()(new Response(JSON.stringify({ error: said }), {status:400}));
    await assert.rejects(refused, error => error.message === shown);
  }

  const asked = [], answerLater = sandbox.fetch;
  sandbox.fetch = (url, options) => { asked.push(`${options.method || "GET"} ${String(url).replace(/^.*?\/api\//, "/api/")}`); return answerLater(url, options); };
  const busy = api.deleteChannel("c");
  pending.shift()(new Response('{"error":"posts are on their way","open_posts":2}', {status:409}));
  await assert.rejects(busy, error => error.openPosts === 2 && error.status === 409, "the refusal says how many posts are on their way");
  const given = api.deleteChannel("c", true);
  pending.shift()(new Response('{"access_revoked":false}', {status:200}));
  assert.equal((await given).access_revoked, false);
  const consent = api.getConnectUrl("YOUTUBE");
  pending.shift()(new Response('{"oauth_login_url":"https://accounts.example/consent"}', {status:200}));
  assert.equal(await consent, "https://accounts.example/consent");
  assert.deepEqual(asked, ["DELETE /api/v1/channels/c", "DELETE /api/v1/channels/c?abandon=true", "GET /api/v1/auth/youtube/login"]);
  sandbox.fetch = answerLater;

  api.setToken("upload-old");
  const upload = api.uploadMedia(new Blob(["test"]));
  api.setToken("upload-new");
  const xhr = uploads.shift(); xhr.status=401; xhr.onload();
  await assert.rejects(upload);
  assert.equal(api.getToken(), "upload-new", "stale upload401 erased a new login");

  process.env.TZ = "Asia/Ho_Chi_Minh";
  const schedule = {exports:{}, require};
  const scheduleSource = fs.readFileSync(path.join(__dirname,"../src/lib/schedule.ts"),"utf8");
  vm.runInNewContext(ts.transpileModule(scheduleSource,{compilerOptions:{module:ts.ModuleKind.CommonJS,target:ts.ScriptTarget.ES2020}}).outputText,schedule);
  const original="2026-10-28T03:30:00.000Z";
  const local=schedule.exports.toLocalInputValue(new Date(original));
  assert.equal(local,"2026-10-28T10:30");
  assert.equal(new Date(local).toISOString(),original,"unchanged schedule shifted timezone");
  console.log("PASS: stale/current fetch401, stale upload401, a platform that takes no post and Vietnam schedule round trip");
})().catch(error => {console.error(error); process.exitCode=1;});
