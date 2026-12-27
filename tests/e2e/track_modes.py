#!/usr/bin/env python3
"""CI-only real-media acceptance. Uses stdlib and the pinned FFmpeg service."""

import argparse
from contextlib import contextmanager
from fractions import Fraction
import hashlib
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import math
from pathlib import Path, PurePosixPath
from queue import Empty, Queue
import re
import struct
import subprocess
import threading
from urllib.error import HTTPError
from urllib.parse import urlsplit
from urllib.request import Request, urlopen

TS_TICK = Fraction(1, 90000)
SHIFT_SECONDS = 4
ERROR_KINDS = frozenset((
    "invalid_input", "configuration", "unsafe_path", "storage", "source_stale",
    "source_unavailable", "source_limit", "invalid_source", "revision_changed",
    "output_limit", "production_failed", "timeout", "canceled", "internal",
    "producer_canceled", "stale_generation", "not_found", "parent_unavailable",
    "storage_limit", "production_timeout",
))
# responseToBody replaces a Failure JSON body with err.Error(). Classify only
# exact, fixed messages from the indexed node; this is not a parsed kind field.
ERROR_MESSAGES = {
    "staging directory is outside the configured root": "unsafe_path",
    "invalid request": "invalid_input",
    "segment is out of range": "invalid_input",
    "source revision changed": "revision_changed",
    "indexed media owner is unavailable": "configuration",
    "indexed media operation timed out": "timeout",
    "indexed media operation was canceled": "canceled",
    "temporary video could not be created": "storage",
    "temporary audio could not be created": "storage",
    "source lease was rejected": "source_stale",
    "source range was rejected": "source_unavailable",
    "source range failed": "source_unavailable",
    "production byte limit exceeded": "output_limit",
    "remote media production failed": "production_failed",
}


def require(condition, message):
    if not condition:
        raise AssertionError(message)


def save(path, value):
    path.write_text(json.dumps(value, indent=2, default=str) + "\n", encoding="utf-8")


def failure_summary(status, node, operation, payload):
    """Keep typed failure identity, never arbitrary messages, URLs or bodies."""
    try:
        value = json.loads(payload)
    except (ValueError, UnicodeError):
        value = None
    kind = value.get("kind", value.get("failureKind")) if isinstance(value, dict) else None
    kind_source = "body"
    if not isinstance(kind, str) or kind not in ERROR_KINDS:
        message = payload.decode("utf-8", errors="replace") if isinstance(payload, bytes) else payload
        kind = ERROR_MESSAGES.get(message, "unclassified") if node == "indexed" else "unclassified"
        kind_source = "message" if kind != "unclassified" else "unclassified"
    return dict(httpStatus=status, node=node if node in ("indexed", "origin") else "unknown",
                operation=operation if operation in ("inspect", "produce", "acquire", "commit", "resolve") else "unknown",
                kind=kind, kindSource=kind_source)


