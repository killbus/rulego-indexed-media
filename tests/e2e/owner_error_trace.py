#!/usr/bin/env python3
"""Read existing node debug records privately after a failed manifest request."""

import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode, urlsplit

from manifest_failure import LIMIT, known_reason

CHAIN = "youtube-indexed-hls"
# The selected host's debug store requires nodeId; an empty selector returns
# no records. These are the shipped sanitizer and its direct Failure sources.
NODES = ("public-error-sanitize", "manifest-request", "shared-cold-work",
         "manifest-cache-switch", "cached-parent-lookup", "cached-parent-switch",
         "cached-manifest-response", "manifest-response")
BUDGET = 2.0
PAGE_SIZE = 8
ERROR_LIMIT = 4096


def text_identity(text):
    encoded = text.encode("utf-8")
    complete = len(encoded) <= ERROR_LIMIT
    return dict(bytes=len(encoded), sha256=hashlib.sha256(encoded[:ERROR_LIMIT]).hexdigest(),
                hashScope="complete" if complete else "first_4096_bytes",
                reason=(known_reason(text) or "unclassified") if complete else "unclassified")


def decode_page(payload, node, start_ms, end_ms, request_end_ms=None):
    """Accept only the selected native debug envelope and fixed identities."""
    try:
        page = json.loads(payload)
    except (ValueError, UnicodeError):
        return dict(state="invalid_json", records=[])
    # Some native list encoders represent a proven empty slice as null. This
    # normalization is valid only for total=0, not an unknown nonempty envelope.
    if isinstance(page, dict) and page.get("items", []) is None and page.get("total") == 0:
        page["items"] = []
    if not (isinstance(page, dict) and type(page.get("page")) is int and page["page"] == 1 and
            type(page.get("size")) is int and page["size"] == PAGE_SIZE and type(page.get("total")) is int and
            page["total"] >= 0 and isinstance(page.get("items"), list) and
            len(page["items"]) <= PAGE_SIZE and
            len(page["items"]) == min(page["total"], PAGE_SIZE) and
            all(isinstance(item, dict) for item in page["items"])):
        return dict(state="unknown_envelope", records=[])
    records = []
    for item in page["items"]:
        ts, msg_id = item.get("ts"), item.get("msgId")
        if not (item.get("chainId") == CHAIN and item.get("nodeId") == node and
                type(ts) is int and start_ms <= ts <= end_ms and
                isinstance(msg_id, str) and 0 < len(msg_id) <= 128):
            continue
        flow = item.get("flowType")
        error, source = None, None
        if flow == "OUT" and item.get("relationType") == "Failure" and isinstance(item.get("err"), str) and item["err"]:
            error, source = item["err"], "node_error"
        elif node == "public-error-sanitize" and flow == "IN":
            msg = item.get("msg")
            metadata = msg.get("metadata") if isinstance(msg, dict) else None
            if isinstance(metadata, dict) and isinstance(metadata.get("errorMsg"), str) and metadata["errorMsg"]:
                error, source = metadata["errorMsg"], "sanitizer_input"
        if error is not None:
            msg = item.get("msg")
            msg_ts = msg.get("ts") if isinstance(msg, dict) else None
            # Selected RuleMsg.NewMsg and Copy preserve the request timestamp.
            # A prior attempt's delayed debug callback may fall in this callback
            # window, so callback time and message ID alone do not bind it.
            request_matches = (type(msg_ts) is int and start_ms <= msg_ts <=
                               (end_ms if request_end_ms is None else request_end_ms))
            records.append(dict(node=node, source=source, ts=ts,
                                requestWindowMatches=request_matches,
                                msgIdSha256=hashlib.sha256(msg_id.encode("utf-8")).hexdigest(),
                                error=text_identity(error)))
    return dict(state="observed" if records else "no_matching_records",
                total=page["total"], pageTruncated=page["total"] > PAGE_SIZE, records=records)


