"""The warm code-node worker (ADR-029).

One long-lived interpreter serving many executions over a private Unix
socket. Each `exec` frame runs the SAME wrapper.py that the legacy
spawn path runs — compiled once, executed per request in a fresh module
namespace — so the execution contract is one implementation, tested by
one pytest suite, regardless of lifecycle. What the pool amortizes is
what actually costs ~100ms+: interpreter boot and library imports
(sys.modules persists across executions, so what a script imports is there
for the next one).

Per-request state rides os.environ (BROKED_*) exactly as the wrapper
expects; the worker is strictly single-execution-at-a-time, so this is
safe. stdout/stderr are captured per execution and forwarded as typed
log frames; the wrapper's inline result (small datasets, zero-emit) is
recovered from the LAST line of captured stdout — user prints land
BEFORE the wrapper's final output print, so unlike the v1 stdin
transport a print() cannot corrupt the result.

Resource limits arrive via the environment at spawn and are applied by
the preamble below before anything else, so they bound the interpreter
itself, not just user code.
"""

import argparse
import io
import json
import os
import socket
import sys
import traceback

# Apply resource ceilings first (same env contract as wrapper.py's own
# preamble; harmless to run twice since setrlimit to the same value is
# idempotent).
try:
    import resource as _resource

    def _rlimit(env_name, res, scale):
        v = int(os.environ.get(env_name, "0") or 0)
        if v > 0:
            try:
                _resource.setrlimit(res, (v * scale, v * scale))
            except (ValueError, OSError):
                pass

    _rlimit("BROKED_LIMIT_MEMORY_MB", _resource.RLIMIT_AS, 1024 * 1024)
    _rlimit("BROKED_LIMIT_CPU_SECONDS", _resource.RLIMIT_CPU, 1)
    _rlimit("BROKED_LIMIT_FILE_SIZE_MB", _resource.RLIMIT_FSIZE, 1024 * 1024)
    _rlimit("BROKED_LIMIT_OPEN_FILES", _resource.RLIMIT_NOFILE, 1)
except ImportError:
    pass

import protocol  # noqa: E402  (sys.path[0] is this file's directory)
from version import WRAPPER_VERSION  # noqa: E402

_MUTATION_MESSAGE = (
    "a row was modified after the loop that read it had already moved on. "
    "Rows stream from disk one at a time, so an edit has to be made while the row is the "
    "one being handled. Edit it inside the loop body, or collect what you need into a new "
    "list and output that instead. This is refused rather than ignored because applying it "
    "would mean guessing where the row belongs.")

_WRAPPER_PATH = os.path.join(os.path.dirname(os.path.abspath(__file__)), "wrapper.py")
_ENV_KEYS = (
    "BROKED_SCRIPT",
    "BROKED_CONFIG",
    "BROKED_PARAMS",
    "BROKED_TASK_PARAMS",
    "BROKED_INPUT_NDJSON",
    "BROKED_OUTPUT_NDJSON",
    "BROKED_INPUT_COLUMNS",
    "BROKED_OUTPUT_COLUMNS",
    "BROKED_INPUT_AS",
    "BROKED_INPUT_TABLE",
    "BROKED_OUTPUT_TABLE",
)


_PROGRESS_RE = None

def _forward_captured(sock_file, exec_id, captured, level, skip_last_json=False):
    """Send captured output lines as log frames — except the wrapper's
    #PROGRESS: markers, which become typed progress frames (they were
    emitted and DISCARDED for the whole life of the legacy transport).
    Returns the trailing JSON payload when skip_last_json found one
    (the inline result)."""
    global _PROGRESS_RE
    if _PROGRESS_RE is None:
        import re
        _PROGRESS_RE = re.compile(r"^#PROGRESS:(\d+)\s*(.*)$")
    raw_lines = [l for l in captured.getvalue().splitlines() if l.strip()]
    lines = []
    for line in raw_lines:
        m = _PROGRESS_RE.match(line)
        if m:
            protocol.write_frame(sock_file, protocol.FRAME_PROGRESS,
                                 {"exec_id": exec_id, "percent": int(m.group(1)),
                                  "message": m.group(2)})
        else:
            lines.append(line)
    inline = None
    if skip_last_json and lines:
        try:
            candidate = json.loads(lines[-1])
            if isinstance(candidate, dict) and "columns" in candidate and "rows" in candidate:
                inline = candidate
                lines = lines[:-1]
        except ValueError:
            pass
    for line in lines:
        protocol.write_frame(sock_file, protocol.FRAME_LOG,
                             {"exec_id": exec_id, "level": level, "message": line})
    return inline


