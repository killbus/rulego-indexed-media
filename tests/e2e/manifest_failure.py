#!/usr/bin/env python3
"""Bounded, sanitized evidence for the existing first-manifest request."""

import hashlib
import json
from pathlib import Path
import re
import sys

from track_modes import failure_summary

LIMIT = 65536
REASONS = frozenset(("atomic_cache_required", "atomic_cache_unavailable"))
# These identities come from the shipped initial-manifest routes and failure
# edges. Never report an arbitrary chain/node extracted from an error string.
CHAINS = ("youtube-indexed-hls", "youtube-indexed-audio-hls")
NODES = ("manifest-request", "manifest-cache-switch", "cached-parent-switch",
         "cached-manifest-response", "manifest-response", "shared-cold-work",
         "work-entry", "public-error-sanitize", "request-error")


def error_fields(value, depth=0):
    if isinstance(value, str):
        yield value
    elif isinstance(value, dict) and depth < 3:
        for key in ("message", "error", "reason", "errorMsg"):
            if key in value:
                yield from error_fields(value[key], depth + 1)


def error_identity(text):
    # DefaultRuleContext.wrapEndErr uses exactly this prefix. A substring or
    # URL containing the same words is not an owner identity.
    for chain in CHAINS:
        for node in NODES:
            prefix = f"chain={chain} node={node}: "
            if text.startswith(prefix):
                return chain, node, text[len(prefix):]
    return "unknown", "unknown", text


def known_reason(text):
    # Goja Exception.Error adds only its first stack frame. The shipped script
    # is compiled with an empty filename (<eval>); do not accept arbitrary
    # stack text, URLs or an error token embedded in another message.
    suffix = r"(?: at (?:ensureAtomicCache|Transform) \(<eval>:[0-9]+:[0-9]+\([0-9]+\)\))?"
    return next((reason for reason in REASONS if text == reason or
                 re.fullmatch(r"Error: " + reason + suffix, text)), None)


def payload_observation(payload, complete):
    result = dict(completeJson=False, bodyType="truncated", equalHalves=False,
                  errorChain="unknown", errorNode="unknown", graphReason="unclassified")
    if not complete:
        return result
    try:
        value = json.loads(payload)
    except (ValueError, UnicodeError):
        value = None
        result["bodyType"] = "text"
    else:
        result["completeJson"] = True
        result["bodyType"] = ("object" if isinstance(value, dict) else "array" if isinstance(value, list)
                              else "string" if isinstance(value, str) else "null" if value is None
                              else "boolean" if isinstance(value, bool) else "number")
    # metadataToHeaders and responseToBody both write err.Error() on Failure.
    # Inspect one copy only after proving complete, nonempty, equal halves;
    # retain the original full-body hash in record().
    half = len(payload) // 2
    result["equalHalves"] = bool(half and len(payload) % 2 == 0 and payload[:half] == payload[half:])
    selected = payload[:half] if result["equalHalves"] else payload
    try:
        value = json.loads(selected)
    except (ValueError, UnicodeError):
        try:
            text = selected.decode("utf-8").strip()
        except UnicodeError:
            return result
        chain, _, _ = error_identity(text)
        texts = [text] if result["equalHalves"] or chain != "unknown" or text in REASONS else []
    else:
        # Top-level JSON strings remain exact-reason-only, as before.
        texts = [value] if isinstance(value, str) and value in REASONS else ([] if isinstance(value, str) else list(error_fields(value)))
    reasons, identities = set(), set()
    for text in texts:
        chain, node, inner = error_identity(text)
        if chain != "unknown":
            identities.add((chain, node))
        reason = known_reason(inner)
        if reason is not None:
            reasons.add(reason)
    if len(identities) == 1:
        result["errorChain"], result["errorNode"] = next(iter(identities))
    if len(reasons) == 1:
        result["graphReason"] = next(iter(reasons))
    return result


def graph_reason(payload, complete):
    return payload_observation(payload, complete)["graphReason"]


def record(directory, attempt, curl_exit):
    body = directory / "index.m3u8"
    try:
        size = body.stat().st_size if body.exists() else 0
        payload = b""
        if size:
            with body.open("rb") as stream:
                payload = stream.read(LIMIT)
        headers = directory / "index.headers"
        header_bytes = b""
        if headers.exists():
            with headers.open("rb") as stream:
                header_bytes = stream.read(LIMIT)
        statuses = re.findall(rb"(?m)^HTTP/[^\s]+[ \t]+([0-9]{3})(?:[ \t\r]|$)", header_bytes)
        status = int(statuses[-1]) if statuses else 0
        complete = size <= LIMIT
        summary = failure_summary(status, "unknown", "unknown", payload if complete else b"")
        summary.update(stage="initial_manifest", attempt=attempt, curlExit=curl_exit,
                       bodyBytes=size, inspectedBytes=len(payload),
                       bodySha256=hashlib.sha256(payload).hexdigest(),
                       hashScope="complete" if complete else "first_65536_bytes")
        summary.update(payload_observation(payload, complete))
        encoded = json.dumps(summary, sort_keys=True) + "\n"
        (directory / f"manifest-failure-{attempt}.json").write_text(encoded, encoding="utf-8")
        print(encoded, end="")
    finally:
        # Failed bodies can contain URLs or credentials. Never upload them as
        # a playlist; successful playlists never invoke this helper.
        body.unlink(missing_ok=True)


if __name__ == "__main__":
    directory, attempt, curl_exit = Path(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3])
    if not 1 <= attempt <= 4 or not 1 <= curl_exit <= 255:
        raise SystemExit("invalid manifest diagnostic arguments")
    record(directory, attempt, curl_exit)
