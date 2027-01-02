# The Brokoli code-node wrapper, contract v2 (ADR-029).
#
# This file is the extracted, versioned successor of the Go string
# literal that lived in engine/codenode.go (contract v1). Behavior is
# identical; what changed is the user script's delivery: instead of
# being %-interpolated into this source, it arrives as a file named by
# BROKED_SCRIPT and is compiled and executed in this module's globals,
# so it sees the same names (rows, columns, config, params, emit,
# begin_emit, output_data) the v1 wrapper provided, tracebacks carry
# the user script's own line numbers, and a script containing a
# percent sign can no longer corrupt the wrapper.
#
# The engine embeds this file (go:embed) and materializes it to a
# content-hashed directory at runtime -- per ADR-026 it is never
# installed from PyPI. Tested by the pytest suite in tests/, which CI
# runs alongside the Go suite.

import sys, json, os, re, importlib, itertools
import csv  # not used here: scripts have had the name without an import
from base64 import b64decode as _b64decode, b64encode as _b64encode

# Resource ceilings (ADR-029 P0): applied first, before pyarrow/pandas
# imports, so library allocations count under the cap. RLIMIT_AS is
# address space, not RSS. Absent limits (env unset) leave the process
# unbounded, and platforms without the resource module (Windows) skip
# the whole block.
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

# The files of a run whose rows do not travel over stdin and stdout
_input_ndjson = os.environ.get("BROKED_INPUT_NDJSON", "")
_output_ndjson = os.environ.get("BROKED_OUTPUT_NDJSON", "")
_output_columns = os.environ.get("BROKED_OUTPUT_COLUMNS", "")
_input_columns_env = os.environ.get("BROKED_INPUT_COLUMNS", "")
# One Arrow table: "table" in the first asks for rows to be one, the second is
# its file, and the third the file for a table that the script returns.
_input_as = os.environ.get("BROKED_INPUT_AS", "")
_input_table = os.environ.get("BROKED_INPUT_TABLE", "")
_output_table = os.environ.get("BROKED_OUTPUT_TABLE", "")

# JSON has no bytes, so a cell of them travels as an object with this one key
# and their base64 (BytesMark in pkg/common/binary.go). A script gets and
# returns bytes.
_BYTES_MARK = "$brokoli:bytes"
_QUOTED_MARK = b'"$brokoli:bytes"'

# How much is parsed at once, and how many rows of a list are encoded at once.
_READ_BYTES = 1 << 20
_WRITE_ROWS = 100

def _with_bytes(row):
    """Put the bytes in place of their marks, in row itself."""
    if isinstance(row, dict):
        for _k, _v in row.items():
            if type(_v) is dict and len(_v) == 1 and _BYTES_MARK in _v:
                row[_k] = _b64decode(_v[_BYTES_MARK])
    return row

def _marked(row):
    """The row with each cell of bytes marked: row itself if it has none."""
    if not isinstance(row, dict):
        return row
    cells = {k: {_BYTES_MARK: _b64encode(v).decode("ascii")} for k, v in row.items()
             if isinstance(v, (bytes, bytearray, memoryview))}
    return {**row, **cells} if cells else row

_encoder = json.JSONEncoder(allow_nan=False)

def _reusable_encoder():
    """encode, without the C encoder that JSONEncoder makes for every call.

    That is half of the time it takes to write a small row. The class behind it
    is not in Python's documentation, so encode itself is used if it is not
    there or does not write what encode does.
    """
    try:
        open_values = {}        # finds an object that contains itself
        chunks = json.encoder.c_make_encoder(
            open_values, _encoder.default, json.encoder.encode_basestring_ascii,
            None, ": ", ", ", False, False, False)
        def encode(value):
            if not isinstance(value, dict):
                return _encoder.encode(value)
            try:
                return "".join(chunks(value, 0))
            except BaseException:
                open_values.clear()
                raise
        sample = {"a": [1, 1.5, None, True, "\u00e9\n"], "b": {"c": {}}, 1: []}
        if encode(sample) == _encoder.encode(sample):
            return encode
    except Exception:
        pass
    return _encoder.encode

