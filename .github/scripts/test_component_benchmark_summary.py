import unittest

from component_benchmark_summary import EXPECTED_CASES, parse_samples, render


def row(name, metrics="20 ns/op 10 B/op 2 allocs/op"):
    return f"Benchmark{name}-4    100    {metrics}"


class BenchmarkSummaryTests(unittest.TestCase):
    def test_arbitrary_units_and_order(self):
        rows = [
            row("Sample", "20 ns/op 10 B/op 2 allocs/op 16 MB/s 1.2e+3 events/s"),
            row("Other"),
            row("Sample", "5 B/op 3 allocs/op 2.0e3 events/s 40 ns/op 18 MB/s"),
            row("Other", "40 ns/op 20 B/op 4 allocs/op"),
        ]
        summary = render(parse_samples(rows, 2, ("Sample", "Other")), "abc", 2)
        self.assertIn("| ns/op | B/op | allocs/op | MB/s | events/s |", summary)
        self.assertIn("| Sample | 30 | 7.5 | 2.5 | 17 | 1,600 |", summary)
        self.assertIn("| Other | 30 | 15 | 3 | — | — |", summary)

    def test_real_expected_case_set(self):
        rows = [row(case, "20 ns/op 10 B/op 2 allocs/op 15 MB/s 4 commits/op 1000 logs/s")
                if case.startswith("AdaptiveFollow/") else
                row(case, "20 ns/op 10 B/op 2 allocs/op 15 MB/s")
                if case.startswith("ParserTrials/") else row(case)
                for case in EXPECTED_CASES]
        samples = parse_samples(rows * 3, 3)
        self.assertEqual(len(samples), 18)
        self.assertIn("ParserTrials/JSON90", render(samples, "abc", 3))

    def test_missing_case(self):
        with self.assertRaisesRegex(ValueError, "Missing: 0"):
            parse_samples([row("Sample")] * 3, 3, ("Sample", "Missing"))

    def test_unexpected_case(self):
        with self.assertRaisesRegex(ValueError, "unexpected benchmark"):
            parse_samples([row("Sample"), row("Unknown")], 1, ("Sample",))

    def test_partial_or_duplicate_repetitions(self):
        for n in [0, 2, 4]:
            with self.subTest(n=n), self.assertRaisesRegex(ValueError, "expected 3 repetitions"):
                parse_samples([row("Sample")] * n, 3, ("Sample",))

    def test_required_units(self):
        with self.assertRaisesRegex(ValueError, "missing units"):
            parse_samples([row("Sample", "20 ns/op 5 B/op")], 1, ("Sample",))
        with self.assertRaisesRegex(ValueError, "MB/s"):
            parse_samples([row("ParserTrials/JSON90")], 1, ("ParserTrials/JSON90",))
        with self.assertRaisesRegex(ValueError, "commits/op"):
            parse_samples([row("AdaptiveFollow/Backlog", "20 ns/op 10 B/op 2 allocs/op 15 MB/s")], 1, ("AdaptiveFollow/Backlog",))

    def test_inconsistent_units(self):
        with self.assertRaisesRegex(ValueError, "inconsistent metric units"):
            parse_samples([row("Sample"), row("Sample", "20 ns/op 10 B/op 2 allocs/op 4 logs/s")],
                          2, ("Sample",))

    def test_duplicate_units(self):
        with self.assertRaisesRegex(ValueError, "duplicate unit"):
            parse_samples([row("Sample", "20 ns/op 10 B/op 2 allocs/op 3 ns/op")], 1, ("Sample",))

    def test_malformed_rows(self):
        for bad in ["BenchmarkSample-4 FAIL", "BenchmarkSample-4 0 20 ns/op",
                    "BenchmarkSample-4 10 20", row("Sample", "x ns/op 10 B/op 2 allocs/op"),
                    row("Sample", "nan ns/op 10 B/op 2 allocs/op"),
                    row("Sample", "inf ns/op 10 B/op 2 allocs/op"),
                    row("Sample", "-1 ns/op 10 B/op 2 allocs/op")]:
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                parse_samples([bad], 1, ("Sample",))


if __name__ == "__main__":
    unittest.main()