class OriginProducer:
    """Hold the winning acquire traversal until its caller commits or fails."""

    def __init__(self, rulego):
        self.rulego = urlsplit(rulego)
        self.leases = Queue()
        self.callbacks = []
        self.closing = threading.Event()
        producer = self

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0"))
                if self.path != "/producer" or not 0 < length <= 65536:
                    self.send_error(400)
                    return
                lease = json.loads(self.rfile.read(length))
                gate = dict(lease=lease, release=threading.Event(), done=threading.Event())
                producer.callbacks.append(gate)
                if producer.closing.is_set():
                    gate["release"].set()
                producer.leases.put(gate)
                try:
                    if not gate["release"].wait(180):
                        self.send_error(504)
                        return
                    body = json.dumps(lease).encode()
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                except ConnectionError:
                    pass
                finally:
                    gate["done"].set()

            def log_message(self, *_args):
                pass

        self.server = ThreadingHTTPServer(("0.0.0.0", 0), Handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *_exc):
        self.closing.set()
        for gate in self.callbacks:
            gate["release"].set()
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=5)
        require(not self.thread.is_alive(), "producer callback server did not stop")
        for gate in self.callbacks:
            require(gate["done"].wait(5), "producer callback did not stop")

    def chain(self):
        chain = json.loads(Path(__file__).with_name("track-modes-chain.json").read_text(encoding="utf-8"))
        callback = next(node for node in chain["metadata"]["nodes"] if node["id"] == "producer")
        callback["configuration"]["restEndpointUrlPattern"] = (
            f"http://host.docker.internal:{self.server.server_port}/producer")
        return chain

    @contextmanager
    def reservation(self, body):
        connection = http.client.HTTPConnection(self.rulego.hostname, self.rulego.port, timeout=180)
        gate = None
        try:
            connection.request("POST", "/e2e/origin", json.dumps(body), {"Content-Type": "application/json"})
            try:
                gate = self.leases.get(timeout=10)
            except Empty:
                raise AssertionError("origin did not enter the producer callback") from None
            yield gate["lease"]
            # Commit and all staging checks have completed while this HTTP
            # request still owns the pending generation. Normal completion
            # now cancels its context without retiring the committed result.
            gate["release"].set()
            connection.sock.settimeout(10)
            response = connection.getresponse()
            payload = response.read(65537)
            require(response.status == 200 and len(payload) <= 65536,
                    "producer traversal did not complete successfully")
            require(json.loads(payload) == gate["lease"], "producer traversal changed its lease")
        finally:
            if gate is not None:
                gate["release"].set()
            connection.close()
            if gate is not None:
                require(gate["done"].wait(5), "producer callback did not finish")


def boxes(data, start=0, end=None):
    end = len(data) if end is None else end
    while start < end:
        require(start + 8 <= end, "truncated MP4 box")
        size, kind = struct.unpack_from(">I4s", data, start)
        header = 8
        if size == 1:
            require(start + 16 <= end, "truncated extended MP4 box")
            size = struct.unpack_from(">Q", data, start + 8)[0]
            header = 16
        if size == 0:
            size = end - start
        require(header <= size <= end - start, "invalid MP4 box size")
        yield kind, start, start + header, start + size
        start += size


def sidx(data):
    found = [box for box in boxes(data) if box[0] == b"sidx"]
    require(len(found) == 1, "fixture must contain one global SIDX")
    _, begin, payload, end = found[0]
    version = data[payload]
    require(version in (0, 1), "unsupported fixture SIDX version")
    scale = struct.unpack_from(">I", data, payload + 8)[0]
    require(scale > 0, "zero SIDX timescale")
    fmt = "I" if version == 0 else "Q"
    earliest, offset = struct.unpack_from(">" + fmt * 2, data, payload + 12)
    cursor = payload + 12 + (8 if version == 0 else 16)
    count = struct.unpack_from(">H", data, cursor + 2)[0]
    cursor += 4
    require(count > 0 and cursor + count * 12 == end, "invalid SIDX references")
    position, timestamp = end + offset, earliest
    refs = []
    for index in range(count):
        size, duration, sap = struct.unpack_from(">III", data, cursor + index * 12)
        require(0 < size < (1 << 31) and duration > 0, "invalid direct reference")
        require(position + size <= len(data), "reference outside fixture")
        refs.append(dict(offset=position, size=size, start=timestamp, duration=duration, sap=sap))
        position += size
        timestamp += duration
    return dict(scale=scale, earliest=earliest, end=timestamp, refs=refs,
                init_size=begin, earliest_offset=payload + 12, time_format=fmt)


def shifted_fixture(data, seconds):
    """Translate actual fragment decode times and their SIDX, without remuxing."""
    data = bytearray(data)
    index = sidx(data)
    delta = seconds * index["scale"]
    struct.pack_into(">" + index["time_format"], data, index["earliest_offset"], index["earliest"] + delta)
    fragments = 0
    for kind, _, payload, end in boxes(data):
        if kind != b"moof":
            continue
        times = []
        for child, _, child_payload, child_end in boxes(data, payload, end):
            if child == b"traf":
                times.extend(box for box in boxes(data, child_payload, child_end) if box[0] == b"tfdt")
        require(len(times) == 1, "fixture needs one track/tfdt per fragment")
        _, _, cursor, _ = times[0]
        require(data[cursor] in (0, 1), "unsupported tfdt version")
        fmt = ">I" if data[cursor] == 0 else ">Q"
        timestamp = struct.unpack_from(fmt, data, cursor + 4)[0]
        struct.pack_into(fmt, data, cursor + 4, timestamp + delta)
        fragments += 1
    require(fragments == len(index["refs"]), "expected one fragment per SIDX reference")
    return data