_strict_dumps = _reusable_encoder()

def _dumps(value):
    """json.dumps, with a NaN or an infinity as the text that the engine gives
    it. JSON has no number for them, and json.dumps writes what is no JSON."""
    try:
        return _strict_dumps(value)
    except ValueError as e:
        if "Out of range float" not in str(e):
            raise
        return _strict_dumps(_floats_as_text(value))

def _floats_as_text(v):
    if isinstance(v, float) and (v != v or v in (float("inf"), float("-inf"))):
        return "NaN" if v != v else "+Inf" if v > 0 else "-Inf"
    if isinstance(v, dict):
        return {k: _floats_as_text(x) for k, x in v.items()}
    if isinstance(v, (list, tuple)):
        return [_floats_as_text(x) for x in v]
    return v

class _RowEncoder:
    """_dumps for the rows of one output.

    Rows without bytes cost nothing extra: only when JSON refuses a row is it
    looked at for bytes, and once one had some, the next are looked at first.
    """
    def __init__(self):
        self.expect_bytes = False
    def __call__(self, row):
        if self.expect_bytes:
            return _dumps(_marked(row))
        try:
            return _dumps(row)
        except TypeError:
            marked = _marked(row)
            if marked is row:
                raise
            self.expect_bytes = True
            return _dumps(marked)

_encode_row = _RowEncoder()

def _encoded(rows):
    """Yield the text of the rows, a line each, and how many it has.

    The rows of a list are encoded in groups, which is faster than one by one.
    Those of a generator are not: the next one may be the same object, changed.
    """
    if type(rows) is not list:
        for row in rows:
            yield _encode_row(row) + "\n", 1
        return
    for at in range(0, len(rows), _WRITE_ROWS):
        group = rows[at:at + _WRITE_ROWS]
        yield _encoded_group(group), len(group)

def _encoded_group(group):
    if not _encode_row.expect_bytes and all(isinstance(row, dict) for row in group):
        try:
            text = _encoder.encode(group)
        except (TypeError, ValueError):
            pass    # bytes, a NaN, or what has no JSON: row by row says which
        else:
            # There is one of these between each two rows. If there are no
            # more, none is inside a row, and all of them can become a line end.
            if text.count("}, {") == len(group) - 1:
                return text[1:-1].replace("}, {", "}\n{") + "\n"
    return "".join([_encode_row(row) + "\n" for row in group])

# Journals outlive the passes that wrote them (they become the file later
# passes read), so the last one is still needed when the script ends. Removing
# them at exit keeps a long-running worker from accumulating one temp file per
# mutating node execution.
_journals = set()

def _drop_journal(path):
    _journals.discard(path)
    try:
        os.remove(path)
    except OSError:
        pass

def _drop_journals():
    for _p in list(_journals):
        _drop_journal(_p)

import atexit
atexit.register(_drop_journals)

class _MutationAfterPass(Exception):
    pass

class _Row(dict):
    """A row that tells its pass when it is written to.

    Reading is a plain dict. Writing marks the pass dirty so the edit is kept
    instead of being discarded the next time the file is read. The pass that
    makes a row sets its _pass.
    """
    __slots__ = ("_pass",)
    def __setitem__(self, k, v):
        self._pass._touched(self); dict.__setitem__(self, k, v)
    def __delitem__(self, k):
        self._pass._touched(self); dict.__delitem__(self, k)
    def update(self, *a, **kw):
        self._pass._touched(self); return dict.update(self, *a, **kw)
    def __ior__(self, other):
        self.update(other); return self
    def setdefault(self, k, d=None):
        self._pass._touched(self); return dict.setdefault(self, k, d)
    def pop(self, *a):
        self._pass._touched(self); return dict.pop(self, *a)
    def popitem(self):
        self._pass._touched(self); return dict.popitem(self)
    def clear(self):
        self._pass._touched(self); return dict.clear(self)

