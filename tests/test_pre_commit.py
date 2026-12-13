from pathlib import Path
import subprocess
import tempfile
import unittest


HOOK = Path(__file__).resolve().parents[1] / ".githooks" / "pre-commit"


class TokenCheckTest(unittest.TestCase):
    def test_staged_key_is_blocked_even_beside_an_approval_option(self):
        with tempfile.TemporaryDirectory() as directory:
            subprocess.run(["git", "init", "-q"], cwd=directory, check=True)
            marker = "s" + "k-"
            for value in (marker + "example", "embedded" + marker + "x" * 24):
                (Path(directory) / "fixture").write_text("--ask-for-approval " + value)
                subprocess.run(["git", "add", "fixture"], cwd=directory, check=True)
                result = subprocess.run(["bash", str(HOOK)], cwd=directory,
                                        capture_output=True, text=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("local/private identifiers", result.stderr)
                self.assertNotIn(value, result.stderr)