def fetch_page(base_url, node, remaining):
    query = urlencode(dict(chainId=CHAIN, nodeId=node, size=PAGE_SIZE, page=1))
    # Raw messages never enter a named artifact or stdout. The anonymous file
    # closes even on timeout, and curl bounds both elapsed time and body size.
    with tempfile.TemporaryFile() as output:
        try:
            result = subprocess.run(
                ["curl", "--fail", "--silent", "--max-time", str(remaining),
                 "--max-filesize", str(LIMIT),
                 base_url + "/api/v1/logs/debug?" + query],
                stdout=output, stderr=subprocess.DEVNULL, timeout=remaining)
        except subprocess.TimeoutExpired:
            return dict(state="timeout"), b""
        size = output.tell()
        output.seek(0)
        payload = output.read(LIMIT + 1)
        receipt = dict(curlExit=result.returncode, inspectedBytes=min(len(payload), LIMIT),
                       bodySha256=hashlib.sha256(payload[:LIMIT]).hexdigest(),
                       hashScope="complete" if size <= LIMIT else "first_65536_bytes")
        receipt["state"] = "fetched" if result.returncode == 0 and size <= LIMIT else "fetch_failed"
        return receipt, payload[:LIMIT]


def record(directory, base_url, attempt, start_ms):
    request_end_ms = time.time_ns() // 1000000
    window_end_ms = request_end_ms + int(BUDGET * 1000)
    deadline = time.monotonic() + BUDGET
    pages = []
    for node in NODES:
        remaining = deadline - time.monotonic()
        page = dict(node=node, state="budget_exhausted", records=[])
        if remaining > 0:
            try:
                fetched, payload = fetch_page(base_url, node, remaining)
            except OSError:
                fetched, payload = dict(state="collector_unavailable"), b""
            page.update(fetched)
            if fetched["state"] == "fetched":
                page.update(decode_page(payload, node, start_ms, window_end_ms, request_end_ms))
        pages.append(page)
    records = [item for page in pages for item in page["records"]]
    ids = {item["msgIdSha256"] for item in records}
    owners = [item for item in records if item["source"] == "node_error" and item["node"] != "public-error-sanitize"]
    sanitizer = [item for item in records if item["source"] == "sanitizer_input"]
    # Do not infer a cause from empty, partial, or multi-message observations.
    complete = all(page["state"] in ("observed", "no_matching_records") and
                   not page.get("pageTruncated", False) for page in pages)
    candidate = owners[0] if len(ids) == 1 and len(owners) == 1 else None
    matched = bool(candidate and len(sanitizer) == 1 and
                   candidate["requestWindowMatches"] and sanitizer[0]["requestWindowMatches"] and
                   sanitizer[0]["msgIdSha256"] == candidate["msgIdSha256"] and
                   sanitizer[0]["error"]["hashScope"] == candidate["error"]["hashScope"] == "complete" and
                   sanitizer[0]["error"]["sha256"] == candidate["error"]["sha256"])
    original = candidate if complete and matched else None
    # The core dispatches OnDebug asynchronously; callback timestamps do not
    # prove execution order or durations. Correlate identity and error hash.
    receipt = dict(stage="initial_manifest_owner_trace", attempt=attempt, chain=CHAIN,
                   startMs=start_ms, requestEndMs=request_end_ms, windowEndMs=window_end_ms, budgetSeconds=BUDGET,
                   state="observed" if original else "ambiguous" if records else "no_owner_record",
                   original=original, pagesComplete=complete, sanitizerHashMatches=matched, pages=pages)
    encoded = json.dumps(receipt, sort_keys=True) + "\n"
    (directory / f"manifest-owner-trace-{attempt}.json").write_text(encoded, encoding="utf-8")
    print(encoded, end="")
    return receipt


if __name__ == "__main__":
    directory, base_url = Path(sys.argv[1]), sys.argv[2]
    attempt, start_ms = int(sys.argv[3]), int(sys.argv[4])
    parsed = urlsplit(base_url)
    if not (1 <= attempt <= 4 and start_ms > 0 and parsed.scheme == "http" and
            parsed.hostname == "127.0.0.1" and parsed.port and
            not parsed.username and not parsed.password and not parsed.path and
            not parsed.query and not parsed.fragment):
        raise SystemExit("invalid owner trace arguments")
    record(directory, base_url, attempt, start_ms)
