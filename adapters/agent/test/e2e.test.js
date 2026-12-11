import assert from "node:assert/strict";
import test from "node:test";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";
import extension from "../pi-extension.js";

const url = process.env.ARTIFEX_E2E_URL;
assert.ok(url, "Run through ARTIFEX_ADAPTER_E2E=1 go test ./server -run TestAgentAdapterE2E -count=1 -v with a disposable database.");

const keys = JSON.parse(process.env.ARTIFEX_E2E_KEYS || "{}");
const findingID = process.env.ARTIFEX_E2E_FINDING_ID;
const foreignFindingID = process.env.ARTIFEX_E2E_FOREIGN_FINDING_ID;
const foreignTaskID = process.env.ARTIFEX_E2E_FOREIGN_TASK_ID;
const password = process.env.ARTIFEX_E2E_PASSWORD;
const mcpURL = `${url}/mcp`;

async function connect(t, key, headers = {}) {
  const transport = new StreamableHTTPClientTransport(new URL(mcpURL), {
    requestInit: { headers: { ...(key ? { Authorization: `Bearer ${key}` } : {}), ...headers } },
  });
  const client = new Client({ name: "artifex-e2e", version: "1.0.0" });
  t.after(() => client.close().catch(() => {}));
  await client.connect(transport);
  return client;
}

async function call(client, name, args = {}) {
  const result = await client.callTool({ name: `artifex_${name}`, arguments: args });
  assert.ok(!result.isError, JSON.stringify(result.content));
  assert.deepEqual(JSON.parse(result.content[0].text), result.structuredContent);
  return result.structuredContent.data;
}

async function rejected(t, key, status, headers = {}) {
  await assert.rejects(connect(t, key, headers), (error) => {
    assert.equal(error.code, status, `${error.code}: ${error.message}`);
    assert.ok(!error.message.includes("artifex_key_"));
    return true;
  });
}

async function post(body, headers = {}) {
  return fetch(mcpURL, {
    method: "POST",
    body: typeof body === "string" ? body : JSON.stringify(body),
    headers: { "Content-Type": "application/json", "Accept": "application/json, text/event-stream", ...headers },
  });
}

test("write key: remote Streamable HTTP tool parity and the full task lifecycle", async (t) => {
  const client = await connect(t, keys.write);
  const { tools } = await client.listTools();
  assert.equal(tools.length, 9);
  assert.deepEqual(tools.map((tool) => tool.name).sort(), [
    "artifex_control_task", "artifex_create_task", "artifex_get_coverage", "artifex_get_finding",
    "artifex_get_task", "artifex_health", "artifex_list_findings", "artifex_list_tasks",
    "artifex_update_finding_status",
  ]);
  assert.equal(tools.find((tool) => tool.name === "artifex_create_task").annotations.readOnlyHint, false);
  assert.equal(tools.find((tool) => tool.name === "artifex_control_task").annotations.idempotentHint, true);
  assert.equal(tools.find((tool) => tool.name === "artifex_get_finding").annotations.readOnlyHint, true);

  assert.ok(await call(client, "health"));
  const created = await call(client, "create_task", {
    name: "Agent adapter E2E", description: "Local isolated fixture; do not contact targets.",
    goal: "Record a task for adapter verification.",
  });
  assert.match(created.id, /^[1-9][0-9]*$/);
  assert.equal(created.goal, "Record a task for adapter verification.");
  assert.equal((await call(client, "get_task", { task_id: created.id })).id, created.id);
  const listed = await call(client, "list_tasks", { limit: 100 });
  assert.ok(listed.tasks.some((task) => task.id === created.id));
  assert.equal((await call(client, "list_tasks", { page: 100, limit: 1 })).tasks.length, 0);

  await call(client, "control_task", { task_id: created.id, action: "pause" });
  assert.equal((await call(client, "get_task", { task_id: created.id })).paused, true);
  await call(client, "control_task", { task_id: created.id, action: "resume" });
  assert.equal((await call(client, "get_task", { task_id: created.id })).paused, false);
  assert.ok(await call(client, "get_coverage", { task_id: created.id }));

  const findings = await call(client, "list_findings", { severity: "high", q: "adapter fixture", limit: 10 });
  assert.ok(findings.items.some((finding) => finding.id === findingID));
  const finding = await call(client, "get_finding", { finding_id: findingID });
  assert.equal(finding.id, findingID);
  assert.match(finding.evidence, /SIMULATED/);
  const updated = await call(client, "update_finding_status", {
    finding_id: findingID, status: "confirmed", reason: "adapter E2E triage", expected_status: "pending",
  });
  assert.equal(updated.status, "confirmed");
  assert.equal(updated.changed, true);
  assert.equal(updated.notified, true);
  const stale = await client.callTool({
    name: "artifex_update_finding_status",
    arguments: { finding_id: findingID, status: "fixed", reason: "stale guard", expected_status: "pending" },
  });
  assert.equal(stale.isError, true);
  assert.match(stale.content[0].text, /HTTP 409/);
  assert.equal((await call(client, "get_finding", { finding_id: findingID })).status, "confirmed");
  assert.equal((await call(client, "list_findings", { task_id: created.id })).total, 0);
});

