import re
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "hack/base-image-tag.sh"
IMAGES = "dist/images/"


def sources(dockerfile):
    """The files of the build context that a Dockerfile adds to the image or its build stages."""
    for line in (ROOT / IMAGES / dockerfile).read_text().splitlines():
        match = re.match(r"(?:ADD|COPY)\s+(?!--from)(.+)$", line)
        if match:
            words = [word for word in match.group(1).split() if not word.startswith("--")]
            yield from (IMAGES + word for word in words[:-1] if not word.startswith("http"))


class BaseImageTest(unittest.TestCase):
    def tag(self, kind, root=ROOT):
        return subprocess.check_output(["bash", str(root / "hack/base-image-tag.sh"), kind], text=True).strip()

    def test_the_tag_changes_with_every_source(self):
        script = SCRIPT.read_text()
        for kind, dockerfile in (("base", "Dockerfile.base"), ("dpdk", "Dockerfile.base-dpdk")):
            self.assertRegex(self.tag(kind), r"^ci-[0-9a-f]{20}$")
            block = re.search(rf"  {kind}\)(.*?);;", script, re.S).group(1)
            paths = re.findall(r"dist/images/[\w./-]+", block)
            self.assertIn(IMAGES + dockerfile, paths)
            used = list(sources(dockerfile))
            self.assertTrue(used)
            for source in used:
                with self.subTest(kind=kind, source=source):
                    self.assertTrue(any(source == path or source.startswith(path + "/") for path in paths))

    def test_the_tag_follows_the_commit(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            git = ["git", "-c", "user.name=Test", "-c", "user.email=test@example.invalid"]
            names = subprocess.check_output(["git", "ls-files", "dist/images", "go.mod", "hack/base-image-tag.sh"], cwd=ROOT, text=True)
            for name in {*names.split(), "hack/base-image-tag.sh"}:
                (root / name).parent.mkdir(parents=True, exist_ok=True)
                (root / name).write_bytes((ROOT / name).read_bytes())

            def commit():
                subprocess.run(["git", "init", "-q"], cwd=root, check=True)
                subprocess.run(["git", "add", "-A"], cwd=root, check=True)
                subprocess.run([*git, "commit", "-qm", "x"], cwd=root, check=True)
                return self.tag("base", root), self.tag("dpdk", root)

            base, dpdk = commit()
            (root / "dist/images/start-ovs.sh").write_text("changed\n")
            self.assertEqual(commit(), (base, dpdk))
            (root / "dist/images/Dockerfile.base").write_text("changed\n")
            changed = commit()
            self.assertNotEqual(changed[0], base)
            self.assertEqual(changed[1], dpdk)

    def test_only_merged_code_publishes(self):
        workflow = (ROOT / ".github/workflows/base-image.yaml").read_text()
        triggers = workflow.split("\non:\n", 1)[1].split("\npermissions:\n", 1)[0]
        self.assertEqual(re.findall(r"^  (\w+):", triggers, re.M), ["push", "schedule", "workflow_dispatch"])
        self.assertIn("    branches:\n      - main\n      - release-*\n    paths:\n", triggers)
        self.assertNotIn("tags:", triggers)
        build = (ROOT / ".github/workflows/build-x86-image.yaml").read_text()
        self.assertEqual(re.findall(r"^\s*packages: .*$", build, re.M), ["  packages: read"])


if __name__ == "__main__":
    unittest.main()
