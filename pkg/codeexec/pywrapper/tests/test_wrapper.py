"""Contract tests for the code-node wrapper, from the Python side.

These mirror the Go engine's pinned behaviors (engine/codenode_test.go,
engine/lazyrows_mutation_test.go, engine/stream_exec_test.go) so a
wrapper edit fails here — as Python, with Python tracebacks — before it
fails as a byte-diff inside a Go test. Run with pytest from this
directory's parent (CI does).
"""

import base64
import copy
import json
import os
import subprocess
import sys
import tempfile
from pathlib import Path

import pytest

WRAPPER = str(Path(__file__).resolve().parent.parent / "wrapper.py")


@pytest.fixture(scope="session", autouse=True)
def temporary_files_go_away():
    """Everything the tests put in a temporary directory goes when they end."""
    with tempfile.TemporaryDirectory(prefix="brk-wrapper-tests-") as root:
        before, tempfile.tempdir = tempfile.tempdir, root
        yield
        tempfile.tempdir = before


def changed_wrapper(*changes):
    """A copy of the wrapper with each (old, new) text replaced."""
    source = Path(WRAPPER).read_text()
    for old, new in changes:
        assert source.count(old) == 1, old
        source = source.replace(old, new)
    path = os.path.join(tempfile.mkdtemp(prefix="brk-wrap-test-"), "wrapper.py")
    with open(path, "w") as f:
        f.write(source)
    return path


def small_groups():
    """The wrapper with groups of two or three rows, not of thousands."""
    return changed_wrapper(("_READ_BYTES = 1 << 20", "_READ_BYTES = 20"), ("_WRITE_ROWS = 100", "_WRITE_ROWS = 2"))


def run_wrapper(script, *, stdin=None, env=None, tmp=None, wrapper=WRAPPER):
    """Execute the wrapper with `script` as the user script."""
    tmp = tmp or tempfile.mkdtemp(prefix="brk-wrap-test-")
    script_path = os.path.join(tmp, "user_script.py")
    with open(script_path, "w") as f:
        f.write(script)
    full_env = {
        "PATH": os.environ.get("PATH", ""),
        "BROKED_SCRIPT": script_path,
        "BROKED_CONFIG": "{}",
        "BROKED_PARAMS": "{}",
    }
    if env:
        full_env.update(env)
    return subprocess.run(
        [sys.executable, wrapper],
        input=stdin if stdin is not None else "{}",
        capture_output=True,
        text=True,
        env=full_env,
    )


def stdin_payload(rows, columns=None):
    return json.dumps({
        "columns": columns or (list(rows[0].keys()) if rows else []),
        "rows": rows,
        "config": {},
        "params": {},
    })


def write_ndjson(tmp, rows):
    path = os.path.join(tmp, "in.ndjson")
    with open(path, "w") as f:
        for row in rows:
            f.write(json.dumps(row) + "\n")
    return path


# ── stdin (small data) mode ────────────────────────────────────────────

def test_stdin_passthrough():
    r = run_wrapper("", stdin=stdin_payload([{"a": 1}, {"a": 2}]))
    assert r.returncode == 0, r.stderr
    out = json.loads(r.stdout)
    assert out == {"columns": ["a"], "rows": [{"a": 1}, {"a": 2}]}


def test_stdin_transform_sees_wrapper_globals():
    script = 'output_data = {"columns": columns, "rows": [{"a": r["a"] * 2} for r in rows]}'
    r = run_wrapper(script, stdin=stdin_payload([{"a": 21}]))
    assert r.returncode == 0, r.stderr
    assert json.loads(r.stdout)["rows"] == [{"a": 42}]


def test_config_and_params_arrive_via_env():
    script = 'output_data = {"columns": ["v"], "rows": [{"v": config["k"] + params["p"]}]}'
    r = run_wrapper(
        script,
        stdin=stdin_payload([]),
        env={"BROKED_CONFIG": '{"k": "con"}', "BROKED_PARAMS": '{"p": "fig"}'},
    )
    assert r.returncode == 0, r.stderr
    assert json.loads(r.stdout)["rows"] == [{"v": "config"}]


def test_user_traceback_names_the_user_script():
    r = run_wrapper("raise ValueError('boom')", stdin=stdin_payload([]))
    assert r.returncode != 0
    assert "boom" in r.stderr
    # Contract v2: user errors point at the user script, not the wrapper.
    assert "<code-node>" in r.stderr


# ── NDJSON (file) mode: lazy rows ──────────────────────────────────────

def test_lazy_rows_reiterate_and_len_materializes():
    tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
    inp = write_ndjson(tmp, [{"a": i} for i in range(5)])
    out = os.path.join(tmp, "out.ndjson")
    script = """
first = [r["a"] for r in rows]
second = [r["a"] for r in rows]
assert first == second == [0, 1, 2, 3, 4], (first, second)
assert len(rows) == 5
output_data = {"columns": columns, "rows": rows}
"""
    r = run_wrapper(script, tmp=tmp, env={
        "BROKED_INPUT_NDJSON": inp,
        "BROKED_OUTPUT_NDJSON": out,
        "BROKED_INPUT_COLUMNS": '["a"]',
    })
    assert r.returncode == 0, r.stderr
    written = [json.loads(l) for l in open(out) if l.strip()]
    assert written == [{"a": i} for i in range(5)]


