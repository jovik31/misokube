"""Offline checks for false positives in the bidirectional traffic test."""

import importlib.util
import unittest
from pathlib import Path

SPEC = importlib.util.spec_from_file_location("paper", Path(__file__).with_name("kind-paper-performance.py"))
paper = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(paper)


class ResultsTest(unittest.TestCase):
    def test_receiving_end_and_six_flows(self):
        data = {"start": {"version": "iperf 3.18", "connected": [{"remote_host": "10.0.0.1"} for _ in range(6)]},
                "end": {"sum_received": {"seconds": 20, "bytes": 7500000000, "bits_per_second": 3e9},
                        "cpu_utilization_percent": {"host_total": 596, "remote_total": 423},
                        "sum_sent": {"bits_per_second": 4e9, "retransmits": 6}}}
        measured = paper.metrics(data, "tcp", "10.0.0.1", 20)
        self.assertEqual(measured["receiver_gbps"], 3)
        self.assertEqual(measured["sender_cpu_pct"], 596)
        self.assertEqual(measured["receiver_cpu_pct"], 423)
        self.assertEqual(measured["iperf_version"], "iperf 3.18")
        with self.assertRaises(RuntimeError):
            paper.metrics(data, "tcp", "10.0.0.2", 20)
        data["start"]["connected"].pop()
        with self.assertRaises(RuntimeError):
            paper.metrics(data, "tcp", "10.0.0.1", 20)

    def test_http_echo_validation(self):
        data = {"URL": "http://10.0.0.1:8080/", "RetCodes": {"200": 1500}, "ActualQPS": 100,
                "ActualDuration": 15000000000, "NumThreads": 4,
                "Sizes": {"Sum": 270000}, "HeaderSizes": {"Sum": 174000},
                "DurationHistogram": {"Count": 1500, "Avg": 0.0005, "Percentiles": [
                    {"Percentile": p, "Value": 0.0006} for p in (50, 95, 99)]}}
        self.assertEqual(paper.metrics(data, "http", "10.0.0.1", 15)["mean_ms"], 0.5)
        for key, bad in [("ActualDuration", 9000000), ("RetCodes", {"200": 1499, "503": 1}),
                         ("Sizes", {"Sum": 269999}), ("ActualQPS", 80), ("NumThreads", 1)]:
            with self.subTest(key=key), self.assertRaises(RuntimeError):
                paper.metrics(dict(data, **{key: bad}), "http", "10.0.0.1", 15)

    def test_missing_direction_or_duplicate_trial(self):
        row = {"path": "direct", "test": "tcp", "round": 1, "source": "east",
               "receiver_gbps": 14.5, "cpu_cores": 1, "iperf_version": "iperf 3.12",
               "sender_cpu_pct": 99, "receiver_cpu_pct": 92}
        for rows in ([row], [row, row]):
            with self.assertRaisesRegex(RuntimeError, "incomplete tcp direct"):
                paper.summarize(rows, 1)
        pair = [row, dict(row, source="west")]
        self.assertEqual(set(paper.summarize(pair, 1, direct_tcp_only=True)), {"tcp_direct"})
        with self.assertRaisesRegex(RuntimeError, "incomplete tcp cluster_ip"):
            paper.summarize(pair, 1)
        pair[1]["iperf_version"] = "iperf 3.18"
        with self.assertRaisesRegex(RuntimeError, "mixed iperf3 versions"):
            paper.summarize(pair, 1, direct_tcp_only=True)


if __name__ == "__main__":
    unittest.main()