def prepare(directory):
    for name in ("video.mp4", "audio.m4a", "short-audio.m4a"):
        original = (directory / name).read_bytes()
        shifted = shifted_fixture(original, SHIFT_SECONDS)
        (directory / ("offset-" + name)).write_bytes(shifted)
    require(0 < (directory / "offset-short-audio.m4a").stat().st_size < 65536,
            "real short AAC fixture must fit below the initial probe")
    (directory / "playlists").mkdir()


def packet_groups(probe, roles):
    streams = probe["streams"]
    require(sorted(s["codec_type"] for s in streams) == sorted(roles),
            f"unexpected actual streams: {streams}")
    groups = {}
    for stream in streams:
        role = stream["codec_type"]
        require(stream["codec_name"] == ("h264" if role == "video" else "aac"), "unexpected codec")
        scale = Fraction(stream["time_base"])
        quantum = Fraction(1, 30) if role == "video" else Fraction(1024, int(stream["sample_rate"]))
        raw_packets = [p for p in probe["packets"] if p["stream_index"] == stream["index"]]
        require(raw_packets, f"no {role} packets")
        require(all("pts" in p and "dts" in p for p in raw_packets), f"missing {role} packet timestamp")
        missing = [i for i, p in enumerate(raw_packets) if "duration" not in p]
        derivations = []
        if missing:
            # The pinned probe omits only the first source AAC duration. Infer
            # it only when the complete stream confirms the fixture's cadence;
            # a missing packet must never become a longer inferred frame.
            require(role == "audio" and stream.get("profile") == "LC" and
                    int(stream["sample_rate"]) == 48000 and scale == Fraction(1, 48000) and
                    missing == [0] and len(raw_packets) > 1,
                    f"unsupported missing {role} packet duration")
            duration_ticks = int(raw_packets[1]["dts"]) - int(raw_packets[0]["dts"])
            require(duration_ticks * scale == quantum and
                    all(int(p["pts"]) == int(p["dts"]) for p in raw_packets) and
                    all(int(p["duration"]) * scale == quantum for p in raw_packets[1:]) and
                    all((int(b["dts"]) - int(a["dts"])) * scale == quantum
                        for a, b in zip(raw_packets, raw_packets[1:])),
                    "ambiguous AAC packet duration: expected an exact 1024-sample cadence")
            derivations.append(dict(packet_index=0, stream_index=stream["index"],
                                    method="next_dts_with_aac_lc_frame_consistency",
                                    dts=int(raw_packets[0]["dts"]), next_dts=int(raw_packets[1]["dts"]),
                                    duration_ticks=duration_ticks, time_base=stream["time_base"],
                                    sample_rate=48000, frame_samples=1024,
                                    corroborating_packets=len(raw_packets) - 1))
        packets = []
        for packet in raw_packets:
            duration = int(packet["duration"]) if "duration" in packet else duration_ticks
            packets.append(dict(pts=int(packet["pts"]) * scale,
                                dts=int(packet["dts"]) * scale,
                                duration=duration * scale,
                                pos=int(packet.get("pos", -1))))
        require(all(p["duration"] > 0 for p in packets), "nonpositive packet duration")
        require(all(a["dts"] < b["dts"] for a, b in zip(packets, packets[1:])),
                f"nonmonotonic {role} decode timestamps")
        groups[role] = dict(packets=packets, quantum=quantum, duration_derivations=derivations)
    return groups