def test_live_row_mutation_persists_and_journals_are_cleaned():
    tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
    inp = write_ndjson(tmp, [{"name": "ada"}, {"name": "grace"}])
    out = os.path.join(tmp, "out.ndjson")
    script = """
for r in rows:
    r["name"] = r["name"].upper()
output_data = {"columns": columns, "rows": rows}
"""
    r = run_wrapper(script, tmp=tmp, env={
        "BROKED_INPUT_NDJSON": inp,
        "BROKED_OUTPUT_NDJSON": out,
        "BROKED_INPUT_COLUMNS": '["name"]',
        "TMPDIR": tmp,
    })
    assert r.returncode == 0, r.stderr
    written = [json.loads(l)["name"] for l in open(out) if l.strip()]
    assert written == ["ADA", "GRACE"]
    leftovers = [p for p in os.listdir(tmp) if p.startswith("brokoli-rows-")]
    assert leftovers == [], f"journals leaked: {leftovers}"


def test_mutation_after_the_pass_refuses_with_exit_3():
    tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
    inp = write_ndjson(tmp, [{"a": 1}, {"a": 2}])
    out = os.path.join(tmp, "out.ndjson")
    script = """
kept = []
for r in rows:
    kept.append(r)
kept[0]["a"] = 99
"""
    r = run_wrapper(script, tmp=tmp, env={
        "BROKED_INPUT_NDJSON": inp,
        "BROKED_OUTPUT_NDJSON": out,
        "BROKED_INPUT_COLUMNS": '["a"]',
    })
    assert r.returncode == 3, (r.returncode, r.stderr)
    assert "BROKOLI_ERROR" in r.stderr


# Up to 10,000 rows a script gets a plain list, and from there on the lazy
# view of a file. The number of rows must not change what a script does, so
# these run on both and must give the same.

EDITS = {
    "every row": "for r in rows: r['b'] = r['a'] * 2",
    "one row, then break": """
for r in rows:
    if r['a'] == 1:
        r['a'] = 10
        break""",
    "break after the edited row": """
for r in rows:
    if r['a'] == 0: r['a'] = 10
    if r['a'] == 2: break""",
    "with |=": "for r in rows: r |= {'b': 1}",
    "inside an object": "for r in rows: r['o']['c'] = r['a']",
    "inside a list": "for r in rows: r['l'].append(r['a'])",
    "with len(rows)": "for i, r in enumerate(rows): r['share'] = (i + 1) / len(rows)",
    "with rows[i] after some edits": """
for i, r in enumerate(rows):
    r['b'] = 1
    if i > 1: r['before'] = rows[i - 1]['b']""",
    "of another row": "for i, r in enumerate(rows): rows[0]['last'] = i",
    "with a second loop that reads": """
for r in rows:
    r['a'] += 1
    r['sum'] = sum(q['a'] for q in rows)""",
    "with a second loop that edits": """
for r in rows:
    for q in rows: q['n'] = q.get('n', 0) + 1
    r['b'] = 1""",
    "inside an object, with a second loop": """
for r in rows:
    for q in rows: q['o']['c'] = q['a']
    r['b'] = 1""",
    "of the row of the outer loop": """
for r in rows:
    for q in rows:
        if q['a'] == 3: r['b'] = 1""",
    "of a row that another loop left": """
for r in rows:
    if r['a'] == 0:
        it = iter(rows)
        first = next(it)
    if r['a'] == 2: first['b'] = 1""",
    "through an iterator alone": """
it = iter(rows)
next(it)['b'] = 1""",
    "through an iterator that stays open": """
it = iter(rows)
next(it)['b'] = 1
for r in rows: r['c'] = 2""",
    "of rows kept after len(rows)": """
n = len(rows)
kept = [r for r in rows]
kept[1]['b'] = n""",
    "with sort": "rows.sort(key=lambda r: -r['a'])",
    "with sort in a loop that edits": """
for r in rows:
    r['b'] = 1
    if r['a'] == 1: rows.sort(key=lambda r: -r['a'])""",
    "with reverse": "rows.reverse()",
    "with append and a later edit": """
rows.append({'a': 9})
for r in rows: r['b'] = r['a']""",
    "with append in a loop": """
for r in rows:
    if r['a'] < 2: rows.append({'a': r['a'] + 10})""",
    "with extend and insert": """
rows.extend([{'a': 7}, {'a': 8}])
rows.insert(0, {'a': 6})""",
    "with pop and remove": """
gone = rows.pop()
rows.remove({'a': 1})
rows[0]['gone'] = gone['a']""",
    "with a row or a slice replaced or deleted": """
rows[0] = {'a': 5}
rows[1:3] = [{'a': 6}]
del rows[-1]""",
    "with +=": """
same = rows
rows += [{'a': 7}]
rows += rows
rows *= 2
assert same is rows""",
    "with clear": """
rows.clear()
assert not rows
rows.append({'a': 1})""",
    "with +, * and copy": """
more = rows + [{'a': 5}]
more = [{'a': 6}] + more + rows * 2 + 1 * rows
assert rows.copy() == rows and rows == rows.copy() and rows == rows and rows != more
rows.copy().clear()
rows = more + (rows + rows)""",
    "with questions": """
rows[0]['b'] = [rows.count({'a': 1}), rows.index({'a': 2}), {'a': 3} in rows,
                [r['a'] for r in reversed(rows)], str(rows), rows == []]""",
}


