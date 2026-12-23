#!/usr/bin/env python3
"""Isolated regression tests: python3 hack/test-patch-bundle-dockerfile.py.

Covers the consolidated bundle.Dockerfile generation (hack/patch-bundle-dockerfile.sh)
and the operator-image substitution the generated Dockerfile performs at build time.
No container runtime is required: the substitution RUN block is extracted from the
generated Dockerfile and executed in a shell against a throwaway bundle tree.
"""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).with_name("patch-bundle-dockerfile.sh")
DIGEST = "registry.redhat.io/vcf-migration-operator-tech-preview/vcf-migration-rhel9-operator@sha256:" + "a" * 64
ORIGINAL_IMG = "registry.ci.openshift.org/origin/vcf-migration-operator:latest"

# The builder stage lives verbatim in bundle.Dockerfile and is preserved across
# `make bundle`. It carries the Konflux-maintained ARG IMG digest.
BUILDER_STAGE = f"""FROM registry.access.redhat.com/ubi9/go-toolset:latest as builder
ARG IMG={DIGEST}
ARG ORIGINAL_IMG={ORIGINAL_IMG}
WORKDIR /code
COPY ./ ./

# Fail fast if IMG was not overridden from its placeholder default.
RUN echo "${{IMG}}" | grep -q "@sha256:placeholder" && \\
    {{ echo "ERROR: IMG contains placeholder digest; override IMG with a valid image reference."; exit 1; }} || true

# Replace the bundle image in the repository with the one specified by the IMG build argument.
RUN cp -r bundle /tmp/bundle && \\
    find /tmp/bundle -type f -exec sed -i "s|${{ORIGINAL_IMG}}|${{IMG}}|g" {{}} \\+ && \\
    if [ "${{IMG}}" != "${{ORIGINAL_IMG}}" ] && grep -rq -- "${{ORIGINAL_IMG}}" /tmp/bundle/; then \\
        echo "ERROR: image reference ${{ORIGINAL_IMG}} still present after substitution"; exit 1; \\
    fi && \\
    if ! grep -rq -- "${{IMG}}" /tmp/bundle/; then \\
        echo "ERROR: expected image reference ${{IMG}} not found after substitution"; exit 1; \\
    fi && \\
    echo "Image references replaced\""""

# The FROM scratch stage operator-sdk regenerates on every `make bundle`.
SCRATCH_STAGE = """FROM scratch

# Core bundle labels.
LABEL operators.operatorframework.io.bundle.mediatype.v1=registry+v1
LABEL operators.operatorframework.io.bundle.package.v1=vcf-migration-operator
LABEL operators.operatorframework.io.bundle.channels.v1=dev-preview

# Labels for testing.
LABEL operators.operatorframework.io.test.mediatype.v1=scorecard+v1
LABEL operators.operatorframework.io.test.config.v1=tests/scorecard/

# Copy files to locations specified by labels.
COPY bundle/manifests /manifests/
COPY bundle/metadata /metadata/
COPY bundle/tests/scorecard /tests/scorecard/
"""


class PatchBundleDockerfileTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.dockerfile = self.root / "bundle.Dockerfile"

    def run_patch(self, source=None, version="0.1.0"):
        env = dict(os.environ, VERSION=version)
        args = ["bash", str(SCRIPT)]
        if source is not None:
            args.append(source)
        return subprocess.run(args, cwd=self.root, env=env, capture_output=True, text=True)

    def regenerate(self, version="0.1.0"):
        """Simulate `make bundle`: snapshot, operator-sdk overwrite, then patch."""
        snapshot = self.root / "snapshot.Dockerfile"
        snapshot.write_text(self.dockerfile.read_text())
        self.dockerfile.write_text(SCRATCH_STAGE)
        return self.run_patch(source=str(snapshot), version=version)

    # --- generation ---------------------------------------------------------

    def test_make_bundle_flow_produces_consolidated_dockerfile(self):
        # Previously-committed consolidated Dockerfile supplies the builder stage.
        self.dockerfile.write_text(BUILDER_STAGE + "\n\n" + SCRATCH_STAGE)
        result = self.regenerate()
        self.assertEqual(result.returncode, 0, result.stderr)
        text = self.dockerfile.read_text()
        self.assertIn("FROM registry.access.redhat.com/ubi9/go-toolset:latest as builder", text)
        self.assertIn(f"ARG IMG={DIGEST}", text)
        self.assertIn("COPY --from=builder --chown=1001:0 /tmp/bundle/manifests /manifests/", text)
        self.assertIn("COPY --from=builder --chown=1001:0 /tmp/bundle/tests/scorecard /tests/scorecard/", text)
        self.assertIn("USER 1001:0", text)
        self.assertIn('LABEL release="0.1.0"', text)
        self.assertIn('LABEL cpe="cpe:/a:redhat:vcf_migration_operator:0.1::el9"', text)
        self.assertIn("LABEL operators.operatorframework.io.bundle.package.v1=vcf-migration-operator", text)

    def test_builder_stage_preserved_across_regeneration(self):
        # A base-image bump in the committed builder stage must survive `make bundle`.
        bumped = BUILDER_STAGE.replace("go-toolset:latest", "go-toolset:9.6-123")
        self.dockerfile.write_text(bumped + "\n\n" + SCRATCH_STAGE)
        self.assertEqual(self.regenerate().returncode, 0)
        self.assertIn("go-toolset:9.6-123", self.dockerfile.read_text())

    def test_direct_run_preserves_digest(self):
        # Running the script directly must not reset the nudged ARG IMG.
        self.dockerfile.write_text(BUILDER_STAGE + "\n\n" + SCRATCH_STAGE)
        self.assertEqual(self.run_patch().returncode, 0)  # bootstrap to canonical form
        self.assertEqual(self.run_patch().returncode, 0)  # run again, no source arg
        self.assertIn(f"ARG IMG={DIGEST}", self.dockerfile.read_text())

    def test_is_idempotent(self):
        self.dockerfile.write_text(BUILDER_STAGE + "\n\n" + SCRATCH_STAGE)
        self.assertEqual(self.run_patch().returncode, 0)
        first = self.dockerfile.read_text()
        self.assertEqual(self.run_patch().returncode, 0)
        self.assertEqual(self.dockerfile.read_text(), first)

    def test_version_flows_into_labels(self):
        self.dockerfile.write_text(BUILDER_STAGE + "\n\n" + SCRATCH_STAGE)
        self.assertEqual(self.run_patch(version="1.2.3").returncode, 0)
        text = self.dockerfile.read_text()
        self.assertIn('LABEL release="1.2.3"', text)
        self.assertIn('LABEL version="1.2.3"', text)
        self.assertIn('LABEL cpe="cpe:/a:redhat:vcf_migration_operator:1.2::el9"', text)

    def test_missing_builder_stage_fails(self):
        # No stage before FROM scratch, and a stage named "builder" without the AS alias.
        for preamble in ("", "FROM builder\nWORKDIR /code\n\n"):
            with self.subTest(preamble=preamble):
                self.dockerfile.write_text(preamble + SCRATCH_STAGE)
                self.assertNotEqual(self.run_patch().returncode, 0)

    def test_missing_scratch_stage_fails(self):
        snapshot = self.root / "snapshot.Dockerfile"
        snapshot.write_text(BUILDER_STAGE + "\n\nFROM scratch\n")
        self.dockerfile.write_text("FROM busybox\nRUN true\n")
        self.assertNotEqual(self.run_patch(source=str(snapshot)).returncode, 0)

    # --- substitution performed by the generated Dockerfile -----------------

    def extract_run(self, marker):
        """Return the shell body of the RUN directive following a comment marker."""
        lines = self.dockerfile.read_text().splitlines()
        index = next(i for i, line in enumerate(lines) if line.strip() == marker)
        run_line = lines[index + 1]
        self.assertTrue(run_line.startswith("RUN "), run_line)
        body = [run_line[len("RUN "):]]
        while body[-1].rstrip().endswith("\\"):
            index += 1
            body.append(lines[index + 1])
        return "\n".join(body)

    def run_shell(self, command, img, bundle_text, original=ORIGINAL_IMG):
        bundle = self.root / "bundle" / "manifests"
        bundle.mkdir(parents=True, exist_ok=True)
        (bundle / "csv.yaml").write_text(bundle_text)
        sandbox = self.root / "tmp-bundle"
        command = command.replace("/tmp/bundle", str(sandbox))
        env = dict(os.environ, IMG=img, ORIGINAL_IMG=original)
        result = subprocess.run(["sh", "-c", command], cwd=self.root,
                                env=env, capture_output=True, text=True)
        substituted = ""
        target = sandbox / "manifests" / "csv.yaml"
        if target.exists():
            substituted = target.read_text()
        return result, substituted

    def consolidated(self):
        self.dockerfile.write_text(BUILDER_STAGE + "\n\n" + SCRATCH_STAGE)
        self.assertEqual(self.run_patch().returncode, 0)

    SUBSTITUTION_MARKER = "# Replace the bundle image in the repository with the one specified by the IMG build argument."
    PLACEHOLDER_MARKER = "# Fail fast if IMG was not overridden from its placeholder default."

    def test_substitution_success(self):
        self.consolidated()
        command = self.extract_run(self.SUBSTITUTION_MARKER)
        result, substituted = self.run_shell(command, DIGEST, f"image: {ORIGINAL_IMG}\n")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(DIGEST, substituted)
        self.assertNotIn(ORIGINAL_IMG, substituted)

    def test_substitution_noop_when_image_matches_original(self):
        self.consolidated()
        command = self.extract_run(self.SUBSTITUTION_MARKER)
        result, _ = self.run_shell(command, ORIGINAL_IMG, f"image: {ORIGINAL_IMG}\n")
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_substitution_fails_when_target_image_absent(self):
        self.consolidated()
        command = self.extract_run(self.SUBSTITUTION_MARKER)
        result, _ = self.run_shell(command, DIGEST, "image: some/unrelated:image\n")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("not found after substitution", result.stderr + result.stdout)

    def test_placeholder_fail_fast(self):
        self.consolidated()
        command = self.extract_run(self.PLACEHOLDER_MARKER)
        placeholder = DIGEST.rsplit("@", 1)[0] + "@sha256:placeholder"
        env = dict(os.environ, IMG=placeholder, ORIGINAL_IMG=ORIGINAL_IMG)
        result = subprocess.run(["sh", "-c", command], env=env, capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("placeholder digest", result.stderr + result.stdout)

    def test_placeholder_fail_fast_passes_for_valid_image(self):
        self.consolidated()
        command = self.extract_run(self.PLACEHOLDER_MARKER)
        env = dict(os.environ, IMG=DIGEST, ORIGINAL_IMG=ORIGINAL_IMG)
        result = subprocess.run(["sh", "-c", command], env=env, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)


if __name__ == "__main__":
    unittest.main()
