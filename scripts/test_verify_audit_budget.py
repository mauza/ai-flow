import subprocess
import sys
import unittest
from pathlib import Path


class VerifyAuditBudgetTest(unittest.TestCase):
    def test_missing_go_reports_environment_blocker(self):
        repo = Path(__file__).resolve().parents[1]
        result = subprocess.run(
            [str(Path(sys.executable).absolute()), "scripts/verify_audit_budget.py"],
            cwd=repo,
            env={"PATH": ""},
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
            timeout=10,
        )

        self.assertEqual(result.returncode, 77, result.stdout)
        diagnostic = result.stdout.lower()
        for phrase in ("go is missing", "no fixture ran", "environment is the blocker"):
            with self.subTest(phrase=phrase):
                self.assertIn(phrase, diagnostic)


if __name__ == "__main__":
    unittest.main()
