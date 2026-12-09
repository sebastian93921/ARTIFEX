import assert from "node:assert/strict";
import test from "node:test";
import { createTools } from "../src/tools.js";

// POST /api/tasks decodes these fields with DisallowUnknownFields.
const TASK_FIELDS = new Set([
  "name", "description", "goal", "external_request_id", "scope",
  "timeout_seconds", "plan_heartbeat_seconds", "coverage_enabled", "seed_first_intent",
]);

test("artifex_create_task advertises only fields the task endpoint accepts", () => {
  const tools = createTools({ config: { allowWrites: true } });
  const create = tools.find((tool) => tool.name === "artifex_create_task");
  assert.ok(create, "the write tool must be present for a write-scoped key");
  const fields = Object.keys(create.schema.shape);
  assert.ok(!fields.includes("company_ids"), "company_ids is rejected by the strict decoder and must not be advertised");
  assert.deepEqual(fields.sort(), ["description", "goal", "name", "timeout_seconds"]);
  assert.ok(fields.every((field) => TASK_FIELDS.has(field)));
});