def test_the_rows_of_a_file_can_do_what_a_list_can():
    r = run_wrapper("""
# "in" reads the rows one by one, so it needs no method.
missing = {name for name in dir(list) if not hasattr(rows, name)}
assert missing <= {"__contains__", "__class_getitem__"}, missing
""", env={"BROKED_INPUT_NDJSON": write_ndjson(tempfile.mkdtemp(prefix="brk-wrap-test-"), [{"a": 1}])})
    assert r.returncode == 0, r.stderr


@pytest.mark.parametrize("lazy", [False, True], ids=["list", "file"])
@pytest.mark.parametrize("script, kind", [("rows", "list"), ("[1]", "list"), ("None", "NoneType")])
def test_an_output_without_columns_and_rows_is_explained(script, kind, lazy):
    data, tmp = [{"a": 1}], tempfile.mkdtemp(prefix="brk-wrap-test-")
    r = run_wrapper("output_data = " + script, stdin=None if lazy else stdin_payload(data),
                    env={"BROKED_INPUT_NDJSON": write_ndjson(tmp, data)} if lazy else None)
    assert r.returncode == 1
    assert ('TypeError: output_data must be a dict with the columns and the rows, such as '
            '{"columns": columns, "rows": rows}, and it is a ' + kind) in r.stderr


@pytest.mark.parametrize("script", EDITS.values(), ids=EDITS.keys())
def test_edits_do_not_depend_on_how_the_rows_arrive(script):
    tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
    data = [{"a": i} for i in range(4)]
    for row in data:
        if "['o']" in script:
            row["o"] = {"c": "\u00e9"}
        if "['l']" in script:
            row["l"] = []
    script += "\noutput_data = {'columns': columns, 'rows': rows}\n"
    as_list = run_wrapper(script, stdin=stdin_payload(data))
    assert as_list.returncode == 0, as_list.stderr
    out = os.path.join(tmp, "out.ndjson")
    r = run_wrapper(script, tmp=tmp, env={
        "BROKED_INPUT_NDJSON": write_ndjson(tmp, data),
        "BROKED_OUTPUT_NDJSON": out,
        "TMPDIR": tmp,
    }, wrapper=small_groups())
    assert r.returncode == 0, r.stderr
    assert r.stderr.count("Exception") == 0, r.stderr
    assert [json.loads(l) for l in open(out)] == json.loads(as_list.stdout)["rows"]
    assert not [p for p in os.listdir(tmp) if p.startswith("brokoli-rows-")]


def test_an_edit_and_a_break_keep_the_lines_around_them():
    # A blank line is no row, and is kept where rows are copied as bytes.
    lines = ["", '{"a": 0}', "", " ", '{"a": 1}', "", " ", '{"a": 2, "l": []}', '{"a": 3}', "", '{"a": 4}', '{"a": 5}']
    for at in range(6):
        tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
        inp, out = os.path.join(tmp, "in.ndjson"), os.path.join(tmp, "out.ndjson")
        with open(inp, "w") as f:
            f.write("\n".join(lines))
        r = run_wrapper("""
seen = []
for r in rows:
    seen.append(r["a"])
    if r["a"] == %d:
        r["b"] = seen
        break
output_data = {"columns": columns, "rows": [*rows]}
""" % at, tmp=tmp, env={"BROKED_INPUT_NDJSON": inp, "BROKED_OUTPUT_NDJSON": out}, wrapper=small_groups())
        assert r.returncode == 0, r.stderr
        want = [json.loads(line) for line in lines if line.strip()]
        want[at]["b"] = list(range(at + 1))
        with open(out) as f:
            assert [json.loads(line) for line in f] == want


def test_only_the_last_journal_stays_on_disk():
    # Each has the size of the input.
    tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
    r = run_wrapper("""
import tempfile
journals = lambda: len([p for p in os.listdir(tempfile.gettempdir()) if p.startswith("brokoli-rows-")])
for r in rows: r["a"] = 1
for r in rows: r["a"] = 2
assert journals() == 1, journals()
for r in rows:
    r["a"] = 3
    len(rows)
assert journals() == 1, journals()
output_data = {"columns": columns, "rows": []}
""", tmp=tmp, env={"BROKED_INPUT_NDJSON": write_ndjson(tmp, [{"a": 0}]), "TMPDIR": tmp})
    assert r.returncode == 0, r.stderr


