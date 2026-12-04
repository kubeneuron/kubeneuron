#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Exercise the module tag check in a local repository with no remote."""

import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


CHECK = Path(__file__).with_name("check-module-tags.py").resolve()
MODULE = "github.com/kubeneuron/kubeneuron"


class ModuleTagTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.repo = Path(tmp.name)
        self.env = dict(os.environ, GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1",
                        GOTOOLCHAIN="local", GOWORK="off", GOPROXY="off", GOSUMDB="off")
        self.git("init", "-q")
        self.git("config", "user.name", "Tester")
        self.git("config", "user.email", "tester@example.com")
        (self.repo / "go.mod").write_text(
            f"module {MODULE}\n\ngo 1.22\n\nrequire (\n"
            f"\t{MODULE}/pkg/cloud v0.1.0\n\t{MODULE}/pkg/accelerator v0.2.0\n)\n"
        )
        for name in ("cloud", "accelerator"):
            directory = self.repo / "pkg" / name
            directory.mkdir(parents=True)
            (directory / "go.mod").write_text(f"module {MODULE}/pkg/{name}\n\ngo 1.22\n")
            (directory / "contract.go").write_text(f"package {name}\n")
            (directory / "contract_test.go").write_text(f"package {name}\n")
        self.git("add", ".")
        self.git("commit", "-qm", "module contracts")
        self.git("tag", "pkg/cloud/v0.1.0")
        self.git("tag", "-a", "pkg/accelerator/v0.2.0", "-m", "accelerator contract")

    def git(self, *args):
        subprocess.run(["git", *args], cwd=self.repo, env=self.env, check=True,
                       capture_output=True, text=True)

    def check(self, passes, *messages):
        result = subprocess.run([sys.executable, "-I", str(CHECK)], cwd=self.repo,
                                env=self.env, stdout=subprocess.PIPE,
                                stderr=subprocess.STDOUT, text=True)
        self.assertEqual(result.returncode == 0, passes, result.stdout)
        for message in messages:
            self.assertIn(message, result.stdout, result.stdout)

    def test_equal_tree(self):
        self.check(True, "pkg/cloud/v0.1.0", "pkg/accelerator/v0.2.0", "match")

    def test_changed_source(self):
        (self.repo / "pkg/cloud/contract.go").write_text("package cloud\nconst API = 2\n")
        self.git("commit", "-qam", "change cloud source")
        self.check(False, "pkg/cloud/contract.go")

    def test_test_only_difference(self):
        (self.repo / "pkg/accelerator/contract_test.go").write_text("package accelerator_test\n")
        self.check(True, "pkg/accelerator/contract_test.go", "test-only", "informational")

    def test_replace_directive(self):
        with (self.repo / "go.mod").open("a") as mod:
            mod.write(f"\nreplace (\n\t{MODULE}/pkg/cloud v0.1.0 => ./pkg/cloud\n)\n")
        self.check(False, "replace", f"{MODULE}/pkg/cloud")

    def test_missing_tag(self):
        self.git("tag", "-d", "pkg/accelerator/v0.2.0")
        self.git("branch", "pkg/accelerator/v0.2.0")
        self.check(False, "missing tag", "pkg/accelerator/v0.2.0")

    def test_module_file_and_added_and_removed_sources(self):
        with (self.repo / "pkg/cloud/go.mod").open("a") as mod:
            mod.write("\n// contract revision\n")
        (self.repo / "pkg/accelerator/contract.go").unlink()
        (self.repo / "pkg/accelerator/probe.go").write_text("package accelerator\n")
        self.check(False, "pkg/cloud/go.mod", "pkg/accelerator/contract.go",
                   "pkg/accelerator/probe.go")


if __name__ == "__main__":
    unittest.main()
