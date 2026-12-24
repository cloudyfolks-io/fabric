import os
import re
import subprocess
import tempfile
import textwrap
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parent.parent
SHA = "a" * 40
IMAGE = f"ghcr.io/cloudyfolks-io/fabric:dev-{SHA}"


class DevImageWorkflowTest(unittest.TestCase):
    def setUp(self):
        self.workflow = (ROOT / ".github/workflows/dev-image.yaml").read_text()

    def step(self, name):
        block = re.search(rf"      - name: {name}\n(?:        .*\n)*?        run: \|\n((?:          .*\n|\n)+)", self.workflow)
        self.assertIsNotNone(block, name)
        return textwrap.dedent(block[1])

    def run_step(self, name, *, on_branch=True, published=()):
        with tempfile.TemporaryDirectory() as temp:
            work = Path(temp)
            tools = {
                "git": f'[ "$1" = rev-parse ] && echo {SHA}; [ "$1" != for-each-ref ] || {{ [ -z "$ON_BRANCH" ] || echo ref; }}',
                "docker": 'echo "docker $*" >>calls\ncase "$1 $2" in "manifest inspect") grep -qxF "$3" published ;; esac',
                "make": 'echo "make $*" >>calls; [ "$2" != print-base-image ] || echo ghcr.io/cloudyfolks-io/fabric-base',
                "hack/base-image-tag.sh": "echo ci-0123",
                "hack/push-image.sh": 'echo "push $*" >>calls',
            }
            for tool, body in tools.items():
                path = work / tool
                path.parent.mkdir(exist_ok=True)
                path.write_text(f"#!/bin/sh\n{body}\n")
                path.chmod(0o755)
            (work / "VERSION").write_text("v9.9.9\n")
            (work / "published").write_text("".join(image + "\n" for image in published))
            env = {**os.environ, "PATH": f"{work}:{os.environ['PATH']}", "ON_BRANCH": "1" if on_branch else "",
                   "SHA": SHA, "IMAGE": IMAGE, "BASE": "ci-0123", "GITHUB_OUTPUT": str(work / "output"),
                   "GITHUB_STEP_SUMMARY": str(work / "summary")}
            result = subprocess.run(["bash", "-e", "-o", "pipefail", "-c", self.step(name)], cwd=work, env=env,
                                    capture_output=True, text=True)
            read = lambda file: (work / file).read_text() if (work / file).exists() else ""
            return result, read("calls"), read("output"), read("summary")

    def test_only_a_person_starts_it_and_only_the_job_may_write_packages(self):
        triggers = self.workflow.split("\non:\n", 1)[1].split("\npermissions:\n", 1)[0]
        self.assertEqual(re.findall(r"^  (\S+):", triggers, re.MULTILINE), ["workflow_dispatch"])
        self.assertIn("\npermissions:\n  contents: read\n\n", self.workflow)
        self.assertEqual(self.workflow.count("packages: write"), 1)
        self.assertNotRegex(self.workflow.split("\njobs:\n", 1)[1], r"run: .*\$\{\{ *inputs")

    def test_the_token_reaches_the_job_after_the_build(self):
        self.assertLess(self.workflow.index("make image-fabric-amd64"), self.workflow.index("docker/login-action"))

    def test_one_commit_is_published_by_one_run_at_a_time(self):
        publish = self.workflow.split("\n  publish:\n", 1)[1]
        self.assertIn("\n    needs: resolve\n", publish)
        self.assertIn("\n    concurrency:\n      group: dev-image-${{ needs.resolve.outputs.sha }}\n"
                      "      cancel-in-progress: false\n      queue: max\n", publish)
        self.assertIn("ref: ${{ needs.resolve.outputs.sha }}\n", publish)
        self.assertIn("docker manifest inspect \"$IMAGE\"", publish)
        self.assertNotIn("steps.", publish)

    def test_a_commit_outside_the_branches_and_tags_is_refused(self):
        result, _, output, _ = self.run_step("Check the commit", on_branch=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(output, "")

    def test_the_base_image_is_the_one_of_this_source(self):
        result, _, output, _ = self.run_step("Check the commit", published=["ghcr.io/cloudyfolks-io/fabric-base:ci-0123"])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output, f"sha={SHA}\nbase=ci-0123\n")
        result, _, _, _ = self.run_step("Check the commit")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("base-image.yaml", result.stdout)

    def test_the_build_names_the_commit_and_the_base_image(self):
        result, calls, _, _ = self.run_step("Build the image")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(f"make image-fabric-amd64 BASE_VERSION_TAG=ci-0123 IMAGE_REVISION={SHA} IMAGE_REF_NAME=dev-{SHA}\n",
                      calls)
        self.assertIn(f"docker tag ghcr.io/cloudyfolks-io/fabric:v9.9.9 {IMAGE}\n", calls)

    def test_a_pushed_image_is_not_replaced(self):
        result, calls, _, summary = self.run_step("Push the image")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(f"push {IMAGE}\n", calls)
        self.assertIn(f"hack/use-fabric.sh {SHA}", summary)
        result, calls, _, _ = self.run_step("Push the image", published=[IMAGE])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotIn("push ", calls)


if __name__ == "__main__":
    unittest.main()