class _Pass:
    """One iteration over the input file.

    State lives here rather than on the view so that nested iteration --
    for a in rows: for b in rows: -- gives each loop its own cursor instead of
    the inner one trampling the outer one's position.

    Only one pass at a time can keep edits in a journal. When a row is edited
    and another pass is open too, the view loads the rows as a list instead.
    """
    def __init__(self, view, src):
        self.view = view
        self.src = src
        self.jf = None          # journal handle, opened on the first edit
        self.jpath = None
        self.live = None        # row currently yielded
        self.nested = None      # that row's line, if it has a list or an object
        self.group = None       # the _Group that row is in
        self.at = -1            # that row's place in the group
        self.emitted = None     # that row's text, if emit wrote it as it is now

    @property
    def index(self):
        """The live row's place among all the rows."""
        return self.group.before + self.at if self.group else -1

    @property
    def live_at(self):
        """The byte offset of the live row's line."""
        return self.group.start + sum(map(len, self.group.lines[:self.at]))

    @property
    def resume_at(self):
        """The byte offset just past the live row's line."""
        return self.live_at + len(self.group.lines[self.at]) if self.group else 0

    def _touched(self, row):
        if row is not self.live:
            # The pass has moved past this row, so there is no correct place
            # to put the edit. Refusing is the only honest answer available:
            # writing it anywhere else would be inventing an ordering.
            raise _MutationAfterPass()
        self.emitted = None
        if self.jf is None:
            self._keep_edits()

    def _keep_edits(self):
        if len(self.view._open) > 1:
            self.view._force()
        else:
            self._open_journal()

    def edited(self):
        """Whether the pass has an edit that is not in the view's file."""
        if self.jf is not None:
            return True
        # A row does not notice an edit inside one of its values.
        return self.nested is not None and _with_bytes(json.loads(self.nested)) != self.live

    def _open_journal(self):
        import tempfile
        fd, jpath = tempfile.mkstemp(prefix="brokoli-rows-", suffix=".ndjson")
        os.close(fd)
        _journals.add(jpath)
        # Rows before the first edit are untouched, so copy their bytes rather
        # than decoding and re-encoding them.
        with open(self.src, "rb") as src, open(jpath, "wb") as dst:
            left = self.live_at
            while left > 0:
                chunk = src.read(min(1 << 20, left))
                if not chunk:
                    break
                dst.write(chunk); left -= len(chunk)
        self.jf = open(jpath, "ab")
        self.jpath = jpath

    def settle(self):
        """Keep the live row if it was edited. It is not the live one after."""
        if self.live is not None and self.view._m is None:
            if self.jf is None and self.edited():
                self._keep_edits()
            if self.jf is not None:
                self.jf.write(((self.emitted or _encode_row(self.live)) + "\n").encode())
            for other in self.view._open:
                if other is not self and other.live is self.live:
                    self.live._pass = other
        self.live = self.nested = self.emitted = None

    def finish(self):
        self.settle()
        if self in self.view._open:
            self.view._open.remove(self)
        if self.jf is None:
            return
        # A pass abandoned early (break) leaves rows unread. They are unchanged
        # but still part of the dataset, so carry them over verbatim.
        if self.view._m is None:
            with open(self.src, "rb") as src:
                src.seek(self.resume_at)
                while True:
                    chunk = src.read(1 << 20)
                    if not chunk:
                        break
                    self.jf.write(chunk)
        self.jf.close(); self.jf = None
        if self.view._m is None:
            self.view._adopt(self.jpath)
        else:
            _drop_journal(self.jpath)   # the list has the edits
        self.jpath = None

