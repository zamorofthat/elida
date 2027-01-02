import threading
import unittest
from io import BytesIO
from unittest.mock import patch
from types import SimpleNamespace

import kv_bench as kv


class TestKV(unittest.TestCase):
    def test_completion_includes_close(self):
        class Stream(BytesIO):
            headers = {}

            def __exit__(self, *args):
                clock[0] = 9_000_000
                return super().__exit__(*args)

            def __next__(self):
                clock[0] += 1_000_000
                return super().__next__()

        clock = [1_000_000]
        stream = Stream(b'data: {"choices":[{"delta":{"role":"assistant"}}]}\n'
                        b'data: {"choices":[{"delta":{"content":"hello"}}]}\n'
                        b'data: {"choices":[{"delta":{"content":"!"}}]}\n'
                        b'data: {"usage":{"prompt_tokens":8,"prompt_tokens_details":{"cached_tokens":2}}}\n'
                        b'data: [DONE]\n')
        with patch.object(kv.time, "monotonic_ns", lambda: clock[0]), \
                patch.object(kv._worker, "opener", create=True) as opener:
            opener.open.return_value = stream
            row = kv.send_prepared(kv.prepare("http://localhost", None, "s", {}), origin_ns=0)
        self.assertEqual(row["send_ns"], 1_000_000)
        self.assertEqual(row["first_text_ns"], 3_000_000)
        self.assertEqual(row["done_ns"], 9_000_000)
        self.assertEqual(row["ttft_ms"], 2.0)
        self.assertEqual(row["cached_prompt_tokens"], 2)

    def test_client_setup_excluded_from_throughput(self):
        clock = [0]

        def build(handler):
            clock[0] += 10
            return object()

        def play(item):
            clock[0] += 1
            return item

        with patch.object(kv.urllib.request, "build_opener", build), \
                patch.object(kv.time, "monotonic", lambda: clock[0]):
            runs, elapsed = kv.timed_replay(["a", "b"], 1, play)
        self.assertEqual(runs, [(0, "a"), (1, "b")])
        self.assertEqual(elapsed, 2)
        self.assertEqual(clock[0], 12)

    def test_worker_opener_and_request_boundaries(self):
        barrier = threading.Barrier(2, timeout=5)
        clients = []

        class Client:
            def __init__(self, handler):
                self.handler = handler
                self.requests = []
                clients.append(self)

            def open(self, req, timeout):
                self.requests.append(req)
                resp = BytesIO(b'data: {"choices":[{"delta":{"content":"OK"}}]}\n\ndata: [DONE]\n')
                resp.headers = {"X-Elida-Serving-Backend": "a"}
                return resp

        def play(item):
            barrier.wait()
            first = kv.send("http://localhost", "secret", "one", {}, "a")
            second = kv.send("http://localhost", None, "two", {})
            return first, second

        with patch.object(kv.urllib.request, "build_opener", Client):
            runs, _ = kv.timed_replay([[], []], 2, play)
        self.assertEqual(len(clients), 2)
        for client in clients:
            self.assertIsNone(client.handler().redirect_request())
            first, second = client.requests
            self.assertEqual(first.get_header("X-elida-api-key"), "secret")
            self.assertEqual(first.get_header("X-backend"), "a")
            self.assertIsNone(second.get_header("X-elida-api-key"))
            self.assertIsNone(second.get_header("X-backend"))
            self.assertEqual(second.get_header("X-session-id"), "two")
        self.assertTrue(all("ttft_ms" in row for run in runs for row in run))

    def stream(self, data):
        resp = BytesIO(data)
        resp.headers = {}
        with patch.object(kv._worker, "opener", create=True) as opener:
            opener.open.return_value = resp
            return kv.send("http://localhost", None, "one", {})

    def test_partial_response_is_not_a_timing_sample(self):
        data = (b'data: {"choices":[{"delta":{"content":"OK"}}]}\n'
                b'data: {"usage":{"prompt_tokens":8,"prompt_tokens_details":{"cached_tokens":2}}}\n')
        with self.assertRaisesRegex(RuntimeError, "incomplete"):
            self.stream(data)
        self.assertEqual(self.stream(data + b"data: [DONE]\n")["cached_prompt_tokens"], 2)

    def test_invalid_usage_cannot_prove_isolation(self):
        for prompt, cached in [(b"true", b"0"), (b"8", b"false"), (b"0", b"0"), (b"8", b"9")]:
            data = (b'data: {"usage":{"prompt_tokens":%s,"prompt_tokens_details":{"cached_tokens":%s}}}\n'
                    b'data: [DONE]\n') % (prompt, cached)
            self.assertNotIn("cached_prompt_tokens", self.stream(data))
        for value in [False, -1, "0", 0.0]:
            self.assertEqual(kv.verdict([0, 8, value, 8]), "inconclusive")

    def test_mixed(self):
        stats = kv.summarize([
            {"route_reason": "session", "ttft_ms": 10, "prompt_tokens": 10, "cached_prompt_tokens": 5},
            {"route_reason": "prefix", "ttft_ms": 20, "prompt_tokens": 20, "cached_prompt_tokens": 0},
            {"route_reason": "session", "ttft_ms": 30, "prompt_tokens": 999},
        ])
        self.assertEqual(stats["reported"], 2)
        self.assertEqual(stats["token_hit_ratio"], 5 / 30)
        self.assertEqual(stats["affinity_accuracy"], .5)
        self.assertEqual(stats["uncached_tokens"], 25)
        self.assertEqual(stats["p95_ms"], 30)
        self.assertIsNone(kv.summarize([])["uncached_tokens"])

    @patch.dict("os.environ", KV_KEY_A="one", KV_KEY_B="two")
    def test_isolate_requires_same_confirmed_replica(self):
        args = SimpleNamespace(backend=["a"], url="mock", model="mock")
        for names, expected in [(["a"] * 4, 0), (["a", "a", "b", "b"], 1), ([None] * 4, 1)]:
            rows = [dict(backend=name, cached_prompt_tokens=count)
                    for name, count in zip(names, [0, 100, 0, 100])]
            with patch.object(kv, "send", side_effect=rows):
                self.assertEqual(kv.isolate(args), expected)

    def test_isolation(self):
        self.assertEqual(kv.verdict([0, 500, 0, 500]), "pass")
        self.assertEqual(kv.verdict([0, 500, 2, 500]), "fail")
        self.assertEqual(kv.verdict([0, 0, 0, 0]), "inconclusive")
        self.assertEqual(kv.verdict([None, 500, None, 500]), "inconclusive")


if __name__ == "__main__":
    unittest.main()