def test_an_edit_and_a_break_keep_the_rest_of_a_large_file():
    # More than is read or copied at once, and nearly all of it characters of
    # three bytes, so that some lie across a border.
    tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
    data = [{"a": i, "n": "\u4e2d" * (90 + i % 5)} for i in range(20000)]
    inp, out = os.path.join(tmp, "in.ndjson"), os.path.join(tmp, "out.ndjson")
    with open(inp, "w", encoding="utf-8") as f:
        for row in data:
            f.write(json.dumps(row, ensure_ascii=False) + "\n\n")
    r = run_wrapper("""
for r in rows:
    r["a"] = -1
    break
output_data = {"columns": columns, "rows": rows}
""", tmp=tmp, env={"BROKED_INPUT_NDJSON": inp, "BROKED_OUTPUT_NDJSON": out})
    assert r.returncode == 0, r.stderr
    data[0]["a"] = -1
    with open(out, encoding="utf-8") as f:
        assert [json.loads(l) for l in f] == data


def mark(value):
    """A cell of bytes, the way the engine writes it."""
    return {"$brokoli:bytes": base64.b64encode(value).decode()}


BYTES = [bytes(range(256)), b"", b"abc", None]
BYTES_SCRIPTS = {
    "untouched": "pass",
    "read": """
got = [r["v"] for r in rows]
assert got == [bytes(range(256)), b"", b"abc", None], got""",
    "read one by one": """
for r in rows:
    assert r["v"] is None or type(r["v"]) is bytes, r""",
    "edited": """
for r in rows:
    if r["v"] is not None:
        r["v"] = r["v"][::-1]""",
    "edited in some rows": """
for r in rows:
    if r["v"] == b"abc":
        r["v"] = bytearray(b"\\xff")
        break""",
    "a value next to it": """
for r in rows:
    r["o"]["n"] += 1""",
    "a list": "rows = [{**r, 'w': memoryview(b'\\x00')} for r in rows]",
    "a generator": "rows = ({'v': b'\\xff' if r['v'] is None else 'text'} for r in rows)",
}


@pytest.mark.parametrize("script", BYTES_SCRIPTS.values(), ids=BYTES_SCRIPTS.keys())
def test_a_binary_cell_is_bytes(script):
    data = [{"v": v, "o": {"n": i}} for i, v in enumerate(BYTES)]
    marked = [{**r, "v": r["v"] if r["v"] is None else mark(r["v"])} for r in data]
    names = {"rows": copy.deepcopy(data)}
    exec(script, names)
    want = [{k: mark(bytes(v)) if isinstance(v, (bytes, bytearray, memoryview)) else v
             for k, v in r.items()} for r in names["rows"]]

    script += "\noutput_data = {'columns': columns, 'rows': rows}\n"
    r = run_wrapper(script, stdin=stdin_payload(marked))
    assert r.returncode == 0, r.stderr
    assert json.loads(r.stdout)["rows"] == want
    tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
    out = os.path.join(tmp, "out.ndjson")
    r = run_wrapper(script, tmp=tmp, env={"BROKED_INPUT_NDJSON": write_ndjson(tmp, marked), "BROKED_OUTPUT_NDJSON": out})
    assert r.returncode == 0, r.stderr
    with open(out) as f:
        assert [json.loads(l) for l in f] == want


def test_bytes_can_be_emitted():
    tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
    out = os.path.join(tmp, "out.ndjson")
    r = run_wrapper("emit({'v': 'a'})\nemit({'v': b'\\xff'})\nemit({'v': 1})", tmp=tmp, env={"BROKED_OUTPUT_NDJSON": out})
    assert r.returncode == 0, r.stderr
    with open(out) as f:
        assert [json.loads(l)["v"] for l in f] == ["a", mark(b"\xff"), 1]


@pytest.mark.parametrize("cell", ["{'inside': b'a'}", "[b'a']", "{1}"])
def test_what_no_cell_can_hold_is_refused(cell):
    script = "output_data = {'columns': ['v'], 'rows': [{'v': b'a'}, {'v': %s}]}" % cell
    for env in ({}, {"BROKED_OUTPUT_NDJSON": os.path.join(tempfile.mkdtemp(prefix="brk-wrap-test-"), "out.ndjson")}):
        r = run_wrapper(script, env=env)
        assert r.returncode == 1
        assert "is not JSON serializable" in r.stderr


NOT_FINITE = """
nan, inf = float("nan"), float("inf")
made = [{"v": nan, "b": None}, {"v": 1.5, "b": b"a"}, {"v": [inf, {"x": -inf}], "b": b"b"}, {"v": (nan,), "b": None}]
"""


