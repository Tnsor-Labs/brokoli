#!/usr/bin/env python3
"""Reference brokoli.task-runtime/v1 harness (ADR-033 section 7).

Reads exactly one 'start' frame from stdin, loads the invocation
descriptor it points to (this harness's own convention for what lives
at invocation_path -- the wire schema only promises it is a string; see
invocation.go's Invocation type for the exact shape both sides agree
on), imports the named module and calls the named symbol with the given
keyword arguments, and writes a task-result-v1 candidate manifest to
result_path before emitting 'completed'.

Failure taxonomy (ADR-033 section 14): an exception raised by the task
itself is reported as 'user_code' -- the only category a harness may
originate for that. Anything wrong with what the worker handed this
harness (a malformed start frame, an invocation descriptor missing a
required key) is reported as 'contract_violation'. Categories a harness
must never claim for itself (runtime_protocol, platform,
resource_exhausted, lease_lost) are the trusted worker's alone to
assign, and this harness never emits them.

Known Phase 2a limitation, not a silent gap: this reference harness does
not read for a mid-task 'cancel' frame -- the task call is a single
synchronous Python call with no natural interruption point without
threads or signal-based interruption, which is real future work. A
worker's forceful termination fallback (pkg/taskharness.Run's
SIGTERM/SIGKILL escalation after the cancellation grace period) already
covers this harness fully; only the cooperative, clean-shutdown path is
unimplemented here.

Resource ceilings (phase 2b, mirrors pkg/codeexec/pywrapper/wrapper.py's
own preamble verbatim): applied first, before importing the task module,
so its own imports count under the cap. RLIMIT_AS is address space, not
RSS. engine.Runner.runTask sets the same BROKED_LIMIT_* env vars a code
node's wrapper reads; CPU/file-size/open-files are additionally enforced
externally via pkg/proctree before this process even starts, so this
block's real job is memory -- the one ceiling that must be self-applied
from inside the process pkg/taskharness.Options.Rlimits has no field for.
"""
import base64
import hashlib
import importlib
import json
import os
import sys
import traceback

try:
    import resource as _resource

    def _brokoli_rlimit(env_name, res, scale):
        _v = int(os.environ.get(env_name, "0") or 0)
        if _v > 0:
            try:
                _resource.setrlimit(res, (_v * scale, _v * scale))
            except (ValueError, OSError):
                pass

    _brokoli_rlimit("BROKED_LIMIT_MEMORY_MB", _resource.RLIMIT_AS, 1024 * 1024)
    _brokoli_rlimit("BROKED_LIMIT_CPU_SECONDS", _resource.RLIMIT_CPU, 1)
    _brokoli_rlimit("BROKED_LIMIT_FILE_SIZE_MB", _resource.RLIMIT_FSIZE, 1024 * 1024)
    _brokoli_rlimit("BROKED_LIMIT_OPEN_FILES", _resource.RLIMIT_NOFILE, 1)
except ImportError:
    pass

PROTOCOL = "brokoli.task-runtime/v1"
ADAPTER = "brokoli-python-taskharness"
ADAPTER_VERSION = "0.1.0"


_frames = None  # the harness's own output, once claim_output has run


def claim_output():
    """Keep stdout for the frames, and send what anything else writes to it
    to stderr: the task, its libraries and the processes it starts."""
    global _frames
    _frames = os.fdopen(os.dup(1), "w", encoding="utf-8", newline="\n")
    os.dup2(2, 1)
    # A line is written when it is printed, in the order of the frames, and one
    # that the terminal's encoding cannot say does not fail the task.
    sys.stdout.reconfigure(line_buffering=True, errors="backslashreplace")


def emit(frame):
    _frames.write(json.dumps(frame) + "\n")
    _frames.flush()


def fail(category, code, message, retryable=False):
    emit({
        "type": "failed",
        "failure": {
            "category": category,
            "code": code,
            "message": message,
            "retryable": retryable,
        },
    })


def load_start_frame():
    line = sys.stdin.readline()
    if not line:
        # No frame to report a failure into (we haven't even sent ready
        # yet) -- the worker's own protocol-failure detection ("exiting
        # before any terminal frame") is the right place for this to
        # surface, not something this harness narrates.
        sys.exit(1)
    try:
        start = json.loads(line)
    except json.JSONDecodeError as exc:
        fail("contract_violation", "malformed_start", "start frame is not valid JSON: %s" % exc)
        sys.exit(1)
    if start.get("type") != "start" or start.get("protocol") != PROTOCOL:
        fail("contract_violation", "unexpected_start", "first frame was not a valid start frame")
        sys.exit(1)
    return start


