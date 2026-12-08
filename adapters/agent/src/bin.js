#!/usr/bin/env node
// Entry point for the ARTIFEX remote MCP runtime. It listens on loopback only;
// the application proxies /mcp to it after authenticating the caller's key.
import { serverConfigFromEnv } from "./client.js";
import { createServerFromConfig } from "./mcp.js";

let config;
try {
  config = serverConfigFromEnv();
} catch (error) {
  console.error(error.message);
  process.exit(1);
}
const server = createServerFromConfig(config);
server.on("error", (error) => {
  console.error(`artifex-mcp: ${error.message}`);
  process.exit(1);
});
server.listen(config.port, config.host, () => {
  const address = server.address();
  // The supervisor and the E2E harness read this one line to learn the port.
  console.log(`artifex-mcp listening on http://${config.host}:${address.port}`);
});
const stop = () => server.close(() => process.exit(0));
process.on("SIGTERM", stop);
process.on("SIGINT", stop);