class _Group:
    """Some consecutive rows of the input file."""
    __slots__ = ("before", "start", "lines", "rows", "flat")
    def __init__(self, before, start, lines):
        self.before = before    # how many rows come before it
        self.start = start      # the byte offset of its first line
        self.lines = lines
        text = b"[" + b",".join(lines) + b"]"
        self.rows = json.loads(text)
        if len(self.rows) != len(lines):
            raise ValueError("a line of the input is not one JSON value")
        if _QUOTED_MARK in text:
            for row in self.rows:
                _with_bytes(row)
        # Whether no row has a list or an object in it.
        self.flat = text.count(b"[") == 1 and text.count(b"{") == len(lines)

def _groups(path, start=0):
    """Yield the rows of the file from the byte offset start, in groups.

    Lines are parsed about a megabyte at a time. That is twice as fast as a
    call per line, and the rows share one copy of each column's name.
    """
    before = 0
    with open(path, "rb") as f:
        f.seek(start)
        while True:
            read = f.readlines(_READ_BYTES)
            if not read:
                return
            size = sum(map(len, read))
            lines = [line for line in read if not line.isspace()]
            if len(lines) != len(read):
                # A blank line counts as the end of the one before it, so that
                # the lines still add up to what was read.
                lines, first = [], start
                for line in read:
                    if not line.isspace():
                        lines.append(line)
                    elif lines:
                        lines[-1] += line
                    else:
                        first += len(line)
                if lines:
                    yield _Group(before, first, lines)
            else:
                yield _Group(before, start, lines)
            before += len(lines)
            start += size

def _rows_from(path, start=0):
    return [row for group in _groups(path, start) for row in group.rows]

class _InList:
    """The _pass of a row that is in the list _LazyRows loaded: an edit of
    the row is an edit of the list, whenever it is made."""
    jf = None
    @staticmethod
    def _touched(row):
        pass

class _LazyRows:
    """A disk-backed, re-iterable, MUTABLE view of the input.

    Iterating streams the NDJSON file in constant memory, and
    every fresh iteration is a fresh pass over the file -- so a script that
    loops over rows twice still works. Anything else that a list can do, such
    as len(rows), rows[i] or rows.sort(), loads the whole list first. A loop
    that is running when that happens goes on in the list, which has its edits
    so far.

    Mutations survive. A row written to during a pass is journaled to disk as
    the pass moves past it, and the journal becomes the file later passes
    read, so the ordinary idiom

        for r in rows:
            r["name"] = r["name"].upper()
        output_data = {"columns": columns, "rows": rows}

    means what it says. It used to silently produce the ORIGINAL rows: the
    mutated dicts were dropped at the end of the pass and the output re-read
    the untouched file, with nothing reporting it.

    The cost is disk, paid only by scripts that actually mutate -- a read-only
    pass never opens a journal. Memory stays constant either way, which is the
    point: the alternative is holding the whole dataset just to keep the edits.
    """
    def __init__(self, path):
        self._path = path
        self._m = None
        self._owned = None      # a journal this view created and may delete
        self._open = []         # the passes that have not ended

    def _adopt(self, jpath):
        old = self._owned
        self._path = jpath
        self._owned = jpath
        if old:
            _drop_journal(old)

    def __iter__(self):
        if self._m is not None:
            return iter(self._m)
        return self._stream()

    def _stream(self):
        if self._m is not None or any(p.edited() for p in self._open):
            yield from self._force()
            return
        p = _Pass(self, self._path)
        self._open.append(p)
        try:
            for p.group in _groups(p.src):
                p.at = -1
                flat = p.group.flat
                for data in p.group.rows:
                    p.at += 1
                    row = self._shared(p) if len(self._open) > 1 else None
                    if row is None:
                        row = _Row(data)
                        row._pass = p
                    p.live = row
                    if not flat:
                        line = p.group.lines[p.at]
                        p.nested = line if b"[" in line or line.find(b"{", 1) > 0 else None
                    yield row
                    p.settle()
                    if self._m is not None:
                        yield from itertools.islice(self._m, p.index + 1, None)
                        return
        finally:
            p.finish()

    def _shared(self, p):
        """The row that p is at, if another loop is at it too: an edit in one
        is seen in the other."""
        at = p.index
        return next((q.live for q in self._open if q is not p and q.live is not None and q.index == at), None)

    def _copy_to(self, path):
        """Write the rows to path as they are in the file, and count them."""
        for p in list(self._open):  # an iterator the script still holds
            p.finish()
        n = 0
        with open(self._path, "rb") as src, open(path, "wb") as dst:
            for line in src:
                if not line.isspace():
                    dst.write(line)
                    n += 1
        return n

    def _force(self):
        """Load the rows as a list, with the edits of the open passes."""
        if self._m is None:
            journaled = next((p for p in self._open if p.jf is not None), None)
            if journaled is None:
                m = _rows_from(self._path)
            else:
                journaled.jf.flush()
                m = _rows_from(journaled.jpath)
                m.append(journaled.live)
                m += _rows_from(journaled.src, journaled.resume_at)
            # The row a loop is at goes into the list itself, so that what the
            # loop does to it next is not lost.
            for p in self._open:
                m[p.index] = p.live
                p.live._pass = _InList
            self._m = m
        return self._m
    def __bool__(self):
        if self._m is not None:
            return bool(self._m)
        for _ in self:
            return True
        return False
    def __iadd__(self, more):
        self.extend(more)
        return self
    def __imul__(self, n):
        self[:] = self * n
        return self
    def __radd__(self, before):
        return before + self._force()

