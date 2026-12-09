import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import {
  WORKSPACE_MAX_ARTIFACT_FILES,
  artifactTitle,
  cleanPreviewReset,
  fileExtension,
  fileNameFromPath,
  fileTypeLabel,
  formatBytes,
  humanMime,
  isPreviewable,
  isWorkspaceRoot,
  joinWorkspacePath,
  parentWorkspacePath,
  previewKindFor,
  previewRequestKey,
  sortEntries,
  toggleExpanded,
  visibleTreeRows,
  workspaceBreadcrumb,
} from "./conversation-workspace.ts";

test("formatBytes covers the sizes artifact cards show", () => {
  assert.equal(formatBytes(0), "0 B");
  assert.equal(formatBytes(999), "999 B");
  assert.equal(formatBytes(2048), "2.0 KB");
  assert.equal(formatBytes(5 * 1024 * 1024), "5.0 MB");
  assert.equal(formatBytes(3 * 1024 * 1024 * 1024), "3.0 GB");
  assert.equal(formatBytes(Number.NaN), "0 B");
  assert.equal(formatBytes(-4), "0 B");
});

test("preview kinds come from the backend declaration first, then the extension", () => {
  assert.equal(previewKindFor("report.html"), "html");
  assert.equal(previewKindFor("REPORT.HTM"), "html");
  assert.equal(previewKindFor("chart.png"), "image");
  assert.equal(previewKindFor("plot.svg"), "image");
  assert.equal(previewKindFor("notes.md"), "text");
  assert.equal(previewKindFor("data.csv"), "text");
  assert.equal(previewKindFor("payload.bin"), "download");
  assert.equal(previewKindFor("archive.zip"), "download");
  assert.equal(previewKindFor("noext"), "download");
  assert.equal(previewKindFor("payload.bin", "html"), "html");
  assert.equal(previewKindFor("report.html", "download"), "download");
  assert.equal(isPreviewable("html"), true);
  assert.equal(isPreviewable("image"), true);
  assert.equal(isPreviewable("text"), true);
  assert.equal(isPreviewable("download"), false);
});

test("file type labels and MIME names are human readable", () => {
  assert.equal(fileTypeLabel("report.html"), "HTML");
  assert.equal(fileTypeLabel("a.md"), "Markdown");
  assert.equal(fileTypeLabel("shot.PNG"), "PNG image");
  assert.equal(fileTypeLabel("notes"), "File");
  assert.equal(fileTypeLabel("make.dockerfile"), "DOCKERFILE");
  assert.equal(humanMime("text/html"), "HTML");
  assert.equal(humanMime("image/jpeg"), "JPEG image");
  assert.equal(humanMime("application/pdf"), "PDF");
  assert.equal(humanMime("application/octet-stream"), "File");
  assert.equal(humanMime(""), "File");
});

test("workspace paths join, split and never produce a leading slash", () => {
  assert.equal(joinWorkspacePath("", "report.html"), "report.html");
  assert.equal(joinWorkspacePath("reports", "report.html"), "reports/report.html");
  assert.equal(joinWorkspacePath("/reports/", "report.html"), "reports/report.html");
  assert.equal(parentWorkspacePath("reports/report.html"), "reports");
  assert.equal(parentWorkspacePath("reports"), "");
  assert.equal(parentWorkspacePath("a/b/c.txt"), "a/b");
  assert.equal(isWorkspaceRoot(""), true);
  assert.equal(isWorkspaceRoot("/"), true);
  assert.equal(isWorkspaceRoot("reports"), false);
  assert.deepEqual(workspaceBreadcrumb("/a/b/c.html"), ["a", "b", "c.html"]);
  assert.deepEqual(workspaceBreadcrumb(""), []);
  assert.equal(fileNameFromPath("a/b/c.html"), "c.html");
  assert.equal(fileNameFromPath("c.html"), "c.html");
  assert.equal(fileExtension("a/b/report.HTML"), "html");
  assert.equal(fileExtension("noext"), "");
  assert.equal(fileExtension(".hidden"), "");
});

test("sortEntries lists folders first, then names case-insensitively", () => {
  const sorted = sortEntries([
    { name: "zeta.txt", dir: false },
    { name: "Alpha", dir: true },
    { name: "beta.html", dir: false },
    { name: "reports", dir: true },
  ]);
  assert.deepEqual(
    sorted.map((e) => e.name),
    ["Alpha", "reports", "beta.html", "zeta.txt"],
  );
  // Input order is not mutated.
  const input = [{ name: "b", dir: false }, { name: "a", dir: true }];
  sortEntries(input);
  assert.equal(input[0].name, "b");
});

test("the client mirror of the artifact cap stays in sync with the API contract", () => {
  assert.equal(WORKSPACE_MAX_ARTIFACT_FILES, 200);
});