def load_invocation(invocation_path):
    with open(invocation_path, "r", encoding="utf-8") as f:
        inv = json.load(f)
    for key in ("module", "symbol", "interface_digest"):
        if key not in inv:
            raise ValueError("invocation descriptor is missing required key %r" % key)
    return inv


DATASET_FILENAME = "result.ndjson"


def read_input_rows(path):
    """Read the NDJSON rows the trusted worker staged for this attempt.

    Written by the worker, not the task, so this is a cooperating file
    rather than untrusted input -- a malformed line here is a bug in the
    worker, reported as contract_violation because the harness cannot
    tell the task anything useful about it.

    About a megabyte of lines is parsed at once. The parser keeps one copy
    of a column's name per call, so a call per line made a new copy of every
    name for every row, and took twice as long.
    """
    rows = []
    with open(path, "r", encoding="utf-8") as f:
        while True:
            lines = f.readlines(1 << 20)
            if not lines:
                return rows
            lines = [line for line in lines if not line.isspace()]
            parsed = json.loads("[" + ",".join(lines) + "]")
            if len(parsed) != len(lines):
                raise ValueError("a line of the input is not one JSON value")
            if any('"$bptd"' in line for line in lines):
                for row in parsed:
                    _read_bytes(row)
            rows.extend(parsed)


def _read_bytes(row):
    """Put bytes in place of each cell that holds them in the form of a task's
    values, ``{"$bptd": "bytes", "value": "<base64>"}`` (ADR-032 section 4)."""
    for column, value in row.items():
        if isinstance(value, dict) and len(value) == 2 and value.get("$bptd") == "bytes":
            row[column] = base64.b64decode(value["value"])


CODEC_ARROW = "arrow-ipc/v1"


def read_input_table(path, codec):
    """Return the staged rows as a pyarrow.Table."""
    import brokoli_tables

    if codec == CODEC_ARROW:
        return brokoli_tables.read_table(path)
    return brokoli_tables.table_of_rows(read_input_rows(path))


def _write_bytes(value):
    """What the JSON encoder calls for a value it does not know."""
    if isinstance(value, (bytes, bytearray, memoryview)):
        return {"$bptd": "bytes", "value": base64.b64encode(value).decode("ascii")}
    raise TypeError("Object of type %s is not JSON serializable" % type(value).__name__)


def _nonfinite_name(value):
    if value != value:  # NaN is the only value not equal to itself
        return "NaN"
    return "Infinity" if value > 0 else "-Infinity"


def _find_nonfinite(value, path):
    """Return (path, name) for the first non-finite float under value, or None.

    A task that returns a non-finite float (an accidental 0/0, an overflow)
    would otherwise be written as the JSON-invalid tokens NaN/Infinity and fail
    downstream far from its cause. This locates the offending field so the
    failure names it, e.g. ``result[3].score is NaN``.
    """
    if isinstance(value, float):
        if value != value or value == float("inf") or value == float("-inf"):
            return (path, _nonfinite_name(value))
        return None
    if isinstance(value, dict):
        for k, v in value.items():
            found = _find_nonfinite(v, "%s.%s" % (path, k))
            if found is not None:
                return found
        return None
    if isinstance(value, (list, tuple)):
        for idx, v in enumerate(value):
            found = _find_nonfinite(v, "%s[%d]" % (path, idx))
            if found is not None:
                return found
        return None
    return None


# One encoder: json.dumps with options makes a new one for every row.
_encode = json.JSONEncoder(separators=(",", ":"), allow_nan=False, default=_write_bytes).encode

_ROWS_AT_ONCE = 100


def _ndjson(rows):
    """Yield the text of the rows, one per line.

    The rows of a list are encoded a hundred at a time, which takes half as
    long. Any other iterable goes row by row, since it can yield one object
    again and again with other values in it.
    """
    if type(rows) not in (list, tuple):
        for i, row in enumerate(rows):
            yield _ndjson_line(i, row)
        return
    for start in range(0, len(rows), _ROWS_AT_ONCE):
        group = rows[start:start + _ROWS_AT_ONCE]
        text = ""
        if all(isinstance(row, dict) for row in group):
            try:
                text = _encode(group)
            except Exception:
                pass  # the row that it is about says so below
        # Between two rows is "},{". When there are more, one is in a value.
        if text and text.count("},{") == len(group) - 1:
            yield text[1:-1].replace("},{", "}\n{") + "\n"
        else:
            for i, row in enumerate(group, start):
                yield _ndjson_line(i, row)