def _of_the_list(name):
    method = getattr(list, name)
    def call(self, *args, **kwargs):
        # list + rows and rows == rows need a list on both sides.
        args = [a._force() if isinstance(a, _LazyRows) else a for a in args]
        return method(self._force(), *args, **kwargs)
    return call

for _name in ("__len__", "__getitem__", "__setitem__", "__delitem__", "__reversed__",
              "__add__", "__mul__", "__rmul__", "__eq__", "__repr__",
              "append", "clear", "copy", "count", "extend", "index", "insert",
              "pop", "remove", "reverse", "sort"):
    setattr(_LazyRows, _name, _of_the_list(_name))

def _brokoli_excepthook(etype, value, tb):
    if etype is _MutationAfterPass:
        sys.stderr.write(
            "BROKOLI_ERROR: a row was modified after the loop that read it had already moved on.\n"
            "Rows stream from disk one at a time, so an edit has to be made while the row is the\n"
            "one being handled. Edit it inside the loop body, or collect what you need into a new\n"
            "list and output that instead. This is refused rather than ignored because applying it\n"
            "would mean guessing where the row belongs.\n")
        sys.exit(3)
    sys.__excepthook__(etype, value, tb)
sys.excepthook = _brokoli_excepthook
# Read input — NDJSON mode attaches lazily (constant memory until the
# script itself demands otherwise via len()/indexing)
if _input_table:
    import brokoli_tables
    rows = brokoli_tables.read_table(_input_table)
    columns = rows.column_names
elif _input_ndjson:
    rows = _LazyRows(_input_ndjson)
    if _input_columns_env:
        columns = json.loads(_input_columns_env)
    else:
        columns = []
        for _first in rows:
            columns = list(_first.keys())
            break
    print("#PROGRESS:5 Input attached lazily via NDJSON (constant memory)", file=sys.stderr)
else:
    _raw = sys.stdin.read()
    input_data = json.loads(_raw) if _raw.strip() else {"columns": [], "rows": [], "config": {}, "params": {}}
    columns = input_data.get("columns", [])
    rows = input_data.get("rows", [])
    if _QUOTED_MARK.decode() in _raw:
        for _row in rows:
            _with_bytes(_row)
if _input_as == "table" and not _input_table:
    # No rows, or values that the engine has no Arrow type for.
    import brokoli_tables
    rows = brokoli_tables.table_of_rows(rows, columns)
    columns = rows.column_names

