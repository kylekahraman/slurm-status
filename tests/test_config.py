import json
import tempfile
import unittest
from pathlib import Path

from slurm_jobstat.cli import fallback_logs
from slurm_jobstat.config import load_config, log_search_dirs


class FallbackLogsTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self.tmp.name)
        for name in ("slurm-131025.out", "slurm-1310250.out", "131025_1.out",
                     "131025_10.out", "131025_1.err", "notes.txt"):
            (self.dir / name).write_text("line\n")

    def tearDown(self):
        self.tmp.cleanup()

    def test_exact_task_match(self):
        names = [path.name for path in fallback_logs("131025_1", [self.dir])]
        self.assertEqual(sorted(names), ["131025_1.err", "131025_1.out"])

    def test_parent_id_excludes_longer_ids(self):
        names = sorted(path.name for path in fallback_logs("131025", [self.dir]))
        self.assertEqual(names, ["131025_1.err", "131025_1.out", "131025_10.out", "slurm-131025.out"])


class LoadConfigTest(unittest.TestCase):
    def test_missing_file_without_project(self):
        with tempfile.TemporaryDirectory() as tmp:
            config = load_config(path=Path(tmp) / "absent.json")
        self.assertIsNone(config.project)
        self.assertEqual(log_search_dirs(config), [])

    def test_defaults_when_project_set(self):
        with tempfile.TemporaryDirectory() as tmp:
            config = load_config(path=Path(tmp) / "absent.json", project=tmp)
        self.assertEqual([str(entry) for entry in config.log_dirs], ["cluster/slurm/logs", "cluster/logs"])

    def test_log_dirs_and_glob(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "logs").mkdir()
            (root / "data/sub/derivatives/a/logs").mkdir(parents=True)
            config_file = root / "config.json"
            config_file.write_text(json.dumps({
                "project": tmp,
                "log_dirs": ["logs", "data/*/derivatives/*/logs"],
            }))
            config = load_config(path=config_file)
            found = log_search_dirs(config)
        self.assertEqual([path.name for path in found], ["logs", "logs"])

    def test_bad_json_is_ignored(self):
        with tempfile.TemporaryDirectory() as tmp:
            config_file = Path(tmp) / "config.json"
            config_file.write_text("{not json")
            config = load_config(path=config_file)
        self.assertIsNone(config.project)


if __name__ == "__main__":
    unittest.main()
