// ARTIFEX remote MCP runtime: the official SDK's stateless Streamable HTTP
// transport. The process listens on loopback only; the application proxies
// POST /mcp to it after authenticating the caller's artifex_key_* credential.
import { createServer } from "node:http";
import { McpServer } from "@modelcontextprotocol/sdk/server/mcp.js";
import { StreamableHTTPServerTransport } from "@modelcontextprotocol/sdk/server/streamableHttp.js";
import { ARTIFEXClient } from "./client.js";
import { createTools, executeTool } from "./tools.js";

export const MAX_REQUEST_BYTES = 256 * 1024;
const MAX_IN_FLIGHT = 64;
const KEY_PATTERN = /^artifex_key_[0-9a-f]{64}$/;
const SERVER_INFO = { name: "artifex-mcp-server", version: "0.2.0" };

function rpcError(code, message) {
  return JSON.stringify({ jsonrpc: "2.0", error: { code, message }, id: null });
}

function reject(res, status, code, message, headers = {}) {
  const body = rpcError(code, message);
  res.writeHead(status, {
    "Content-Type": "application/json", "Content-Length": Buffer.byteLength(body),
    "Cache-Control": "no-store", ...headers,
  });
  res.end(body);
}

function scopesFromRequest(req) {
  const raw = req.headers["x-artifex-mcp-scopes"];
  if (typeof raw !== "string") return [];
  return raw.split(",").map((scope) => scope.trim()).filter(Boolean);
}

// JSON-RPC ids are only unique per client, so in-flight calls are keyed by the
// caller's key as well. Cards are removed as soon as the request settles.
function callKey(token, id) {
  return `${token}:${typeof id}:${String(id)}`;
}

const READ_DRAIN_BYTES = 4 * 1024 * 1024;

// Bodies over MAX_REQUEST_BYTES are drained (up to a hard cap) instead of
// resetting the connection, so the caller receives a real 413 response.
function readBody(req) {
  return new Promise((resolve) => {
    const chunks = [];
    let length = 0;
    let overflow = false;
    req.on("data", (chunk) => {
      length += chunk.length;
      if (length > MAX_REQUEST_BYTES) { overflow = true; chunks.length = 0; }
      if (length > READ_DRAIN_BYTES) { resolve({ tooLarge: true, hard: true }); req.destroy(); return; }
      if (!overflow) chunks.push(chunk);
    });
    req.on("end", () => resolve(overflow ? { tooLarge: true } : { text: Buffer.concat(chunks).toString("utf8") }));
    req.on("error", () => resolve({ failed: true }));
  });
}

// One McpServer and transport per request: the stateless transport keeps no
// session state, so tools are built for exactly the caller's scopes.
function createMcpServer(client, requestSignal) {
  const server = new McpServer(SERVER_INFO);
  for (const tool of createTools(client)) {
    server.registerTool(tool.name, {
      title: tool.title, description: tool.description, inputSchema: tool.schema,
      outputSchema: tool.outputSchema, annotations: tool.annotations,
    }, async (args, extra) => {
      // Either the client cancelling the tool call or the HTTP connection
      // dropping cancels the backend request; writes are never retried.
      const signal = extra?.signal ? AbortSignal.any([extra.signal, requestSignal]) : requestSignal;
      try { return await executeTool(tool, args, signal); }
      catch (error) { return { isError: true, content: [{ type: "text", text: client.redact(error.message) }] }; }
    });
  }
  return server;
}

export function createHandler(config) {
  const pending = new Map();
  let inFlight = 0;
  return async function handle(req, res) {
    if (req.method !== "POST") {
      // Stateless mode has no server-initiated stream: GET/DELETE are not offered.
      return reject(res, 405, -32000, "Method not allowed; POST JSON-RPC to /mcp.", { Allow: "POST" });
    }
    const auth = req.headers.authorization || "";
    const token = auth.startsWith("Bearer ") ? auth.slice(7) : "";
    if (!KEY_PATTERN.test(token)) {
      return reject(res, 401, -32001, "Authorization: Bearer <artifex key> is required.");
    }
    const scopes = scopesFromRequest(req);
    if (!scopes.includes("mcp:read")) {
      return reject(res, 403, -32002, "This API key is missing the mcp:read scope.");
    }
    if (inFlight >= MAX_IN_FLIGHT) {
      return reject(res, 503, -32003, "Too many concurrent MCP requests.", { "Retry-After": "1" });
    }
    const body = await readBody(req);
    if (body.tooLarge) {
      res.setHeader("Connection", "close");
      return reject(res, 413, -32600, "Request body exceeds 256 KiB.");
    }
    if (body.failed) return reject(res, 400, -32700, "Could not read the request body.");
    let message;
    try { message = JSON.parse(body.text); }
    catch { return reject(res, 400, -32700, "Parse error: invalid JSON."); }
    if (!message || typeof message !== "object" || message.jsonrpc !== "2.0") {
      return reject(res, 400, -32600, "Invalid JSON-RPC 2.0 request.");
    }
    if (message.method === "notifications/cancelled") {
      // Stateless transports cannot route notifications to the request that is
      // still running, so cancellation is matched here by key and JSON-RPC id.
      const key = callKey(token, message.params?.requestId);
      pending.get(key)?.abort();
      res.writeHead(202, { "Cache-Control": "no-store" }).end();
      return;
    }

    const controller = new AbortController();
    const client = new ARTIFEXClient({
      baseURL: config.baseURL, language: config.language, timeoutMs: config.timeoutMs,
      token, password: "", allowWrites: scopes.includes("mcp:write"),
    });
    const server = createMcpServer(client, controller.signal);
    const transport = new StreamableHTTPServerTransport({
      sessionIdGenerator: undefined,
      enableJsonResponse: true,
    });

    const key = message.id === undefined ? null : callKey(token, message.id);
    inFlight++;
    let closed = false;
    const cleanup = () => {
      if (closed) return;
      closed = true;
      inFlight--;
      if (key) pending.delete(key);
      // A dropped client connection cancels the backend call in flight; a
      // write may still have landed, so it is never retried automatically.
      if (!res.writableEnded) controller.abort();
      server.close().catch(() => {});
    };
    if (key) pending.set(key, controller);
    res.on("close", cleanup);
    try {
      await server.connect(transport);
      await transport.handleRequest(req, res, message);
    } catch (error) {
      cleanup();
      if (!res.headersSent) reject(res, 500, -32603, "Internal MCP error.");
      else if (!res.writableEnded) res.end();
      // Never echo stack traces or credentials to an MCP caller.
      console.error(`artifex-mcp: ${error?.name || "error"}: ${client.redact(String(error?.message || error))}`);
    }
  };
}

export function createServerFromConfig(config) {
  const server = createServer(createHandler(config));
  server.requestTimeout = 60000;
  server.headersTimeout = 15000;
  server.keepAliveTimeout = 5000;
  server.maxConnections = 128;
  return server;
}