# Config and params via env
_config_json = os.environ.get("BROKED_CONFIG", "{}")
_params_json = os.environ.get("BROKED_PARAMS", "{}")
config = json.loads(_config_json)
params = json.loads(_params_json)

# ADR-032 section 7 declared parameters, resolved and type-checked by the
# server before the run started. Deliberately a SEPARATE binding from
# `params` above, not merged into it: models.Pipeline.Parameters is
# documented as "distinct from the legacy Params above and never silently
# merged with it", and the two differ in kind -- `params` values are
# always strings, these keep the type they were declared with (a float
# stays a float). Empty when the pipeline declares none, which is every
# pipeline that predates ADR-032.
parameters = json.loads(os.environ.get("BROKED_TASK_PARAMS", "{}"))

# Streaming output (ADR-019 Milestone 1.5): emit(row) writes straight to
# the output file, one row at a time — a script that emits instead of
# building a list holds no output in memory at all. Column order for
# emitted output is the first emitted row's own key order (Python dicts
# preserve insertion order); output_data is ignored once emit() is used.
# "few" is the text of the rows of a script that has no file for its output,
# since its input was a few rows too.
_emit_state = {"f": None, "few": [], "count": 0, "cols": None, "mode": False}

# A preview keeps the first rows of each step, so a script that emits stops
# once it has emitted them (the server sets this in a preview only). A
# BaseException, so a script's own `except Exception` does not swallow it.
class _BrokoliPreviewHasRows(BaseException):
    pass
# config may be None (a step with no settings), so read it defensively.
try:
    _preview_rows = int((config if isinstance(config, dict) else {}).get("_brokoli_preview_rows") or 0)
except (TypeError, ValueError):
    _preview_rows = 0
def begin_emit(columns=None):
    """Declare emit-mode output explicitly. Optional before emit() when at
    least one row will be emitted — but a filter that might match nothing
    MUST call this, or its zero-emit case falls back to the passthrough
    default and outputs the entire input. Also fixes the column order
    instead of inferring it from the first emitted row."""
    _emit_state["mode"] = True
    if columns is not None:
        _emit_state["cols"] = list(columns)
def _print_result(text):
    """Print the result on a line of its own, also after a print(end="")."""
    print("\n" + text)


def emit(row):
    if not _emit_state["mode"]:
        begin_emit()
    _text = _encode_row(row)    # now: the script may change the row afterwards
    _pass = getattr(row, "_pass", None)
    if _pass is not None and _pass.jf and _pass.live is row and "[" not in _text and _text.find("{", 1) < 0:
        # The pass has edits, so it writes this row too. A row does not notice an
        # edit inside one of its values, so not if it has a list or an object.
        _pass.emitted = _text
    if not _output_ndjson:
        _emit_state["few"].append(_text)
    else:
        if _emit_state["f"] is None:
            _emit_state["f"] = open(_output_ndjson, 'w')
        _emit_state["f"].write(_text + '\n')
    if _emit_state["cols"] is None:
        try:
            _emit_state["cols"] = list(row.keys())
        except AttributeError:
            _emit_state["cols"] = []
    _emit_state["count"] += 1
    if _preview_rows and _emit_state["count"] >= _preview_rows:
        raise _BrokoliPreviewHasRows()

# Output defaults to passthrough
output_data = {"columns": columns, "rows": rows}

_script_path = os.environ.get("BROKED_SCRIPT", "")
if _script_path:
    with open(_script_path) as _f:
        _brokoli_user_source = _f.read()
    if _input_ndjson and int(os.environ.get("BROKED_LIMIT_MEMORY_MB", "0") or 0) <= 0:
        # The wrapper once used these itself for input from a file, so a script
        # may use the names without an import. They take a second or more to
        # load: only for a script that has the name. Not under a memory limit,
        # where loading numpy can end the process (ADR-029).
        for _name, _library in (("pyarrow", "pyarrow"), ("pa_csv", "pyarrow.csv"), ("pd", "pandas")):
            if re.search(r"\b%s\b" % _name, _brokoli_user_source):
                try:
                    globals()[_name] = importlib.import_module(_library)
                except Exception:
                    pass
    try:
        exec(compile(_brokoli_user_source, "<code-node>", "exec"))
    except _BrokoliPreviewHasRows:
        pass