def _bundle_import_paths(bundle_dir):
    """The sys.path a task-bundle execution runs under (ADR-031/030):
    the bundle root first, then ONLY the interpreter's standard library —
    never host site-packages/dist-packages, never another bundle's dir,
    never the wrapper's own dir. The manifest file list is the
    authoritative import surface: a file that is not in the bundle is not
    on the path at all, so escaping imports are refused structurally
    rather than by pattern. The wrapper's own Arrow/pandas fast paths
    simply don't resolve here, which is correct — a bundle is
    self-contained (its manifest's file list is its world) and its
    executions fall back to the pure-Python data paths."""
    wrapper_dir = os.path.dirname(os.path.abspath(_WRAPPER_PATH))
    paths = []
    for p in sys.path:
        if not p:
            continue
        if p == bundle_dir:
            continue
        if p == wrapper_dir:
            continue
        low = p.replace("\\", "/").lower()
        if "site-packages" in low or "dist-packages" in low:
            continue
        paths.append(p)
    return [bundle_dir] + paths


def _purge_modules_under(bundle_root, before):
    """Drop, from sys.modules, any module that was imported during this
    execution from under the bundle root.

    sys.modules is keyed by module name, not by import path. The host
    re-extracts the byte-identical bundle to a FRESH directory for every
    execution, so a warm worker that kept the previous run's imports
    would keep their module objects — and the module-level mutable state
    they hold — alive across separate pipeline runs sharing this worker.
    That is exactly the persistent-state footgun the
    fresh-namespace-per-exec design exists to prevent, one layer down, so
    it is cleaned here as symmetrically as sys.path's restore: silently
    carried helper state never survives a run. Only modules absent when
    the execution started (`before`) are candidates, and only those whose
    file sits under the bundle root — stdlib or worker modules imported
    lazily mid-exec are shared safely and left alone. Next execution of
    the same digest imports its helpers from scratch."""
    root = os.path.realpath(bundle_root)
    for name in list(sys.modules):
        if name in before:
            continue
        mod = sys.modules.get(name)
        mfile = getattr(mod, "__file__", None)
        if mfile is None:
            continue
        try:
            under = os.path.commonpath([root, os.path.realpath(mfile)]) == root
        except ValueError:
            under = False
        if under:
            sys.modules.pop(name, None)