def decoded_frames(output, roles):
    types, scales, frames = {}, {}, {}
    for line in output.splitlines():
        match = re.fullmatch(r"#media_type (\d+): (\w+)", line)
        if match:
            types[int(match[1])] = match[2]
        match = re.fullmatch(r"#tb (\d+): (\d+/\d+)", line)
        if match:
            scales[int(match[1])] = Fraction(match[2])
        if line and not line.startswith("#"):
            fields = [field.strip() for field in line.split(",")]
            require(len(fields) == 6, f"invalid framehash line: {line}")
            stream, dts, pts, duration = map(int, fields[:4])
            scale = scales[stream]
            require(int(fields[4]) > 0 and duration > 0, "empty decoded frame")
            frames.setdefault(types[stream], []).append(dict(
                dts=dts * scale, pts=pts * scale, duration=duration * scale))
    require(sorted(types.values()) == sorted(roles) and sorted(frames) == sorted(roles),
            "decode did not emit exactly the selected streams")
    for role, values in frames.items():
        require(all(a["dts"] < b["dts"] for a, b in zip(values, values[1:])),
                f"nonmonotonic decoded {role}")
    return frames


def check_seek(frames, roles, sources, start, duration=Fraction(1)):
    """Check the requested source position as well as decoded coverage."""
    summary = {}
    for role in roles:
        values = frames[role]
        tolerance = sources[role]["quantum"] + TS_TICK
        first = values[0]["pts"]
        end = values[-1]["pts"] + values[-1]["duration"]
        decoded_duration = sum(frame["duration"] for frame in values)
        require(abs(first - start) <= tolerance, f"{role}: HLS seek reached the wrong source position")
        require(abs(end - start - duration) <= tolerance, f"{role}: HLS seek ended at the wrong source position")
        require(abs(decoded_duration - duration) <= tolerance, f"{role}: distant HLS seek lost decoded coverage")
        require(all(abs(b["dts"] - a["dts"] - a["duration"]) <= TS_TICK
                    for a, b in zip(values, values[1:])), f"{role}: HLS seek has a decoded gap/overlap")
        summary[role] = dict(first=first, end=end, decoded_duration=decoded_duration)
    return summary


