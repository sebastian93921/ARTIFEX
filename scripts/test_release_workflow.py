#!/usr/bin/env python3
"""Structure tests for .github/workflows/release.yml.

These pin the properties the release notes depend on: the scoped extraction
step is unchanged, the image section is the only place a digest is rendered,
and both the section and the release itself require a verified publish.
"""

import importlib.util
import unittest
from pathlib import Path

HAVE_YAML = importlib.util.find_spec("yaml") is not None

REPO = Path(__file__).resolve().parents[1]
WORKFLOW = REPO / ".github" / "workflows" / "release.yml"
TEXT = WORKFLOW.read_text()


def load():
    import yaml  # imported here so the text-only tests run without PyYAML

    data = yaml.safe_load(TEXT)
    # PyYAML resolves the YAML 1.1 "on" key to True.
    return data, data.get(True) or data.get("on")


def steps(job):
    return job.get("steps", [])


def step_named(job, name):
    for step in steps(job):
        if step.get("name") == name:
            return step
    raise AssertionError(f"no step named {name!r}")


class ReleaseWorkflowTextTest(unittest.TestCase):
    def test_notes_are_extracted_with_the_unchanged_command(self):
        self.assertIn("python3 scripts/release-notes.py CHANGELOG.md > RELEASE_NOTES.md", TEXT)

    def test_image_section_is_rendered_by_the_script_only(self):
        self.assertIn("python3 scripts/release-image-notes.py", TEXT)
        # The section text must not be duplicated as inline printf in the workflow.
        self.assertNotIn("Multi-arch index digest", TEXT)

    def test_release_job_needs_the_image_job(self):
        self.assertIn("needs: image", TEXT)

    def test_release_creation_requires_a_published_image(self):
        self.assertRegex(
            TEXT,
            r"uses: softprops/action-gh-release@v2\n\s+if: needs\.image\.outputs\.published == 'true'",
        )

    def test_dry_run_builds_without_pushing(self):
        self.assertIn("push: ${{ env.PUBLISH == 'true' }}", TEXT)
        self.assertIn("PUBLISH: ${{ github.event_name != 'workflow_dispatch' || inputs.dry_run != true }}", TEXT)

    def test_both_architectures_are_requested(self):
        self.assertIn("IMAGE_PLATFORMS: linux/amd64,linux/arm64", TEXT)

    def test_index_digest_is_verified_before_it_is_advertised(self):
        self.assertIn("docker buildx imagetools inspect --raw", TEXT)
        self.assertIn('python3 scripts/check-image-digest.py "${RUNNER_TEMP}/index.json"', TEXT)


@unittest.skipUnless(HAVE_YAML, "PyYAML is not installed")
class ReleaseWorkflowStructureTest(unittest.TestCase):
    def setUp(self):
        self.data, self.on = load()
        self.image = self.data["jobs"]["image"]
        self.release = self.data["jobs"]["release"]

    def test_triggers(self):
        self.assertEqual(self.on["push"]["tags"], ["v*"])
        dispatch = self.on["workflow_dispatch"]["inputs"]
        self.assertEqual(dispatch["tag_name"]["type"], "string")
        self.assertEqual(dispatch["dry_run"]["type"], "boolean")
        self.assertFalse(dispatch["dry_run"]["default"])

    def test_image_job_publishes_the_outputs_the_notes_consume(self):
        outputs = self.image["outputs"]
        for key in ("version", "image", "digest", "reference", "tags", "published"):
            self.assertIn(key, outputs)
        self.assertEqual(outputs["published"], "${{ steps.verify.outputs.published }}")

    def test_published_is_only_set_after_the_digest_is_verified(self):
        verify = self.image["steps"][[s.get("id") for s in self.image["steps"]].index("verify")]
        self.assertEqual(verify["if"], "env.PUBLISH == 'true'")
        self.assertIn("published=true", verify["run"])
        self.assertLess(verify["run"].index("check-image-digest.py"), verify["run"].index("published=true"))

    def test_release_job_requires_the_image_job(self):
        self.assertEqual(self.release["needs"], "image")

    def test_image_section_step_is_gated_on_publish(self):
        step = step_named(self.release, "Add published image reference")
        self.assertEqual(step["if"], "needs.image.outputs.published == 'true'")
        self.assertEqual(step["env"]["DIGEST"], "${{ needs.image.outputs.digest }}")
        self.assertIn("release-image-notes.py", step["run"])
        self.assertIn('--digest "${DIGEST}"', step["run"])
        self.assertIn('--reference "${REFERENCE}"', step["run"])
        self.assertIn("refusing to write release notes", step["run"])

    def test_digest_is_checked_in_the_final_body(self):
        step = step_named(self.release, "Verify notes carry the published digest")
        self.assertEqual(step["if"], "needs.image.outputs.published == 'true'")
        self.assertIn('grep -qF "${DIGEST}" RELEASE_NOTES.md', step["run"])

    def test_dry_run_does_not_require_the_release_tag_to_exist(self):
        expected = "${{ github.event_name == 'workflow_dispatch' && inputs.dry_run == true && github.ref || inputs.tag_name || github.ref_name }}"
        for job in (self.image, self.release):
            checkout = next(step for step in steps(job) if step.get("uses") == "actions/checkout@v4")
            self.assertEqual(checkout["with"]["ref"], expected)

    def test_unpublished_runs_upload_notes_and_create_no_release(self):
        upload = step_named(self.release, "Upload notes without an image section")
        self.assertEqual(upload["if"], "needs.image.outputs.published != 'true'")
        self.assertEqual(upload["with"]["path"], "RELEASE_NOTES.md")
        gh_release = [s for s in steps(self.release) if s.get("uses") == "softprops/action-gh-release@v2"]
        self.assertEqual(len(gh_release), 1)
        self.assertEqual(gh_release[0]["if"], "needs.image.outputs.published == 'true'")

    def test_no_other_step_writes_release_notes(self):
        writers = [
            step.get("name", step.get("uses", ""))
            for step in steps(self.release)
            if "RELEASE_NOTES.md" in (step.get("run") or "") and ">>" in (step.get("run") or "")
        ]
        self.assertEqual(writers, ["Add published image reference"])


if __name__ == "__main__":
    unittest.main()
