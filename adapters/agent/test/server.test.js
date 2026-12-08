import assert from "node:assert/strict";
import { createServer } from "node:http";
import { once } from "node:events";
import test from "node:test";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";
import { createServerFromConfig } from "../src/mcp.js";

const READ_KEY = "artifex_key_" + "a".repeat(64);
const WRITE_KEY = "artifex_key_" + "b".repeat(64);

async function listen(server) {
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  return server.address().port;
}

async function backend(t, handler) {
  const server = createServer((req, res) => {
    if (handler) return handler(req, res);
    res.setHeader("Content-Type", "application/json");
    if (req.url === "/api/tasks") return res.end(JSON.stringify({ tasks: [{ id: "1" }, { id: "2" }], active: "1" }));
    if (req.url === "/api/health") return res.end(JSON.stringify({ ok: true }));
    res.end("{}");
  });
  const port = await listen(server);
  t.after(() => { server.closeAllConnections(); server.close(); });
  return `http://127.0.0.1:${port}`;
}

async function runtime(t, baseURL, overrides = {}) {
  const server = createServerFromConfig({
    baseURL: new URL(baseURL), language: "en", timeoutMs: 30000, host: "127.0.0.1", port: 0, ...overrides,
  });
  const port = await listen(server);
  t.after(() => { server.closeAllConnections(); server.close(); });
  return `http://127.0.0.1:${port}/mcp`;
}

function connect(t, url, { key = READ_KEY, scopes = ["mcp:read"], ...options } = {}) {
  const transport = new StreamableHTTPClientTransport(new URL(url), {
    requestInit: { headers: { Authorization: `Bearer ${key}`, "X-Artifex-Mcp-Scopes": scopes.join(",") } },
    ...options,
  });
  const client = new Client({ name: "artifex-mcp-test", version: "1.0.0" });
  t.after(() => client.close());
  return client.connect(transport).then(() => client);
}

async function post(url, { key = READ_KEY, scopes = "mcp:read", body, headers = {} } = {}) {
  return fetch(url, {
    method: "POST",
    body: typeof body === "string" ? body : JSON.stringify(body),
    headers: { "Content-Type": "application/json", "Accept": "application/json, text/event-stream",
      ...(key ? { Authorization: `Bearer ${key}` } : {}), ...(scopes ? { "X-Artifex-Mcp-Scopes": scopes } : {}),
      ...headers },
  });
}

const initialize = { jsonrpc: "2.0", id: 1, method: "initialize",
  params: { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "t", version: "1" } } };

test("rejects non-POST, missing keys and keys without mcp:read before touching the backend", async (t) => {
  const url = await runtime(t, await backend(t));
  const get = await fetch(url, { headers: { Authorization: `Bearer ${READ_KEY}`, "X-Artifex-Mcp-Scopes": "mcp:read" } });
  assert.equal(get.status, 405);
  for (const request of [
    await post(url, { key: "", body: initialize }),
    await post(url, { key: "not-a-key", body: initialize }),
    await post(url, { key: "artifex_key_" + "c".repeat(63), body: initialize }),
    await post(url, { key: "eyJhbGciOiJIUzI1NiJ9.admin.jwt", body: initialize }),
  ]) {
    assert.equal(request.status, 401);
    const parsed = await request.json();
    assert.equal(parsed.jsonrpc, "2.0");
    assert.equal(parsed.error.code, -32001);
  }
  const denied = await post(url, { scopes: "tasks:read", body: initialize });
  assert.equal(denied.status, 403);
  assert.match((await denied.json()).error.message, /mcp:read/);
  const empty = await post(url, { scopes: "", body: initialize });
  assert.equal(empty.status, 403);
});

test("the runtime holds no credential of its own and forwards only the caller's key", async (t) => {
  const seen = [];
  const base = await backend(t, (req, res) => {
    seen.push({ authorization: req.headers.authorization, cookie: req.headers.cookie });
    res.setHeader("Content-Type", "application/json");
    res.end(JSON.stringify({ tasks: [], active: "" }));
  });
  const url = await runtime(t, base);
  const client = await connect(t, url, { key: READ_KEY });
  await client.callTool({ name: "artifex_list_tasks", arguments: {} });
  // A second caller with a different key must never inherit the first one's.
  const other = await connect(t, url, { key: WRITE_KEY, scopes: ["mcp:read", "mcp:write"] });
  await other.callTool({ name: "artifex_list_tasks", arguments: {} });
  assert.deepEqual(seen.map((entry) => entry.authorization), [`Bearer ${READ_KEY}`, `Bearer ${WRITE_KEY}`]);
  assert.ok(seen.every((entry) => entry.cookie === undefined));
});

test("tools/list is filtered by scope and read-only keys cannot discover writes", async (t) => {
  const url = await runtime(t, await backend(t));
  const read = await connect(t, url);
  const readTools = (await read.listTools()).tools;
  assert.equal(readTools.length, 6);
  assert.deepEqual(readTools.map((tool) => tool.name).sort(), [
    "artifex_get_coverage", "artifex_get_finding", "artifex_get_task", "artifex_health",
    "artifex_list_findings", "artifex_list_tasks",
  ]);
  assert.ok(readTools.every((tool) => tool.annotations.readOnlyHint === true));
  const hidden = await read.callTool({ name: "artifex_create_task", arguments: { description: "x", goal: "y" } });
  assert.equal(hidden.isError, true);
  assert.match(hidden.content[0].text, /not found/i);

  const write = await connect(t, url, { key: WRITE_KEY, scopes: ["mcp:read", "mcp:write"] });
  const writeTools = (await write.listTools()).tools;
  assert.equal(writeTools.length, 8);
  const create = writeTools.find((tool) => tool.name === "artifex_create_task");
  assert.equal(create.annotations.readOnlyHint, false);
  assert.equal(create.annotations.destructiveHint, true);
  // Descriptions and schemas stay those of the shared adapter definitions.
  assert.match(create.description, /locally isolated lab/);
  assert.deepEqual(create.inputSchema.required, ["description", "goal"]);
  assert.equal(create.inputSchema.properties.timeout_seconds.default, 600);
});