@pytest.mark.parametrize("script", [
    "output_data = {'columns': ['v', 'b'], 'rows': made}",
    "output_data = {'columns': ['v', 'b'], 'rows': (r for r in made)}",
    "for r in made: emit(r)",
])
def test_a_nan_is_written_as_text(script):
    want = [{"v": "NaN", "b": None}, {"v": 1.5, "b": mark(b"a")}, {"v": ["+Inf", {"x": "-Inf"}], "b": mark(b"b")},
            {"v": ["NaN"], "b": None}]
    out = os.path.join(tempfile.mkdtemp(prefix="brk-wrap-test-"), "out.ndjson")
    r = run_wrapper(NOT_FINITE + script, env={"BROKED_OUTPUT_NDJSON": out})
    assert r.returncode == 0, r.stderr
    with open(out) as f:
        assert [json.loads(l) for l in f] == want
    if "emit" not in script:
        r = run_wrapper(NOT_FINITE + script)
        assert r.returncode == 0, r.stderr
        assert json.loads(r.stdout)["rows"] == want
        r = run_wrapper(NOT_FINITE + "output_data = {'columns': ['v'], 'rows': made[:1]}")
        assert r.returncode == 0, r.stderr
        assert json.loads(r.stdout)["rows"] == want[:1]


# What a list writes in groups must be what a generator writes row by row, and
# what both write without the C encoder.
ROWS = """
one = {"a": 1}
made = [
    one, one, {}, {"t": "}, {"}, {"t": "x"}, {"l": [{"a": 1}, {"b": 2}]}, {"t": "\\u00e9 \\n \\" [{"},
    {1: 2, None: 3, True: 4, 1.5: 5}, {"n": float("nan")}, {"n": 1e300, "i": 2**70}, {"d": {"e": {}}},
    {"b": b"\\xff"}, {"t": "after bytes"}, {"n": float("inf"), "b": b"a"}, {"t": (1, 2)}, one,
]
"""


@pytest.mark.parametrize("script", [
    "output_data = {'columns': ['a'], 'rows': made}",
    "output_data = {'columns': ['a'], 'rows': (r for r in made)}",
    "for r in made: emit(r)",
])
@pytest.mark.parametrize("wrapper", [
    lambda: WRAPPER,
    small_groups,
    lambda: changed_wrapper(("json.encoder.c_make_encoder(\n", "json.encoder.no_such_name(\n")),
    lambda: changed_wrapper(('None, ": ", ", ", False', 'None, ":", ",", False')),
], ids=["as it is", "in small groups", "without the C encoder", "with a C encoder that differs"])
def test_rows_are_written_the_same_in_every_way(script, wrapper):
    out = os.path.join(tempfile.mkdtemp(prefix="brk-wrap-test-"), "out.ndjson")
    r = run_wrapper(ROWS + script, env={"BROKED_OUTPUT_NDJSON": out}, wrapper=wrapper())
    assert r.returncode == 0, r.stderr
    with open(out) as f:
        assert f.read().splitlines() == [
            '{"a": 1}', '{"a": 1}', "{}", '{"t": "}, {"}', '{"t": "x"}', '{"l": [{"a": 1}, {"b": 2}]}',
            '{"t": "\\u00e9 \\n \\" [{"}', '{"1": 4, "null": 3, "1.5": 5}', '{"n": "NaN"}',
            '{"n": 1e+300, "i": 1180591620717411303424}', '{"d": {"e": {}}}', '{"b": {"$brokoli:bytes": "/w=="}}',
            '{"t": "after bytes"}', '{"n": "+Inf", "b": {"$brokoli:bytes": "YQ=="}}', '{"t": [1, 2]}', '{"a": 1}',
        ]


def test_a_row_that_is_no_object_does_not_split_the_next_one():
    out = os.path.join(tempfile.mkdtemp(prefix="brk-wrap-test-"), "out.ndjson")
    r = run_wrapper("output_data = {'columns': [], 'rows': [5, {'t': '}, {'}]}", env={"BROKED_OUTPUT_NDJSON": out})
    assert r.returncode == 0, r.stderr
    with open(out) as f:
        assert f.read() == '5\n{"t": "}, {"}\n'


def test_a_generator_may_reuse_one_row():
    out = os.path.join(tempfile.mkdtemp(prefix="brk-wrap-test-"), "out.ndjson")
    r = run_wrapper("""
def numbers():
    row = {}
    for i in range(5):
        row["i"] = i
        yield row
output_data = {"columns": ["i"], "rows": numbers()}
""", env={"BROKED_OUTPUT_NDJSON": out})
    assert r.returncode == 0, r.stderr
    with open(out) as f:
        assert [json.loads(line)["i"] for line in f] == [0, 1, 2, 3, 4]


def test_a_row_can_be_written_after_one_that_was_refused():
    # The C encoder remembers the objects that it is in the middle of.
    out = os.path.join(tempfile.mkdtemp(prefix="brk-wrap-test-"), "out.ndjson")
    r = run_wrapper("""
row = {"v": {1, 2}}
try:
    emit(row)
except TypeError:
    row["v"] = [1, 2]
    emit(row)
""", env={"BROKED_OUTPUT_NDJSON": out})
    assert r.returncode == 0, r.stderr
    with open(out) as f:
        assert f.read() == '{"v": [1, 2]}\n'