def _ndjson_line(i, row):
    if not isinstance(row, dict):
        raise TypeError(
            "task declares a dataset output but row %d is %s; every "
            "row must be an object" % (i, type(row).__name__)
        )
    try:
        return _encode(row) + "\n"
    except ValueError:
        # The encoder refuses a non-finite float and does not say
        # which. Only then is the row searched for it.
        bad = _find_nonfinite(row, "result[%d]" % i)
        if bad is None:
            raise
        raise TypeError(
            "%s is %s, expected a finite number" % (bad[0], bad[1])
        )


def write_dataset_output(staging_dir, rows):
    """Serialize rows to NDJSON in staging_dir and describe them by reference.

    The declared interface, not this value's runtime shape, is what says
    a port is a dataset (see the invocation descriptor's output_kind), so
    a task that declared one and returned something that is not a
    sequence of mappings is a contract violation with a precise message
    rather than a confusing serialization error.

    Size and checksum are computed from the bytes actually written, in
    the same pass, so the worker's own verification (ADR-033 section 7
    rule 6) compares against what is really on disk.
    """
    if hasattr(rows, "__arrow_c_stream__"):
        return write_table_output(staging_dir, rows)
    if isinstance(rows, (str, bytes, dict)) or not hasattr(rows, "__iter__"):
        raise TypeError(
            "task declares a dataset output but returned %s; expected an "
            "iterable of row objects" % type(rows).__name__
        )
    path = os.path.join(staging_dir, DATASET_FILENAME)
    digest = hashlib.sha256()
    size = 0
    with open(path, "wb") as f:
        for text in _ndjson(rows):
            data = text.encode("utf-8")
            f.write(data)
            digest.update(data)
            size += len(data)
    return {
        "kind": "dataset",
        "path": DATASET_FILENAME,
        "codec": "ndjson/v1",
        "size_bytes": size,
        "checksum": "sha256:" + digest.hexdigest(),
    }


TABLE_FILENAME = "result.arrow"


class _Counted:
    """A file that knows the size and the checksum of what it was given."""

    closed = False

    def __init__(self, f):
        self._f, self.size, self.digest = f, 0, hashlib.sha256()

    def write(self, data):
        self._f.write(data)
        self.digest.update(data)
        self.size += len(data)
        return len(data)

    def flush(self):
        self._f.flush()


def write_table_output(staging_dir, table):
    """Write a table as an Arrow stream and describe it by reference. As in
    rows, NaN and infinities are refused: a missing value is a null."""
    import brokoli_tables

    with open(os.path.join(staging_dir, TABLE_FILENAME), "wb") as f:
        out = _Counted(f)
        brokoli_tables.write_table(out, table, finite=True)
    return {
        "kind": "dataset",
        "path": TABLE_FILENAME,
        "codec": CODEC_ARROW,
        "size_bytes": out.size,
        "checksum": "sha256:" + out.digest.hexdigest(),
    }


ARTIFACT_FILENAME = "result.bin"


def write_artifact_output(staging_dir, payload, media_type):
    """Write opaque bytes to staging_dir and describe them by reference.

    A task declaring an artifact output returns the bytes themselves --
    bytes, or str which is encoded UTF-8. Anything else is a contract
    violation named precisely, since "expected bytes, got dict" is the
    only form of that error an author can act on.
    """
    if isinstance(payload, str):
        payload = payload.encode("utf-8")
    if not isinstance(payload, (bytes, bytearray)):
        raise TypeError(
            "task declares an artifact output but returned %s; expected bytes "
            "or str" % type(payload).__name__
        )
    payload = bytes(payload)
    path = os.path.join(staging_dir, ARTIFACT_FILENAME)
    with open(path, "wb") as f:
        f.write(payload)
    return {
        "kind": "artifact",
        "path": ARTIFACT_FILENAME,
        # The manifest has no media_type field, so an artifact states its
        # media type in codec -- see engine's artifactMediaType.
        "codec": media_type or "application/octet-stream",
        "size_bytes": len(payload),
        "checksum": "sha256:" + hashlib.sha256(payload).hexdigest(),
    }