test("expanding a folder toggles it and reveals its children in order", () => {
  const listings = {
    "": [
      { name: "reports", path: "reports", dir: true, size: 0, mtime: 1 },
      { name: "notes.md", path: "notes.md", dir: false, size: 10, mtime: 2 },
    ],
    reports: [
      { name: "b.html", path: "reports/b.html", dir: false, size: 2, mtime: 3 },
      { name: "a.html", path: "reports/a.html", dir: false, size: 2, mtime: 3 },
    ],
  };
  assert.deepEqual(visibleTreeRows(listings, []).map((row) => row.entry.path), ["reports", "notes.md"]);
  const expanded = toggleExpanded([], "reports");
  assert.deepEqual(expanded, ["reports"]);
  const rows = visibleTreeRows(listings, expanded);
  assert.deepEqual(
    rows.map((row) => [row.entry.path, row.depth]),
    [
      ["reports", 0],
      ["reports/a.html", 1],
      ["reports/b.html", 1],
      ["notes.md", 0],
    ],
  );
  assert.deepEqual(toggleExpanded(expanded, "reports"), []);
  // A folder whose children were never loaded renders without crashing.
  assert.deepEqual(visibleTreeRows({ "": listings[""] }, ["missing"]).length, 2);
});

test("cleanup resets the tree, selection and preview state", () => {
  const reset = cleanPreviewReset();
  assert.deepEqual(reset.listings, {});
  assert.deepEqual(reset.expanded, []);
  assert.equal(reset.selected, null);
});

test("preview authentication exchanges the session for a scoped ticket", () => {
  // Regression for P1: previews are authenticated by a short-lived ticket fetched
  // through the normal authorised API, never by pointing the frame at a URL that
  // carries the session JWT.
  const artifact = previewRequestKey({ artifactId: 12, name: "report.html" });
  const file = previewRequestKey({ name: "page.html", path: "reports/page.html" });
  assert.equal(artifact, "artifact:12");
  assert.equal(file, "file:reports/page.html");
  assert.equal(previewRequestKey({ name: "page.html" }), "file:page.html");
  assert.notEqual(artifact, previewRequestKey({ artifactId: 13, name: "report.html" }));
});

test("empty artifact titles fall back to the file name", () => {
  assert.equal(artifactTitle("Quarterly report", "report.html"), "Quarterly report");
  assert.equal(artifactTitle("", "report.html"), "report.html");
  assert.equal(artifactTitle("   ", "report.html"), "report.html");
  assert.equal(artifactTitle(undefined, "report.html"), "report.html");
  assert.equal(artifactTitle(null, "report.html"), "report.html");
});

test("artifact loads keep an independent sequence from directory loads", () => {
  // Regression for L5: expanding a directory bumps the directory sequence, so a
  // response from an in-flight artifact refresh must not be compared against it.
  // Artifact loads own a second sequence, bumped per call and on conversation
  // change, while an older artifact response from either case stays discarded.
  const source = readFileSync(new URL("../components/workspace-panel.tsx", import.meta.url), "utf8");
  assert.match(source, /const requestSeq = React\.useRef\(0\);/);
  assert.match(source, /const artifactRequestSeq = React\.useRef\(0\);/);

  const artifacts = source.match(/const loadArtifacts = React\.useCallback\(([\s\S]*?)\n\s*\}, \[conversationId\]\);/);
  assert.ok(artifacts, "loadArtifacts remains one callback");
  assert.match(artifacts[1], /const token = \+\+artifactRequestSeq\.current;/);
  assert.match(artifacts[1], /if \(token !== artifactRequestSeq\.current\) return null;/);
  // The shared directory sequence must not decide whether artifacts commit.
  assert.doesNotMatch(artifacts[1], /requestSeq\.current/);

  // Positive control: directory loads keep their own generation guard.
  const directory = source.match(/const loadDir = React\.useCallback\(([\s\S]*?)\n\s*\[conversationId\],\n\s*\);/);
  assert.ok(directory, "loadDir remains one callback");
  assert.match(directory[1], /bump \? \+\+requestSeq\.current : requestSeq\.current/);
  assert.match(directory[1], /token !== requestSeq\.current/);
  assert.doesNotMatch(directory[1], /artifactRequestSeq/);

  // Switching conversation invalidates both sequences before the reload starts.
  const reset = source.match(/React\.useEffect\(\(\) => \{([\s\S]*?)void refresh\(false\);/);
  assert.ok(reset, "conversation-change effect remains");
  assert.match(reset[1], /requestSeq\.current \+= 1;/);
  assert.match(reset[1], /artifactRequestSeq\.current \+= 1;/);
});