def test_a_row_that_holds_itself_is_refused():
    r = run_wrapper("row = {}\nrow['v'] = row\noutput_data = {'columns': ['v'], 'rows': [row]}")
    assert r.returncode == 1
    assert "ValueError: Circular reference detected" in r.stderr


def test_a_text_with_the_mark_stays_text():
    data = [{"v": '{"$brokoli:bytes": "YQ=="}', "o": {"$brokoli:bytes": "YQ==", "more": 1}}]
    r = run_wrapper("assert isinstance(rows[0]['v'], str)", stdin=stdin_payload(data))
    assert r.returncode == 0, r.stderr
    assert json.loads(r.stdout)["rows"] == data


def test_a_line_that_is_not_one_row_is_refused():
    tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
    inp = os.path.join(tmp, "in.ndjson")
    with open(inp, "w") as f:
        f.write('{"a": 1},{"a": 2}\n')
    r = run_wrapper("print(len(rows))", tmp=tmp, env={"BROKED_INPUT_NDJSON": inp})
    assert r.returncode != 0
    assert "not one JSON value" in r.stderr


# ── emit mode ──────────────────────────────────────────────────────────

def test_emit_streams_rows_to_the_output_file():
    tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
    inp = write_ndjson(tmp, [{"a": i} for i in range(4)])
    out = os.path.join(tmp, "out.ndjson")
    script = """
for r in rows:
    if r["a"] % 2 == 0:
        emit({"a": r["a"]})
"""
    r = run_wrapper(script, tmp=tmp, env={
        "BROKED_INPUT_NDJSON": inp,
        "BROKED_OUTPUT_NDJSON": out,
        "BROKED_INPUT_COLUMNS": '["a"]',
    })
    assert r.returncode == 0, r.stderr
    written = [json.loads(l)["a"] for l in open(out) if l.strip()]
    assert written == [0, 2]


@pytest.mark.parametrize("body", [
    "row['a'] *= 2; emit(row)",
    "emit(row); row['a'] *= 2",
    "row['a'] *= 2; emit(row); row['t'] = 'later'",
    "row['a'] *= 2; emit(row); emit({'other': 1})",
    "row['a'] *= 2; emit(row); del row['t']; emit(row)",
    "row['l'] = []; emit(row); row['l'].append(1)",
    "row['o'] = {}; emit(row); row['o']['k'] = 1",
    "row['b'] = b'\\xff'; emit(row)",
    "row['t'] = '[{'; emit(row); row['t'] += '}]'",
    "emit(type(row)(row)); row['a'] = 0",
    "row['a'] % 2 and emit(row); row['t'] = 'x'",
    "row['a'] *= 2; emit(row); before and emit(before); before = dict(row)",
    "row['a'] *= 2; emit(row); before and emit(before); before = row",
    "row['a'] == 1 and (row.update(t='x'), emit(row))",
    "[emit(inner) for inner in rows]; row['a'] *= 2; emit(row)",
])
def test_a_row_that_is_edited_and_emitted_is_kept_as_it_ends(body):
    """The next pass sees each row as the script left it, and emit wrote it as
    it was at that time: the same as if the rows were a list."""
    given = [{"a": i, "t": "text"} for i in range(5)]
    rows, emitted = copy.deepcopy(given), []
    exec(f"before = None\nfor row in rows:\n    {body}\n", {"rows": rows, "emit": lambda row: emitted.append(copy.deepcopy(row))})

    tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
    out = os.path.join(tmp, "out.ndjson")
    r = run_wrapper(f"before = None\nfor row in rows:\n    {body}\nprint(repr([dict(row) for row in rows]))\n", tmp=tmp, env={
        "BROKED_INPUT_NDJSON": write_ndjson(tmp, given),
        "BROKED_OUTPUT_NDJSON": out,
    })
    assert r.returncode == 0, r.stderr
    assert eval(r.stdout) == rows
    with open(out) as f:
        written = [json.loads(line) for line in f]
    assert [{k: v for k, v in row.items() if k != "b"} for row in written] == [{k: v for k, v in row.items() if k != "b"} for row in emitted]


def test_zero_emit_returns_inline_and_writes_no_file():
    # The pinned trap: a filter that matches nothing MUST NOT fall back
    # to passthrough. begin_emit declares emit mode explicitly.
    tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
    inp = write_ndjson(tmp, [{"a": 1}])
    out = os.path.join(tmp, "out.ndjson")
    script = """
begin_emit(["a"])
for r in rows:
    if r["a"] > 100:
        emit(r)
"""
    r = run_wrapper(script, tmp=tmp, env={
        "BROKED_INPUT_NDJSON": inp,
        "BROKED_OUTPUT_NDJSON": out,
        "BROKED_INPUT_COLUMNS": '["a"]',
    })
    assert r.returncode == 0, r.stderr
    assert not os.path.exists(out) or os.path.getsize(out) == 0
    assert json.loads(r.stdout) == {"columns": ["a"], "rows": []}