def seek_geometry(refs, scale, target):
    """Seek one member early, then retain one second on the source clock."""
    require(0 < target < len(refs), "seek target needs a preceding member")
    input_member = target - 1
    require(input_member >= len(refs) // 2, "fixture too short for a distant seek with one-member preroll")
    require(sum(r["duration"] for r in refs[target:]) >= scale, "seek target lacks one second of media")
    start = Fraction(refs[target]["start"], scale)
    return dict(target_member=target, input_member=input_member,
                requested_playlist_seek=Fraction(sum(r["duration"] for r in refs[:target]), scale),
                input_playlist_seek=Fraction(sum(r["duration"] for r in refs[:input_member]), scale),
                input_source_start=Fraction(refs[input_member]["start"], scale),
                source_start=start, source_stop=start + 1,
                preroll_duration=Fraction(refs[input_member]["duration"], scale))


class Acceptance:
    def __init__(self, args):
        self.directory = args.directory.resolve()
        self.rulego = args.rulego
        self.fixture = args.fixture
        self.command = ["docker", "run", "--rm", "--network", args.network,
                        "-v", f"{self.directory}:/work", "--entrypoint", "/work/media-tool", args.runtime]
        self.evidence = self.directory / "track-evidence"
        self.evidence.mkdir()

    def remote(self, program, args, label):
        result = subprocess.run(self.command + ["-program", program, "--"] + args,
                                capture_output=True, text=True, timeout=150, check=False)
        (self.evidence / (label + ".stderr")).write_text(result.stderr, encoding="utf-8")
        require(result.returncode == 0, f"{program} failed ({label}): {result.stderr}")
        return result.stdout

    def probe(self, source, label, roles):
        output = self.remote("ffprobe", ["-v", "error", "-show_streams", "-show_packets",
                                         "-show_format", "-of", "json", source], label)
        value = json.loads(output)
        save(self.evidence / (label + ".json"), value)
        groups = packet_groups(value, roles)
        save(self.evidence / (label + "-duration-derivations.json"),
             {role: group["duration_derivations"] for role, group in groups.items()})
        return value

    def decode(self, source, roles, label, seek=None):
        args = ["-hide_banner", "-loglevel", "error", "-xerror", "-copyts"]
        if seek is not None:
            args += ["-ss", str(float(seek["input_playlist_seek"]))]
        args += ["-i", source]
        if seek is not None:
            # copyts retains the nonzero source timeline. An output -t 1
            # would stop at timestamp 1; stop at the absolute source end.
            args += ["-to", str(float(seek["source_stop"]))]
        for role in roles:
            args += ["-map", "0:v:0" if role == "video" else "0:a:0"]
            if seek is not None:
                # HLS seeking to a video keyframe can discard AAC packets
                # before it in demux order, even when their PTS is later. Read
                # the preceding member, then trim without rebasing timestamps.
                option, filter_name = ("-vf", "trim") if role == "video" else ("-af", "atrim")
                args += [option, filter_name + "=start=" + str(float(seek["source_start"]))]
        if "video" in roles:
            args += ["-fps_mode", "passthrough", "-c:v", "rawvideo"]
        if "audio" in roles:
            args += ["-c:a", "pcm_s16le"]
        args += ["-f", "framehash", "pipe:1"]
        if seek is not None:
            save(self.evidence / (label + "-request.json"), dict(geometry=seek, roles=roles, args=args))
        output = self.remote("ffmpeg", args, label)
        (self.evidence / (label + ".framehash")).write_text(output, encoding="utf-8")
        return decoded_frames(output, roles)

    def request(self, url, body=None):
        request = Request(url, data=None if body is None else json.dumps(body).encode(),
                          headers={"Content-Type": "application/json"})
        with urlopen(request, timeout=180) as response:
            return json.load(response)

    def save_rule(self, chain):
        url = self.rulego + "/api/v1/rules/" + chain["ruleChain"]["id"]
        request = Request(url, data=json.dumps(chain).encode(), headers={"Content-Type": "application/json"})
        # The save endpoint acknowledges success with an empty body. GET owns
        # the saved definition; operation responses still require JSON.
        with urlopen(request, timeout=180) as response:
            require(response.status in (200, 201, 204), "acceptance rule save failed")

        def compare(expected, actual):
            require(type(expected) is type(actual), "saved acceptance graph changed")
            if isinstance(expected, dict):
                # The DSL serializer adds defaults and server-owned metadata.
                # Every submitted field, including the callback, must survive.
                require(expected.keys() <= actual.keys(), "saved acceptance graph lost fields")
                for key in expected:
                    compare(expected[key], actual[key])
            elif isinstance(expected, list):
                require(len(expected) == len(actual), "saved acceptance graph changed")
                for left, right in zip(expected, actual):
                    compare(left, right)
            else:
                require(expected == actual, "saved acceptance graph changed")

        compare(chain, self.request(url))

    def operation(self, node, body):
        try:
            value = self.request(self.rulego + "/e2e/" + node, body)
        except HTTPError as error:
            with error:
                summary = failure_summary(error.code, node, body.get("operation"), error.read(65536))
            save(self.evidence / "operation-failure.json", summary)
            raise AssertionError("operation failed: " + json.dumps(summary)) from None
        if "kind" in value or value.get("state") == "failed":
            summary = failure_summary(200, node, body.get("operation"), json.dumps(value))
            save(self.evidence / "operation-failure.json", summary)
            raise AssertionError("operation failed: " + json.dumps(summary))
        return value

    def source_evidence(self):
        sources = {}
        for name, role in (("video.mp4", "video"), ("audio.m4a", "audio"), ("short-audio.m4a", "audio")):
            original = packet_groups(self.probe("/work/" + name, "original-" + name, [role]), [role])[role]
            filename = "offset-" + name
            data = (self.directory / filename).read_bytes()
            index = sidx(data)
            probe = self.probe("/work/" + filename, "source-" + name, [role])
            group = packet_groups(probe, [role])[role]
            require(len(original["packets"]) == len(group["packets"]), "timestamp shift changed packets")
            for before, after in zip(original["packets"], group["packets"]):
                require(after["pts"] - before["pts"] == SHIFT_SECONDS and
                        after["dts"] - before["dts"] == SHIFT_SECONDS, "fragment timestamps were not translated exactly")
            require(index["earliest"] >= SHIFT_SECONDS * index["scale"], "nonzero fixture lost SIDX start")
            decoded = self.decode("/work/" + filename, [role], "source-decode-" + name)[role]
            # Persist source skip/discard side data (in FFprobe JSON), packet
            # counts, and decoded sample coverage; AAC priming is never guessed.
            sources[name] = dict(index=index, packets=group["packets"], quantum=group["quantum"],
                                 bytes=len(data), sha256=hashlib.sha256(data).hexdigest(),
                                 generated_duration=4 if name == "short-audio.m4a" else 16,
                                 decoded_duration=sum(f["duration"] for f in decoded),
                                 packet_duration=sum(p["duration"] for p in group["packets"]),
                                 priming_and_padding=[p["side_data_list"] for p in probe["packets"]
                                                      if "side_data_list" in p])
            if role == "audio":
                sources[name]["decoded_samples"] = sources[name]["decoded_duration"] * 48000
                sources[name]["decoded_padding_samples"] = (sources[name]["decoded_duration"] -
                                                            sources[name]["generated_duration"]) * 48000
        save(self.evidence / "sources.json", sources)
        return sources

    def check_member(self, probe, decoded, roles, sources, ref, scale, label):
        groups = packet_groups(probe, roles)
        start, end = Fraction(ref["start"], scale), Fraction(ref["start"] + ref["duration"], scale)
        summary = {}
        for role in roles:
            packets = groups[role]["packets"]
            source = sources[role]
            quantum = source["quantum"]
            source_packets = source["packets"]
            # Each output packet must retain an actual source PTS/DTS. TS
            # rounding is the only timestamp matching tolerance.
            for packet in packets:
                require(any(abs(packet["pts"] - original["pts"]) <= TS_TICK and
                            abs(packet["dts"] - original["dts"]) <= TS_TICK for original in source_packets),
                        f"{label}/{role}: packet timestamp is not source-relative")
            if len(roles) == 1 or role == "video":
                expected = [p for p in source_packets if ref["offset"] <= p["pos"] < ref["offset"] + ref["size"]]
                require(len(packets) == len(expected), f"{label}/{role}: missing or extra indexed packets")
                require(all(abs(a["pts"] - b["pts"]) <= TS_TICK for a, b in zip(packets, expected)),
                        f"{label}/{role}: wrong reference packets")
            require(abs(packets[0]["pts"] - start) <= quantum + TS_TICK, f"{label}/{role}: start gap")
            last_end = packets[-1]["pts"] + packets[-1]["duration"]
            require(abs(last_end - end) <= quantum + TS_TICK, f"{label}/{role}: end gap/padding exceeds one codec frame")
            require(all(abs(b["dts"] - a["dts"] - a["duration"]) <= TS_TICK
                        for a, b in zip(packets, packets[1:])), f"{label}/{role}: internal packet gap")
            frames = decoded[role]
            if role == "video":
                require(len(frames) == len(packets), f"{label}: decode lost video frames")
            decoded_duration = sum(f["duration"] for f in frames)
            packet_duration = sum(p["duration"] for p in packets)
            require(abs(decoded_duration - packet_duration) <= quantum + TS_TICK,
                    f"{label}/{role}: decode lost coverage")
            require(abs(frames[0]["pts"] - packets[0]["pts"]) <= quantum + TS_TICK,
                    f"{label}/{role}: decoded timestamps shifted")
            summary[role] = dict(first=packets[0]["dts"], end=packets[-1]["dts"] + packets[-1]["duration"],
                                 packet_count=len(packets), decoded_duration=decoded_duration, quantum=quantum,
                                 start_delta=packets[0]["pts"] - start, end_delta=last_end - end,
                                 decoded_samples=decoded_duration * 48000 if role == "audio" else None)
        return summary

    def mode(self, selection, roles, all_sources):
        sources = {role: all_sources["short-audio.m4a" if selection == "short-audio" else
                                     ("video.mp4" if role == "video" else "audio.m4a")] for role in roles}
        lease = {"sourceKey": "fixture:track-modes"}
        for role in roles:
            name = "video.mp4" if role == "video" else "audio.m4a"
            lease[role] = dict(url=f"http://ytdlp:8080/tracks/{selection}/{name}",
                               headers={"X-Fixture-Lease": "fixture-lease"},
                               container="mp4" if role == "video" else "m4a",
                               codec="h264" if role == "video" else "aac")
        before = self.request(self.fixture + "/stats")["requests"] or []
        inspect = self.operation("indexed", dict(operation="inspect", source=lease))
        save(self.evidence / (selection + "-inspect.json"), inspect)
        primary = sources["video" if "video" in roles else "audio"]["index"]
        refs, scale = primary["refs"], primary["scale"]
        require(len(inspect["segments"]) == len(refs) >= 4, "inspect used the wrong primary segment count")
        require(inspect["duration"] == primary["end"] / scale, "inspect lost absolute end time")
        require(all(a["duration"] == b["duration"] / scale for a, b in zip(inspect["segments"], refs)),
                "inspect used the wrong primary durations")
        target = min(len(refs) * 3 // 4, len(refs) - 2)
        while sum(r["duration"] for r in refs[target:]) < scale:
            target -= 1
        require(target >= len(refs) // 2, "fixture too short for a distant one-second seek")
        geometry = seek_geometry(refs, scale, target)
        selected = {0, target, target + 1, len(refs) - 1}
        summaries, urls = {}, []
        for number, ref in enumerate(refs):
            label = f"{selection}-{number}"
            with self.producer.reservation(dict(operation="acquire", key="e2e:" + label,
                                           fingerprint=inspect["revision"], ttlMs=900000, maxBytes=33554432,
                                           productionTimeoutMs=180000)) as pending:
                require(pending["state"] == "pending", "expected isolated staging reservation")
                staging = PurePosixPath(pending["stagingDir"])
                if staging.is_absolute():
                    staging = staging.relative_to("/app")
                require(staging.parts[:3] == ("data", "resource-origin", "staging") and ".." not in staging.parts,
                        "unexpected origin staging directory")
                produced = self.operation("indexed", dict(operation="produce", source=lease,
                                          expectedRevision=inspect["revision"], segment=number,
                                          stagingDir=pending["stagingDir"], maxBytes=pending["maxBytes"],
                                          publishBy=pending["publishBy"]))
                member = f"{number}.ts"
                staged = json.loads(self.remote("staging", ["/work/" + staging.as_posix()], label + "-staging"))
                save(self.evidence / (label + "-produce.json"), dict(result=produced, files=staged))
                require(produced["member"] == member and [p["name"] for p in staged] == [member],
                        "produce created unrequested members or left temporary inputs")
                require(staged[0]["regular"] and produced["bytes"] == staged[0]["bytes"] > 0, "wrong output byte count")
                if number in selected:
                    remote_path = "/work/" + (staging / member).as_posix()
                    probe = self.probe(remote_path, label, roles)
                    require("mpegts" in probe["format"]["format_name"], "output is not MPEG-TS")
                    decoded = self.decode(remote_path, roles, label + "-decode")
                    summaries[number] = self.check_member(probe, decoded, roles, sources, ref, scale, label)
                ready = self.operation("origin", dict(operation="commit", resourceId=pending["resourceId"],
                                       generation=pending["generation"], entrypoint=member))
            require(ready["state"] == "ready" and ready["members"] == [member], "publication includes extra members")
            resolved = self.operation("origin", dict(operation="resolve", resourceId=ready["resourceId"]))
            require(resolved["state"] == "ready" and resolved["members"] == [member],
                    "publication did not survive producer request completion")
            require(ready["url"].startswith("/resources/"), "unexpected publication URL")
            urls.append("http://rulego:9090" + ready["url"])
        for role in roles:
            gap = summaries[target + 1][role]["first"] - summaries[target][role]["end"]
            # Paired trimming can straddle one AAC packet at a video boundary.
            tolerance = sources[role]["quantum"] if role == "audio" and len(roles) == 2 else Fraction(0)
            require(abs(gap) <= tolerance + 2 * TS_TICK, f"{selection}/{role}: adjacent member gap/overlap {gap}")
            summaries[target + 1][role]["adjacent_gap"] = gap
        lines = ["#EXTM3U", "#EXT-X-VERSION:3", "#EXT-X-PLAYLIST-TYPE:VOD",
                 "#EXT-X-MEDIA-SEQUENCE:0", f"#EXT-X-TARGETDURATION:{math.ceil(max(r['duration'] for r in refs) / scale)}"]
        for ref, url in zip(refs, urls):
            lines += [f"#EXTINF:{ref['duration'] / scale:.9f},", url]
        lines.append("#EXT-X-ENDLIST")
        (self.directory / "playlists" / (selection + ".m3u8")).write_text("\n".join(lines) + "\n", encoding="utf-8")
        seek = geometry["requested_playlist_seek"]
        seek_start = geometry["source_start"]
        frames = self.decode(f"http://ytdlp:8080/playlists/{selection}.m3u8", roles, selection + "-seek",
                             seek=geometry)
        seek_summary = check_seek(frames, roles, sources, seek_start)
        after = self.request(self.fixture + "/stats")["requests"]
        requests = after[len(before):]
        save(self.evidence / (selection + "-requests.json"), requests)
        require(requests, "missing isolated network evidence")
        paths = {"/tracks/" + selection + ("/video.mp4" if role == "video" else "/audio.m4a"): source
                 for role, source in sources.items()}
        require(set(r["path"] for r in requests) == set(paths), "absent/unselected track was requested")
        for record in requests:
            source = paths[record["path"]]
            match = re.fullmatch(r"bytes=(\d+)-(\d+)", record["range"])
            require(match is not None and record["status"] == 206, "unexpected fixture range response")
            begin, end = map(int, match.groups())
            span = end - begin + 1
            if source["bytes"] < 65536 and record["range"] == "bytes=0-65535":
                require(record["bytes"] == source["bytes"], "short probe was not EOF clipped")
            else:
                require(record["bytes"] == span and span < source["bytes"], "nonexact or whole-source range")
        if selection == "short-audio":
            require(any(r["range"] == "bytes=0-65535" for r in requests), "short fixture never exercised discovery")
        save(self.evidence / (selection + "-timing.json"),
             dict(members=summaries, seek=seek, seek_source_start=seek_start,
                  seek_geometry=geometry, seek_decoded=seek_summary, revision=inspect["revision"]))
        return inspect["revision"]

    def run(self):
        # The shell checks capability before starting any acceptance traversal.
        version = (self.directory / "ffprobe-version.json").read_text(encoding="utf-8")
        require("program_version" in json.loads(version), "pinned service lacks JSON FFprobe support")
        (self.evidence / "ffprobe-version.json").write_text(version, encoding="utf-8")
        sources = self.source_evidence()
        with OriginProducer(self.rulego) as self.producer:
            self.save_rule(self.producer.chain())
            revisions = [self.mode(selection, roles, sources) for selection, roles in
                         (("video", ["video"]), ("audio", ["audio"]), ("paired", ["video", "audio"]),
                          ("short-audio", ["audio"]))]
        require(len(set(revisions)) == 4, "selected modes/evidence share a revision")
        print("Selected video/audio/paired/short-audio TS acceptance passed", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("operation", choices=("prepare", "run"))
    parser.add_argument("directory", type=Path)
    parser.add_argument("--rulego")
    parser.add_argument("--fixture")
    parser.add_argument("--network")
    parser.add_argument("--runtime")
    args = parser.parse_args()
    if args.operation == "prepare":
        prepare(args.directory)
    else:
        require(all((args.rulego, args.fixture, args.network, args.runtime)), "run needs owning CI endpoints and pins")
        Acceptance(args).run()


if __name__ == "__main__":
    main()