# Write output. A table has its own columns, so it needs no dict around it.
_out_table = output_data.get("rows") if isinstance(output_data, dict) else output_data
if _emit_state["mode"] or not hasattr(_out_table, "__arrow_c_stream__"):
    _out_table = None
if _out_table is None and not _emit_state["mode"] and not isinstance(output_data, dict):
    raise TypeError(
        'output_data must be a dict with the columns and the rows, such as '
        '{"columns": columns, "rows": rows}, and it is a %s'
        % ("list" if isinstance(output_data, _LazyRows) else type(output_data).__name__))
if _emit_state["mode"]:
    if _emit_state["f"] is not None:
        _emit_state["f"].close()
    if _emit_state["f"] is None:
        # Few rows, or none, which is a real, intentional result (a filter that
        # matched nothing): they travel as stdout JSON, without a file.
        _print_result('{"columns": %s, "rows": [%s]}' % (json.dumps(_emit_state["cols"] or []), ", ".join(_emit_state["few"])))
    else:
        if _output_columns:
            with open(_output_columns, 'w') as _f:
                json.dump(list(_emit_state["cols"] or []), _f)
        print(f"#PROGRESS:95 Wrote {_emit_state['count']} rows via emit", file=sys.stderr)
    _out_rows = None  # emitted output wins; skip every branch below
    _out_cols = []
elif _out_table is not None:
    if not _output_table:
        raise RuntimeError("this server gave the script no file for a table: return rows")
    import brokoli_tables
    with open(_output_table, "wb") as _f:
        _out_cols, _out_count = brokoli_tables.write_table(_f, _out_table)
    _out_rows = None
    print(f"#PROGRESS:95 Wrote {_out_count} rows as a table", file=sys.stderr)
else:
    _out_cols = output_data.get("columns", columns)
    _out_rows = output_data.get("rows", [])

if _emit_state["mode"] or _out_table is not None:
    pass
elif _output_ndjson and _out_rows is not None:
    # Iterated, not len()'d: _out_rows may be a list, a generator (a
    # fully-streaming script), or the untouched lazy passthrough — all
    # write in constant memory here. The lazy one is a file already.
    _written = 0
    if isinstance(_out_rows, _LazyRows) and _out_rows._m is None:
        _written = _out_rows._copy_to(_output_ndjson)
    else:
        if isinstance(_out_rows, _LazyRows):
            _out_rows = _out_rows._m
        with open(_output_ndjson, 'w') as _f:
            for _text, _n in _encoded(_out_rows):
                _f.write(_text)
                _written += _n
    if _written == 0:
        # Preserve the original contract exactly: no rows means no NDJSON
        # file, and the result travels as stdout JSON instead.
        os.remove(_output_ndjson)
        _print_result(json.dumps({"columns": list(_out_cols) if _out_cols is not None else [], "rows": []}))
    else:
        if _output_columns:
            # Column-order sidecar: NDJSON rows are JSON objects, whose key
            # order Go recovers from a map (arbitrary). The script's own
            # declared column order in output_data["columns"] survives via
            # this file instead of being lost the way plain file mode always
            # lost it.
            with open(_output_columns, 'w') as _f:
                json.dump(list(_out_cols), _f)
        print(f"#PROGRESS:95 Wrote {_written} rows via NDJSON", file=sys.stderr)
else:
    _rows_val = output_data.get("rows", [])
    if not isinstance(_rows_val, list):
        output_data["rows"] = [r for r in _rows_val]
    try:
        _printed = _dumps(output_data)
    except TypeError:
        _printed = _dumps({**output_data, "rows": [_marked(r) for r in output_data["rows"]]})
    _print_result(_printed)