def write_collection_output(staging_dir, items, media_type):
    """Describe separately addressable items, each by its own contract.

    A task declaring a collection output returns an iterable of
    (key, value) pairs -- a mapping, or any iterable of two-item
    sequences. The key is what makes each item separately addressable
    (ADR-032 section 6), so it is required rather than derived from
    position: positional identity is exactly what a key exists to
    replace.

    bytes items become artifacts, each staged as its own file with its
    own checksum; everything else is an inline scalar.
    """
    if isinstance(items, dict):
        pairs = list(items.items())
    else:
        try:
            pairs = [(k, v) for k, v in items]
        except (TypeError, ValueError):
            raise TypeError(
                "task declares a collection output but returned %s; expected a "
                "mapping or an iterable of (key, value) pairs"
                % type(items).__name__
            )

    out = []
    for i, (key, value) in enumerate(pairs):
        if isinstance(value, (bytes, bytearray)):
            payload = bytes(value)
            name = "item-%d.bin" % i
            with open(os.path.join(staging_dir, name), "wb") as f:
                f.write(payload)
            out.append({
                "kind": "artifact",
                "path": name,
                "codec": media_type or "application/octet-stream",
                "size_bytes": len(payload),
                "checksum": "sha256:" + hashlib.sha256(payload).hexdigest(),
                "item_key": key,
            })
        else:
            out.append({"kind": "scalar", "value": value, "item_key": key})
    return {"kind": "collection", "items": out}


def write_output(staging_dir, kind, media_type, value):
    """Write what the task returned as the kind that its interface declares."""
    if kind == "dataset":
        return write_dataset_output(staging_dir, value)
    if kind == "artifact":
        return write_artifact_output(staging_dir, value, media_type)
    if kind == "collection":
        return write_collection_output(staging_dir, value, media_type)
    return {"kind": "scalar", "value": value}


def write_named_outputs(staging_dir, ports, result):
    """Write the value of each output, for a task that names its outputs.

    Each has a folder of its own, so two of a kind do not take the same file
    name. An output that the task may leave out and does is not in the result.
    """
    names = ", ".join(port["port"] for port in ports)
    if not isinstance(result, dict):
        raise TypeError(
            "the task declares the outputs %s and returned %s; expected a dict "
            "with a value for each" % (names, type(result).__name__)
        )
    unknown = [str(name) for name in result if name not in {port["port"] for port in ports}]
    if unknown:
        raise TypeError(
            "the task returned %s, which is not an output that it declares (%s)"
            % (", ".join(sorted(unknown)), names)
        )
    outputs = {}
    for port in ports:
        name = port["port"]
        if name not in result:
            if port.get("optional"):
                continue
            raise TypeError("the task returned no value for its output %r" % name)
        folder = os.path.join(staging_dir, name)
        os.makedirs(folder, exist_ok=True)
        try:
            written = write_output(folder, port.get("kind"), port.get("media_type"), result[name])
        except Exception as exc:
            raise ValueError("output %r: %s" % (name, exc)) from exc
        for file in [written] + written.get("items", []):
            if "path" in file:
                file["path"] = name + "/" + file["path"]
        outputs[name] = written
    return outputs


def main():
    claim_output()
    start = load_start_frame()
    emit({
        "type": "ready",
        "protocol": PROTOCOL,
        "adapter": ADAPTER,
        "adapter_version": ADAPTER_VERSION,
        "capabilities": [],
    })

    try:
        inv = load_invocation(start["invocation_path"])
    except Exception as exc:
        fail("contract_violation", "invalid_invocation", str(exc))
        sys.exit(1)

    for p in inv.get("sys_path", []):
        if p not in sys.path:
            sys.path.insert(0, p)

    kwargs = dict(inv.get("kwargs", {}))
    for file in inv.get("inputs", []):
        try:
            if file["as"] == "table":
                kwargs[file["port"]] = read_input_table(file["path"], file["codec"])
            else:
                kwargs[file["port"]] = read_input_rows(file["path"])
        except Exception as exc:
            fail("contract_violation", "invalid_input", "input %r: %s" % (file["port"], exc))
            sys.exit(1)

    try:
        module = importlib.import_module(inv["module"])
        func = getattr(module, inv["symbol"])
        result = func(**kwargs)
    except Exception:
        fail("user_code", "task_raised", traceback.format_exc())
        sys.exit(1)

    try:
        os.makedirs(start["output_staging_dir"], exist_ok=True)
        if inv.get("outputs"):
            outputs = write_named_outputs(start["output_staging_dir"], inv["outputs"], result)
        else:
            outputs = {"result": write_output(
                start["output_staging_dir"], inv.get("output_kind"), inv.get("output_media_type"), result)}
        candidate = {
            "contract": "brokoli.task-result/v1",
            "interface_digest": inv["interface_digest"],
            "outputs": outputs,
        }
        with open(start["result_path"], "w", encoding="utf-8") as f:
            json.dump(candidate, f, default=_write_bytes)
    except Exception as exc:
        fail("contract_violation", "result_write_failed", str(exc))
        sys.exit(1)

    emit({"type": "completed"})


if __name__ == "__main__":
    main()