def _run_exec(sock_file, msg, wrapper_code, tmpdir):
    exec_id = msg.get("exec_id", "")
    bundle = msg.get("bundle") or {}
    bundle_dir = bundle.get("dir", "")
    saved_path = None
    if bundle_dir:
        # The host has already validated the manifest; this is the
        # worker-side repeat of the two invariants that matter at the
        # mount point: the entry is one of the manifest's files, and it
        # stays inside the bundle root. A violation means the host sent a
        # malformed execution, which is a worker-trust breach — reported
        # as an internal error, not executed.
        root = os.path.realpath(bundle_dir)
        entry = bundle.get("entry", "") or ""
        files = frozenset(bundle.get("files") or [])
        entry_rel = entry.replace("\\", "/")
        script_path = os.path.realpath(os.path.join(root, entry.replace("/", os.sep)))
        if (entry_rel not in files
                or os.path.commonpath([root, script_path]) != root
                or not os.path.isfile(script_path)):
            protocol.write_frame(sock_file, protocol.FRAME_ERROR, {
                "exec_id": exec_id,
                "kind": "internal",
                "message": "refused task bundle execution: entry is not in the manifest file list or escapes the bundle root",
            })
            return
        saved_path = sys.path[:]
        sys.path[:] = _bundle_import_paths(root)
    else:
        script_path = os.path.join(tmpdir, f"user_script_{os.getpid()}.py")
        with open(script_path, "w") as f:
            f.write(msg.get("script", ""))

    inp = msg.get("input") or {}
    out = msg.get("output") or {}
    input_path = inp.get("path", "")
    stdin_payload = "{}"
    inline = inp.get("mode") == "inline"
    if inline:
        # Inline input keeps the v1 stdin contract EXACTLY: rows arrive
        # as a plain list (mutable anywhere, no lazy-rows strictness)
        # and the result returns inline. Only ndjson-mode input gets the
        # file data plane and its streaming semantics — pinned by
        # TestCodeNode_FilterAndTransform, which post-mutates collected
        # rows the way stdin-mode scripts always could.
        input_path = ""
        stdin_payload = json.dumps({
            "columns": inp.get("columns") or [],
            "rows": inp.get("rows") or [],
            "config": msg.get("config") or {},
            "params": msg.get("params") or {},
        }, ensure_ascii=False)

    for key in _ENV_KEYS:
        os.environ.pop(key, None)
    os.environ["BROKED_SCRIPT"] = script_path
    os.environ["BROKED_CONFIG"] = json.dumps(msg.get("config") or {}, ensure_ascii=False)
    os.environ["BROKED_PARAMS"] = json.dumps(msg.get("params") or {}, ensure_ascii=False)
    # ADR-032 declared parameters, kept distinct from "params" (see wrapper.py).
    os.environ["BROKED_TASK_PARAMS"] = json.dumps(msg.get("task_params") or {}, ensure_ascii=False)
    os.environ["BROKED_INPUT_AS"] = inp.get("as") or ""
    table_path = out.get("table_path") or ""
    os.environ["BROKED_OUTPUT_TABLE"] = table_path
    output_path = ""
    if input_path and inp.get("mode") == "arrow":
        os.environ["BROKED_INPUT_TABLE"] = input_path
    elif input_path:
        os.environ["BROKED_INPUT_NDJSON"] = input_path
        columns = inp.get("columns") or []
        if columns:
            os.environ["BROKED_INPUT_COLUMNS"] = json.dumps(columns)
    if not inline:
        output_path = out.get("path") or os.path.join(tmpdir, f"out_{os.getpid()}.ndjson")
        os.environ["BROKED_OUTPUT_NDJSON"] = output_path

    ns = {"__name__": "__main__", "__file__": _WRAPPER_PATH, "__builtins__": __builtins__}
    module_snapshot = set(sys.modules) if bundle_dir else None
    real_stdin, real_stdout, real_stderr = sys.stdin, sys.stdout, sys.stderr
    captured_out, captured_err = io.StringIO(), io.StringIO()
    sys.stdin = io.StringIO(stdin_payload)
    sys.stdout, sys.stderr = captured_out, captured_err
    failure = None
    try:
        exec(wrapper_code, ns)
    except SystemExit as e:
        code = e.code if isinstance(e.code, int) else 1
        if code == 3:
            failure = {"kind": "mutation_after_pass",
                       "message": captured_err.getvalue().strip() or "mutation after the pass was refused"}
        elif code != 0:
            failure = {"kind": "user_exception", "message": f"script exited with status {code}"}
    except MemoryError:
        failure = {"kind": "resource_limit",
                   "message": "script exceeded the memory limit",
                   "traceback": traceback.format_exc()}
    except BaseException as e:  # noqa: BLE001 — every failure becomes a typed frame
        if type(e).__name__ == "_MutationAfterPass":
            failure = {"kind": "mutation_after_pass", "message": _MUTATION_MESSAGE}
        else:
            failure = {"kind": "user_exception", "message": str(e) or type(e).__name__,
                       "traceback": traceback.format_exc()}
    finally:
        sys.stdin, sys.stdout, sys.stderr = real_stdin, real_stdout, real_stderr
        if saved_path is not None:
            sys.path[:] = saved_path
        if module_snapshot is not None:
            try:
                _purge_modules_under(root, module_snapshot)
            except Exception:
                pass
        # The wrapper registers its journal cleanup with atexit, which a
        # long-lived worker never reaches: run and unregister it now so
        # journals from a mutating script don't outlive the execution.
        drop = ns.get("_drop_journals")
        if callable(drop):
            try:
                drop()
            except Exception:
                pass
            try:
                import atexit
                atexit.unregister(drop)
            except Exception:
                pass
        # Only a script this worker wrote to its tmpdir is removed. For a
        # bundle, script_path is the bundle's own entry file: removing it
        # left the next execution of the same extracted bundle (a mapped
        # node's next item) without its entry, refused as "entry is not in
        # the manifest file list" (#1019).
        if not bundle_dir:
            try:
                os.remove(script_path)
            except OSError:
                pass

    inline_result = _forward_captured(sock_file, exec_id, captured_out, "info",
                                      skip_last_json=failure is None)
    _forward_captured(sock_file, exec_id, captured_err, "warning")

    if failure is not None:
        failure["exec_id"] = exec_id
        protocol.write_frame(sock_file, protocol.FRAME_ERROR, failure)
        return

    if ns.get("_out_table") is not None:
        result = {"mode": "table", "path": table_path, "columns": list(ns["_out_cols"]),
                  "rows_written": ns["_out_count"]}
    elif output_path and os.path.exists(output_path) and os.path.getsize(output_path) > 0 and inline_result is None:
        rows_written = 0
        columns = []
        with open(output_path) as f:
            for line in f:
                if line.strip():
                    if rows_written == 0:
                        columns = list(json.loads(line).keys())
                    rows_written += 1
        # The script's declared column order beats first-row key order:
        # _out_cols is what the wrapper resolved for output_data mode,
        # _emit_state["cols"] what emit mode fixed. This replaces the v1
        # sidecar file — the order travels in the result frame.
        declared = ns.get("_out_cols")
        if not declared and isinstance(ns.get("_emit_state"), dict):
            declared = ns["_emit_state"].get("cols")
        result = {"mode": "ndjson", "path": output_path,
                  "columns": list(declared) if declared else columns,
                  "rows_written": rows_written}
    else:
        payload = inline_result or {"columns": [], "rows": []}
        result = {"mode": "inline", "columns": payload.get("columns") or [],
                  "rows": payload.get("rows") or [],
                  "rows_written": len(payload.get("rows") or [])}
    protocol.write_frame(sock_file, protocol.FRAME_RESULT,
                         {"exec_id": exec_id, "output": result})


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--socket", required=True)
    parser.add_argument("--one-shot", action="store_true",
                        help="serve exactly one exec then exit (overflow workers)")
    args = parser.parse_args()

    with open(_WRAPPER_PATH) as f:
        wrapper_code = compile(f.read(), _WRAPPER_PATH, "exec")

    conn = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    conn.connect(args.socket)
    sock_file = conn.makefile("rwb")

    import platform
    protocol.write_frame(sock_file, protocol.FRAME_HELLO, {
        "protocol_version": protocol.PROTOCOL_VERSION,
        "wrapper_version": WRAPPER_VERSION,
        "language": "python",
        "python_version": platform.python_version(),
        "pid": os.getpid(),
    })

    import tempfile
    # In the folder of the socket, which the server removes when this process
    # has ended. The removal below does not run when it is killed.
    tmpdir = tempfile.mkdtemp(prefix="scripts-", dir=os.path.dirname(os.path.abspath(args.socket)))

    served = 0
    try:
        while True:
            frame_type, msg = protocol.read_frame(sock_file)
            if frame_type == protocol.FRAME_SHUTDOWN:
                return
            if frame_type == protocol.FRAME_INIT:
                for module_name in msg.get("warmup") or []:
                    try:
                        __import__(module_name)
                    except Exception:
                        pass
                continue
            if frame_type == protocol.FRAME_EXEC:
                _run_exec(sock_file, msg, wrapper_code, tmpdir)
                served += 1
                if args.one_shot and served >= 1:
                    return
                continue
            raise protocol.ProtocolError(f"unexpected frame {frame_type:#x}")
    except EOFError:
        return
    finally:
        import shutil
        shutil.rmtree(tmpdir, ignore_errors=True)


if __name__ == "__main__":
    main()