def test_generator_output_streams():
    tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
    inp = write_ndjson(tmp, [{"a": i} for i in range(3)])
    out = os.path.join(tmp, "out.ndjson")
    script = """
def doubled():
    for r in rows:
        yield {"a": r["a"] * 2}
output_data = {"columns": ["a"], "rows": doubled()}
"""
    r = run_wrapper(script, tmp=tmp, env={
        "BROKED_INPUT_NDJSON": inp,
        "BROKED_OUTPUT_NDJSON": out,
        "BROKED_INPUT_COLUMNS": '["a"]',
    })
    assert r.returncode == 0, r.stderr
    written = [json.loads(l)["a"] for l in open(out) if l.strip()]
    assert written == [0, 2, 4]


# ── resource preamble ──────────────────────────────────────────────────

def test_rlimit_preamble_is_a_noop_without_env():
    r = run_wrapper("", stdin=stdin_payload([{"a": 1}]))
    assert r.returncode == 0, r.stderr


def test_memory_limit_turns_allocation_into_memoryerror():
    script = """
chunks = []
for _ in range(64):
    chunks.append(bytearray(64 * 1024 * 1024))
"""
    r = run_wrapper(script, stdin=stdin_payload([]), env={"BROKED_LIMIT_MEMORY_MB": "256"})
    assert r.returncode != 0
    assert "MemoryError" in r.stderr


# ── task bundles (ADR-031) ─────────────────────────────────────────────
#
# These exercise worker_main._run_exec in-process: the same function the
# pool-driven worker calls per exec frame, with a fake socket capturing
# protocol frames. They pin the bundle-mount contract from the Python
# side; the cross-bundle isolation-by-digest guarantee is the pool's
# sub-key, proved end-to-end in engine/taskbundle_exec_test.go.

import io  # noqa: E402  (after the subprocess-based helpers above)

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))  # wrapper dir: protocol, version, worker_main
import protocol  # noqa: E402
import worker_main  # noqa: E402

WRAPPER_CODE = compile(open(WRAPPER).read(), WRAPPER, "exec")


class FrameCapture:
    """Fake socket whose writes are reassembled into (type, payload) frames."""

    def __init__(self):
        self.buf = b""

    def write(self, data):
        self.buf += data
        return len(data)

    def flush(self):
        return None

    def frames(self):
        buf = io.BytesIO(self.buf)
        out = []
        while True:
            try:
                t, payload = protocol.read_frame(buf)
            except Exception:
                break
            out.append((t, payload))
        return out


def run_bundle_exec(bundle_dir, entry, files, script_override=None):
    capture = FrameCapture()
    tmp = tempfile.mkdtemp(prefix="brk-bundle-test-")
    msg = {
        "exec_id": "t-bundle",
        "bundle": {"dir": bundle_dir, "entry": entry, "files": files},
        "config": {},
        "params": {},
        "input": {"mode": "none"},
        "output": {"mode": "ndjson"},
        "timeout_ms": 30000,
    }
    worker_main._run_exec(capture, msg, WRAPPER_CODE, tmp)
    return capture.frames()


def make_bundle_dir(*, mult_name="helpers", mult):
    """A two-file bundle: a helper module and an entry importing it."""
    root = tempfile.mkdtemp(prefix="brk-bundle-dir-")
    with open(os.path.join(root, "helpers.py"), "w") as f:
        f.write(f"def apply(x):\n    return x * {mult}\n")
    entry = "tasks.py"
    with open(os.path.join(root, entry), "w") as f:
        f.write(
            "from helpers import apply\n"
            "output_data = {'columns': ['v'], 'rows': [{'v': apply(r['v'])} for r in rows]}\n"
        )
    # These in-process tests share one interpreter, so the helper module
    # from an EARLIER bundle stays cached in sys.modules and would shadow
    # this bundle's own helpers.py — the very leak the producer-side pool
    # fences by digest-joined sub-keys, and impossible to simulate across
    # two bundles here. Purge the module names to emulate a fresh worker.
    sys.modules.pop("helpers", None)
    sys.modules.pop("tasks", None)
    return root, entry, ["helpers.py", entry]


def test_bundle_exec_computes_with_a_relative_import():
    bundle_dir, entry, files = make_bundle_dir(mult_name="helpers", mult=2)
    frames = run_bundle_exec(bundle_dir, entry, files)
    result = [f for t, f in frames if t == protocol.FRAME_RESULT]
    assert result, [f for t, f in frames if t == protocol.FRAME_ERROR]
    assert result[0]["output"]["columns"] == ["v"]
    # Inline input is empty here ("none"); construct a rowed input instead.
    assert result[0]["output"]["rows"] == []