test("read key: writes stay hidden even when the caller spoofs the scope header", async (t) => {
  const client = await connect(t, keys.read, { "X-Artifex-Mcp-Scopes": "mcp:read,mcp:write" });
  const { tools } = await client.listTools();
  assert.equal(tools.length, 6);
  assert.ok(!tools.some((tool) => tool.name === "artifex_update_finding_status"));
  assert.ok(tools.every((tool) => tool.annotations.readOnlyHint));
  assert.equal(await call(client, "list_tasks", { limit: 1 }).then((r) => typeof r.total), "number");
  for (const [name, args] of [
    ["create_task", { description: "x", goal: "y" }],
    ["control_task", { task_id: "1", action: "pause" }],
    ["update_finding_status", { finding_id: findingID, status: "fixed", reason: "read only" }],
  ]) {
    const result = await client.callTool({ name: `artifex_${name}`, arguments: args });
    assert.equal(result.isError, true);
    assert.match(result.content[0].text, /not found/i);
  }
});

test("credentials: missing, invalid, expired, revoked and tasks-only keys never reach /mcp", async (t) => {
  const anonymous = await post({ jsonrpc: "2.0", id: 1, method: "initialize",
    params: { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "t", version: "1" } } });
  assert.equal(anonymous.status, 401);
  const expiring = await post({ jsonrpc: "2.0", id: 2, method: "initialize",
    params: { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "t", version: "1" } } },
    { Authorization: `Bearer ${keys.expired}` });
  assert.equal(expiring.status, 401);
  await rejected(t, keys.invalid, 401);
  await rejected(t, keys.expired, 401);
  await rejected(t, keys.revoked, 401);
  await rejected(t, keys.tasksOnly, 403);
});

test("task ownership is enforced for API keys", async (t) => {
  const client = await connect(t, keys.read);
  const writeClient = await connect(t, keys.write);
  await assert.rejects(call(client, "get_task", { task_id: foreignTaskID }), /HTTP 404/);
  await assert.rejects(call(writeClient, "update_finding_status", {
    finding_id: foreignFindingID, status: "fixed", reason: "foreign ownership",
  }), /HTTP 404/);
  const listed = await call(client, "list_tasks", { limit: 100 });
  assert.ok(!listed.tasks.some((task) => task.id === foreignTaskID));
  // The exploration finding surface is owner-scoped too, for list and detail.
  await assert.rejects(call(client, "list_findings", { task_id: foreignTaskID }), /HTTP 404/);
  await assert.rejects(call(client, "get_finding", { finding_id: foreignFindingID }), /HTTP 404/);
  const unfiltered = await call(client, "list_findings", { limit: 100 });
  assert.ok(!unfiltered.items.some((finding) => finding.id === foreignFindingID));
  assert.equal((await call(client, "get_finding", { finding_id: findingID })).id, findingID);
});

test("protocol hardening: GET, malformed JSON and oversized bodies are refused", async () => {
  const headers = { Authorization: `Bearer ${keys.read}` };
  const get = await fetch(mcpURL, { headers });
  assert.equal(get.status, 405);
  const malformed = await post("{", headers);
  assert.equal(malformed.status, 400);
  const oversized = await post({
    jsonrpc: "2.0", id: 9, method: "tools/call",
    params: { name: "artifex_health", arguments: { padding: "x".repeat(300 * 1024) } },
  }, headers);
  assert.equal(oversized.status, 413);
});

test("cancellation leaves the runtime healthy for the next call", async (t) => {
  const client = await connect(t, keys.read);
  const controller = new AbortController();
  const call_tasks = client.callTool({ name: "artifex_list_tasks", arguments: { limit: 50 } }, undefined,
    { signal: controller.signal });
  controller.abort();
  await assert.rejects(call_tasks);
  const fresh = await connect(t, keys.read);
  assert.equal((await fresh.listTools()).tools.length, 6);
  assert.ok(await call(fresh, "health"));
});

test("Pi tools → same real backend → create and read task, retrieve evidence, reject bad IDs", async () => {
  const saved = { ...process.env };
  Object.assign(process.env, { ARTIFEX_URL: url, ARTIFEX_TOKEN: "", ARTIFEX_PASSWORD: password, ARTIFEX_ALLOW_WRITES: "true" });
  const tools = new Map();
  try { extension({ registerTool: (tool) => tools.set(tool.name, tool) }); }
  finally {
    for (const key of Object.keys(process.env)) if (!(key in saved)) delete process.env[key];
    Object.assign(process.env, saved);
  }
  const run = async (name, args) => (await tools.get(`artifex_${name}`).execute("e2e", args)).details.data;
  const created = await run("create_task", { description: "Pi local fixture", goal: "Verify Pi tool adapter" });
  assert.equal((await run("get_task", { task_id: created.id })).goal, "Verify Pi tool adapter");
  assert.equal((await run("get_finding", { finding_id: findingID })).id, findingID);
  await assert.rejects(run("get_task", { task_id: "../settings" }));
  await assert.rejects(run("get_task", { task_id: "999999999" }), /HTTP 404/);
});
