import unittest

from slurm_jobstat.cli import expand_log_template, readable_memory, seconds


class SecondsTest(unittest.TestCase):
    def test_clock_and_days(self):
        self.assertEqual(seconds("01:02:03"), 3723.0)
        self.assertEqual(seconds("2-01:00:00"), 2 * 86400 + 3600.0)

    def test_rejects_garbage(self):
        self.assertIsNone(seconds(""))
        self.assertIsNone(seconds("N/A"))


class ReadableMemoryTest(unittest.TestCase):
    def test_units(self):
        self.assertEqual(readable_memory("1024K"), "0.00 GiB")
        self.assertEqual(readable_memory("1M"), "0.00 GiB")
        self.assertEqual(readable_memory("1024M"), "1.00 GiB")
        self.assertEqual(readable_memory("2048M"), "2.00 GiB")

    def test_empty_and_unknown(self):
        self.assertEqual(readable_memory(""), "unavailable")
        self.assertEqual(readable_memory("garbage"), "garbage")


class ExpandLogTemplateTest(unittest.TestCase):
    def test_array_tokens(self):
        fields = {"JobId": "131025", "ArrayJobId": "131025", "ArrayTaskId": "7", "JobName": "tfr"}
        path = expand_log_template("logs/slurm-%A_%a-%x.out", fields, "131025_7")
        self.assertEqual(str(path), "logs/slurm-131025_7-tfr.out")

    def test_unknown_token_and_placeholder(self):
        self.assertIsNone(expand_log_template("N/A", {}, "1"))
        self.assertIsNone(expand_log_template("logs/%N.out", {}, "1"))


if __name__ == "__main__":
    unittest.main()