test("health, task listing and structured results keep the documented shapes", async (t) => {
  const url = await runtime(t, await backend(t));
  const client = await connect(t, url);
  const health = await client.callTool({ name: "artifex_health", arguments: {} });
  assert.deepEqual(JSON.parse(health.content[0].text), health.structuredContent);
  assert.deepEqual(health.structuredContent.data, { ok: true });
  const page = await client.callTool({ name: "artifex_list_tasks", arguments: { page: 2, limit: 1 } });
  assert.deepEqual(page.structuredContent.data, { tasks: [{ id: "2" }], total: 2, page: 2, page_size: 1, active: "1" });
  const invalid = await client.callTool({ name: "artifex_get_task", arguments: { task_id: "../settings" } });
  assert.equal(invalid.isError, true);
});

test("malformed, oversized and unexpected requests are rejected without crashing", async (t) => {
  const url = await runtime(t, await backend(t));
  const malformed = await post(url, { body: "{" });
  assert.equal(malformed.status, 400);
  assert.equal((await malformed.json()).error.code, -32700);
  const oversized = await post(url, { body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: initialize.method,
    params: { padding: "x".repeat(300 * 1024) } }) });
  assert.equal(oversized.status, 413);
  const unknownMethod = await post(url, { body: { jsonrpc: "2.0", id: 2, method: "resources/list" } });
  assert.equal(unknownMethod.status, 200);
  assert.equal((await unknownMethod.json()).error.code, -32601);
  // The process is still serving after every rejection.
  const client = await connect(t, url);
  assert.equal((await client.listTools()).tools.length, 6);
});

test("a dropped client connection cancels the backend request in flight", async (t) => {
  let received;
  const cancelled = new Promise((resolve) => { received = resolve; });
  const base = await backend(t, (req) => {
    // Never answer: the call only ends when the caller gives up.
    received(req);
  });
  const url = await runtime(t, base);
  const client = await connect(t, url);
  const controller = new AbortController();
  const call = client.callTool({ name: "artifex_list_tasks", arguments: {} }, undefined, { signal: controller.signal });
  const req = await cancelled;
  const aborted = new Promise((resolve) => { req.on("close", () => resolve(!req.readableEnded)); });
  controller.abort();
  await assert.rejects(call);
  assert.equal(await aborted, true);
  // A later request still works: cancellation never poisons the runtime.
  const fresh = await connect(t, url);
  assert.equal((await fresh.listTools()).tools.length, 6);
});

test("an uncertain write time is reported once and never retried", async (t) => {
  let writes = 0;
  const base = await backend(t, (req, res) => {
    if (req.method === "POST" && req.url === "/api/tasks") { writes++; return; } // accepted, never answered
    res.setHeader("Content-Type", "application/json");
    res.end("{}");
  });
  const url = await runtime(t, base, { timeoutMs: 200 });
  const client = await connect(t, url, { key: WRITE_KEY, scopes: ["mcp:read", "mcp:write"] });
  const result = await client.callTool({ name: "artifex_create_task", arguments: { description: "lab", goal: "fixture" } });
  assert.equal(result.isError, true);
  assert.match(result.content[0].text, /timed out.*check task status before retrying/);
  assert.equal(writes, 1);
});

test("backend failures and diagnostics never echo the caller's key", async (t) => {
  const base = await backend(t, (req, res) => {
    res.writeHead(500, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ error: `storage rejected ${req.headers.authorization}` }));
  });
  const url = await runtime(t, base);
  const client = await connect(t, url);
  const result = await client.callTool({ name: "artifex_list_tasks", arguments: {} });
  assert.equal(result.isError, true);
  assert.match(result.content[0].text, /HTTP 500/);
  assert.ok(!result.content[0].text.includes(READ_KEY));
  assert.ok(!result.content[0].text.includes("artifex_key_"));
});

test("configuration accepts only loopback listen addresses", async () => {
  const { serverConfigFromEnv } = await import("../src/client.js");
  const parsed = serverConfigFromEnv({ ARTIFEX_MCP_ADDR: "127.0.0.1:0" });
  assert.equal(parsed.port, 0);
  assert.equal(parsed.token, "");
  assert.equal(parsed.password, "");
  for (const address of ["0.0.0.0:8790", "10.0.0.5:8790", "example.com:8790", "127.0.0.1", "127.0.0.1:99999", "127.0.0.1:8790/x"]) {
    assert.throws(() => serverConfigFromEnv({ ARTIFEX_MCP_ADDR: address }), /ARTIFEX_MCP_ADDR/);
  }
  // A supervisor-supplied credential is never picked up by the runtime.
  const withSecrets = serverConfigFromEnv({ ARTIFEX_TOKEN: "env-token", ARTIFEX_PASSWORD: "env-password" });
  assert.equal(withSecrets.token, "");
  assert.equal(withSecrets.password, "");
});