def test_a_bundle_runs_again_from_the_same_directory():
    # The worker removed the executed script after every execution, which
    # for a bundle is the bundle's own entry file: a second execution of
    # the same extracted bundle (a mapped node's next item) was refused,
    # its entry gone (#1019). The bundle's files must outlive an execution.
    bundle_dir, entry, files = make_bundle_dir(mult_name="helpers", mult=2)
    for _ in range(2):
        frames = run_bundle_exec(bundle_dir, entry, files)
        result = [f for t, f in frames if t == protocol.FRAME_RESULT]
        assert result, [f for t, f in frames if t == protocol.FRAME_ERROR]
        assert os.path.isfile(os.path.join(bundle_dir, entry))


def test_bundle_sees_its_own_helper_module():
    capture = FrameCapture()
    tmp = tempfile.mkdtemp(prefix="brk-bundle-test-")
    bundle_dir, entry, files = make_bundle_dir(mult=3)
    msg = {
        "exec_id": "t-bundle-rows",
        "bundle": {"dir": bundle_dir, "entry": entry, "files": files},
        "config": {},
        "params": {},
        "input": {"mode": "inline", "rows": [{"v": 7}]},
        "output": {"mode": "ndjson"},
        "timeout_ms": 30000,
    }
    worker_main._run_exec(capture, msg, WRAPPER_CODE, tmp)
    frames = capture.frames()
    result = [f for t, f in frames if t == protocol.FRAME_RESULT]
    assert result, [f for t, f in frames if t == protocol.FRAME_ERROR]
    assert result[0]["output"]["rows"] == [{"v": 21}]


def test_bundle_cannot_import_from_the_wrapper_directory():
    # _escaped_probe lives in the wrapper dir, which the mount excludes
    # from sys.path; importing it must resolve against nothing.
    root = tempfile.mkdtemp(prefix="brk-bundle-dir-")
    entry = "tasks.py"
    with open(os.path.join(root, entry), "w") as f:
        f.write("import _escaped_probe\n")
    frames = run_bundle_exec(root, entry, [entry])
    errors = [f for t, f in frames if t == protocol.FRAME_ERROR]
    assert errors, "expected an error frame, got %r" % frames
    assert "No module named '_escaped_probe'" in errors[0]["message"] or "escaped_probe" in errors[0]["traceback"]


def test_bundle_entry_outside_the_manifest_is_refused():
    root, entry, files = make_bundle_dir(mult=2)
    frames = run_bundle_exec(root, "sneaky.py", files)
    errors = [f for t, f in frames if t == protocol.FRAME_ERROR]
    assert errors, "expected an internal refusal, got %r" % frames
    assert errors[0]["kind"] == "internal"
    assert "not in the manifest file list" in errors[0]["message"]


def test_bundle_import_scope_excludes_site_packages():
    wrapper_dir = str(Path(__file__).resolve().parent.parent)
    fake_main = object()
    paths = _scope_with_worker_main(wrapper_dir, "/tmp/bundle-x")
    bundle = paths[0]
    assert bundle == "/tmp/bundle-x"
    for p in paths[1:]:
        low = p.lower().replace("\\", "/")
        assert "site-packages" not in low and "dist-packages" not in low, p
        assert p != wrapper_dir


def _scope_with_worker_main(wrapper_dir, bundle_dir):
    import sys as _sys
    state = [
        bundle_dir,
        "/usr/lib/python3.11",
        "/usr/local/lib/python3.11/site-packages",
        wrapper_dir,
    ]
    saved = _sys.path[:]
    try:
        _sys.path[:] = state
        return worker_main._bundle_import_paths(bundle_dir)
    finally:
        _sys.path[:] = saved


@pytest.mark.parametrize("script, env, loaded", [
    ("for r in rows: r.update(b=1)", {}, []),
    ("x = pd.NAME", {}, ["pandas"]),
    ("x = pyarrow.NAME", {}, ["pyarrow"]),
    ("x = csv.reader", {}, []),
    ("try:\n    pd\nexcept NameError:\n    pass", {"BROKED_LIMIT_MEMORY_MB": "4096"}, []),
])
def test_only_a_script_that_names_a_library_loads_it(script, env, loaded):
    tmp = tempfile.mkdtemp(prefix="brk-wrap-test-")
    for name in ("pandas", "pyarrow"):
        with open(os.path.join(tmp, name + ".py"), "w") as f:
            f.write(f'import sys\nNAME = "{name}"\nprint("loaded", NAME, file=sys.stderr)\n')
    out = run_wrapper(script, tmp=tmp, env={
        "PYTHONPATH": tmp,
        "BROKED_INPUT_NDJSON": write_ndjson(tmp, [{"a": 1}]),
        "BROKED_OUTPUT_NDJSON": os.path.join(tmp, "out.ndjson"),
        **env,
    })
    assert out.returncode == 0, out.stderr
    assert [line.split()[1] for line in out.stderr.splitlines() if line.startswith("loaded")] == loaded
