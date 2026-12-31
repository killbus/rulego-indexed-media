"""Private owner tracing: attribution, fail-closed parsing and cleanup."""

from contextlib import redirect_stdout
import io
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import owner_error_trace as trace


def event(node="manifest-request", error="Error: atomic_cache_required at ensureAtomicCache (<eval>:8:97(14))",
          msg_id="private-message-id", ts=150, **extra):
    value = dict(chainId=trace.CHAIN, nodeId=node, flowType="OUT", relationType="Failure",
                 err=error, ts=ts, msgId=msg_id,
                 msg=dict(ts=120, metadata={"Authorization": "private-token"},
                          data="https://private-source/?signature=private-signature"))
    value.update(extra)
    return value


def page(items, total=None):
    return json.dumps(dict(page=1, size=trace.PAGE_SIZE, total=len(items) if total is None else total,
                           items=items)).encode()


def sanitizer_event(**extra):
    return event(node="public-error-sanitize", flowType="IN", err="", ts=151,
                 msg=dict(ts=120, metadata=dict(errorMsg=event()["err"], secret="private-token")), **extra)


class OwnerErrorTraceTests(unittest.TestCase):
    def test_native_error_identifies_owner_without_private_message(self):
        result = trace.decode_page(page([event()]), "manifest-request", 100, 200)
        self.assertEqual(result["state"], "observed")
        self.assertEqual(result["records"][0]["error"]["reason"], "atomic_cache_required")
        encoded = json.dumps(result)
        for private in ("private-message-id", "private-token", "private-source", "private-signature", "<eval>"):
            self.assertNotIn(private, encoded)

    def test_wrong_chain_node_time_or_relation_does_not_attribute(self):
        items = [event(chainId="private-chain"), event(nodeId="private-node"),
                 event(ts=99), event(ts=201), event(ts=True), event(flowType="IN"),
                 event(relationType="Success"), event(msgId="")]
        result = trace.decode_page(page(items), "manifest-request", 100, 200)
        self.assertEqual(result["state"], "no_matching_records")
        self.assertEqual(result["records"], [])

    def test_unknown_or_truncated_envelope_is_explicit(self):
        for payload, state in ((b'{"items":', "invalid_json"),
                               (json.dumps(dict(items=[], total=0)).encode(), "unknown_envelope"),
                               (page([None]), "unknown_envelope")):
            self.assertEqual(trace.decode_page(payload, "manifest-request", 100, 200)["state"], state)
        self.assertTrue(trace.decode_page(page([event()] * 8, 9), "manifest-request", 100, 200)["pageTruncated"])

    def test_untrusted_error_text_only_produces_hash_and_unknown_reason(self):
        text = "https://private-source/?token=atomic_cache_required"
        result = trace.text_identity(text)
        self.assertEqual(result["reason"], "unclassified")
        self.assertNotIn(text, json.dumps(result))
        result = trace.text_identity("x" * (trace.ERROR_LIMIT + 1))
        self.assertEqual(result["hashScope"], "first_4096_bytes")
        self.assertEqual(result["bytes"], trace.ERROR_LIMIT + 1)

    def test_sanitizer_input_preserves_original_error_identity(self):
        item = sanitizer_event()
        result = trace.decode_page(page([item]), "public-error-sanitize", 100, 200)
        self.assertEqual(result["records"][0]["source"], "sanitizer_input")
        self.assertEqual(result["records"][0]["error"], trace.text_identity(event()["err"]))

    def run_record(self, responses):
        def fetch(_url, node, remaining):
            self.assertGreater(remaining, 0)
            response = responses.get(node, page([]))
            return response if isinstance(response, tuple) else (dict(state="fetched"), response)
        with tempfile.TemporaryDirectory() as directory, patch.object(trace, "fetch_page", side_effect=fetch), \
                patch.object(trace.time, "time_ns", return_value=200000000), redirect_stdout(io.StringIO()) as stdout:
            result = trace.record(Path(directory), "http://127.0.0.1:9090", 1, 100)
            self.assertEqual(json.loads((Path(directory) / "manifest-owner-trace-1.json").read_text()), result)
            self.assertEqual(json.loads(stdout.getvalue()), result)
            self.assertEqual([p.name for p in Path(directory).iterdir()], ["manifest-owner-trace-1.json"])
            for private in ("private-message-id", "private-token", "private-source", "private-signature", "<eval>"):
                self.assertNotIn(private, stdout.getvalue())
            return result

    def test_record_matches_error_at_original_node_and_sanitizer(self):
        sanitizer = sanitizer_event()
        result = self.run_record({"manifest-request": page([event()]),
                                  "public-error-sanitize": page([sanitizer])})
        self.assertEqual(result["original"]["node"], "manifest-request")
        self.assertTrue(result["sanitizerHashMatches"])
        self.assertEqual(result["state"], "observed")
        self.assertTrue(result["pagesComplete"])

    def test_partial_pages_cannot_establish_original(self):
        observations = {"manifest-request": page([event()]),
                        "public-error-sanitize": page([sanitizer_event()])}
        for response in ((dict(state="timeout"), b""),
                         (dict(state="fetch_failed"), b"private-token"),
                         (dict(state="collector_unavailable"), b""),
                         b"{", page([None]), page([event(node="shared-cold-work")] * 8, 9)):
            result = self.run_record(dict(observations, **{"shared-cold-work": response}))
            self.assertIsNone(result["original"])
            self.assertFalse(result["pagesComplete"])
            self.assertEqual(result["state"], "ambiguous")

    def test_missing_or_mismatched_sanitizer_cannot_establish_original(self):
        for sanitizer in ([], [sanitizer_event(msg_id="another-private-id")],
                          [event(node="public-error-sanitize", flowType="IN", err="",
                                 msg=dict(ts=120, metadata=dict(errorMsg="different private error")))],
                          [sanitizer_event(), sanitizer_event()],
                          [event(node="public-error-sanitize", flowType="IN", err="",
                                 msg=dict(ts=120, metadata=dict(errorMsg="x" * 4097)))]):
            result = self.run_record({"manifest-request": page([event()]),
                                      "public-error-sanitize": page(sanitizer)})
            self.assertIsNone(result["original"])
            self.assertFalse(result["sanitizerHashMatches"])
            self.assertEqual(result["state"], "ambiguous")

    def test_late_async_callback_does_not_define_execution_order(self):
        # The sanitizer callback can be stored before the earlier owner callback.
        result = self.run_record({"manifest-request": page([event(ts=350)]),
                                  "public-error-sanitize": page([sanitizer_event()])})
        self.assertEqual(result["state"], "observed")
        self.assertGreater(result["original"]["ts"], result["requestEndMs"])
        for msg_ts in (99, 201, None, True):
            delayed = event(ts=350, msg=dict(ts=msg_ts, metadata={}))
            result = self.run_record({"manifest-request": page([delayed]),
                                      "public-error-sanitize": page([sanitizer_event()])})
            self.assertIsNone(result["original"])
            self.assertEqual(result["state"], "ambiguous")
        for callback_ts in (99, 2201):
            result = self.run_record({"manifest-request": page([event(ts=callback_ts)]),
                                      "public-error-sanitize": page([sanitizer_event()])})
            self.assertIsNone(result["original"])

    def test_inconsistent_envelope_cannot_establish_empty_page(self):
        for payload in (page([event()], 0), page([], 1), page([event()], 9),
                        json.dumps(dict(page=True, size=8, total=0, items=[])).encode(),
                        json.dumps(dict(page=1, size=8, total=1, items=None)).encode()):
            result = trace.decode_page(payload, "manifest-request", 100, 200)
            self.assertEqual(result["state"], "unknown_envelope")

    def test_multi_message_or_multi_owner_is_ambiguous(self):
        for items in ([event(), event(msg_id="another-private-id")],
                      [event(), event(ts=151)]):
            result = self.run_record({"manifest-request": page(items)})
            self.assertIsNone(result["original"])
            self.assertEqual(result["state"], "ambiguous")
            self.assertFalse(result["sanitizerHashMatches"])

    def test_absent_nodes_are_not_product_cause(self):
        result = self.run_record({})
        self.assertEqual(result["state"], "no_owner_record")
        self.assertIsNone(result["original"])
        self.assertTrue(all(p["state"] == "no_matching_records" for p in result["pages"]))
        empty = json.dumps(dict(page=1, size=trace.PAGE_SIZE, total=0, items=None)).encode()
        self.assertEqual(trace.decode_page(empty, "manifest-request", 100, 200)["state"], "no_matching_records")

    def test_fixed_nodes_match_shipped_sanitizer_failure_sources(self):
        graph = json.loads((Path(__file__).resolve().parents[2] / "examples/youtube-hls/chain.json").read_text())
        sources = {edge["fromId"] for edge in graph["metadata"]["connections"]
                   if edge["toId"] == "public-error-sanitize" and edge["type"] == "Failure"}
        self.assertEqual(set(trace.NODES), sources | {"public-error-sanitize"})

    def test_one_total_budget_no_diagnostic_retries(self):
        with tempfile.TemporaryDirectory() as directory, \
                patch.object(trace.time, "monotonic", side_effect=[0, 0.5] + [3] * 7), \
                patch.object(trace, "fetch_page", return_value=(dict(state="timeout"), b"")) as fetch, \
                redirect_stdout(io.StringIO()):
            result = trace.record(Path(directory), "http://127.0.0.1:9090", 2, 100)
        self.assertEqual(fetch.call_count, 1)
        self.assertEqual(fetch.call_args.args[2], 1.5)
        self.assertEqual([p["state"] for p in result["pages"]], ["timeout"] + ["budget_exhausted"] * 7)

    def test_curl_bounds_anonymous_file_and_closes_it(self):
        captured = []
        def run(arguments, **kwargs):
            self.assertIn("--max-filesize", arguments)
            self.assertEqual(arguments[arguments.index("--max-filesize") + 1], str(trace.LIMIT))
            self.assertEqual(kwargs["timeout"], 1.25)
            captured.append(kwargs["stdout"])
            kwargs["stdout"].write(page([event()]))
            return subprocess.CompletedProcess(arguments, 0)
        with patch.object(trace.subprocess, "run", side_effect=run):
            receipt, payload = trace.fetch_page("http://127.0.0.1:9090", "manifest-request", 1.25)
        self.assertTrue(captured[0].closed)
        self.assertEqual(receipt["state"], "fetched")
        self.assertEqual(payload, page([event()]))

    def test_timeout_closes_private_file(self):
        captured = []
        def run(arguments, **kwargs):
            captured.append(kwargs["stdout"])
            kwargs["stdout"].write(b"private-token")
            raise subprocess.TimeoutExpired(arguments, kwargs["timeout"])
        with patch.object(trace.subprocess, "run", side_effect=run):
            receipt, payload = trace.fetch_page("http://127.0.0.1:9090", "manifest-request", 0.5)
        self.assertTrue(captured[0].closed)
        self.assertEqual(receipt, dict(state="timeout"))
        self.assertEqual(payload, b"")

    def test_oversized_fetch_cannot_be_parsed_as_complete(self):
        def run(arguments, **kwargs):
            kwargs["stdout"].write(b"private-token" + b"x" * trace.LIMIT)
            return subprocess.CompletedProcess(arguments, 0)
        with patch.object(trace.subprocess, "run", side_effect=run):
            receipt, payload = trace.fetch_page("http://127.0.0.1:9090", "manifest-request", 0.5)
        self.assertEqual(receipt["state"], "fetch_failed")
        self.assertEqual(receipt["hashScope"], "first_65536_bytes")
        self.assertEqual(len(payload), trace.LIMIT)
        self.assertNotIn("private-token", json.dumps(receipt))


if __name__ == "__main__":
    unittest.main()
