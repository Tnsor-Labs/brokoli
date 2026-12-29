"""Rows as one Arrow table, for the scripts and tasks that take or return one.

pyarrow is imported when a table is, and not with this module: only the
environment of who uses tables has to have it.
"""

import re
import sys

# The column of a pandas frame's index that has no name, such as after a filter.
_UNNAMED_INDEX = re.compile(r"__index_level_\d+__")

# The rows of a batch that is written. A reader holds a batch at a time.
_BATCH_ROWS = 10000


def _pyarrow(why):
    try:
        import pyarrow
        import pyarrow.compute
        import pyarrow.ipc
    except ImportError as exc:
        raise RuntimeError(
            "%s, which needs pyarrow in the Python that runs it (%s): %s" % (why, sys.executable, exc)
        )
    return pyarrow


def read_table(path):
    """Return the table in an Arrow file.

    The file is mapped and not read, so a column is in memory once something
    looks at it. It holds one stream or more: a new one starts where a column
    has wider values than before.

    Numbers are int64 or float64 and text is string, whatever width they are
    stored in, so that a script does not depend on where its rows come from.
    """
    pa = _pyarrow("the input is a table")
    tables = []
    with pa.memory_map(path) as source:
        while source.tell() < source.size():
            with pa.ipc.open_stream(source) as reader:
                tables.append(reader.read_all())
    names = tables[0].column_names
    schema = pa.schema([(name, _common_type(pa, tables, i)) for i, name in enumerate(names)])
    return pa.concat_tables([table.select(names).cast(schema) for table in tables])


def table_of_rows(rows, columns=()):
    """Return the table of a list of dicts, for values that no column of the
    engine holds, such as lists. columns are the first ones, in order."""
    pa = _pyarrow("the input is a table")
    names = dict.fromkeys(columns)
    for row in rows:
        names.update(dict.fromkeys(row))
    return pa.table({name: [row.get(name) for row in rows] for name in names})


def _common_type(pa, tables, column):
    """The type of a column in all tables. One without values fits any."""
    found = []
    for table in tables:
        values, kind = table.column(column), table.schema.field(column).type
        if pa.types.is_integer(kind):
            kind = pa.int64()
        elif pa.types.is_floating(kind):
            kind = pa.float64()
        elif pa.types.is_large_string(kind):
            kind = pa.string()
        elif pa.types.is_large_binary(kind):
            kind = pa.binary()
        if len(tables) == 1 or values.null_count < len(values):
            found.append(kind)
    if not found:
        return tables[0].schema.field(column).type
    return pa.float64() if pa.float64() in found else found[0]


def write_table(f, table, finite=False):
    """Write a table to f as one Arrow stream, and return its columns and how
    many rows it has. finite refuses NaN and infinities."""
    pa = _pyarrow("the result is a table (%s)" % type(table).__name__)
    reader = pa.RecordBatchReader.from_stream(table)
    keep = [i for i, name in enumerate(reader.schema.names) if not _UNNAMED_INDEX.fullmatch(name)]
    fields = [reader.schema.field(i) for i in keep]
    names = [field.name for field in fields]
    if len(set(names)) != len(names):
        twice = sorted(name for name in set(names) if names.count(name) > 1)
        raise TypeError("two columns of the table have the name %r" % twice[0])
    schema = pa.schema([(field.name, _stored_type(pa, field)) for field in fields])
    rows = 0
    with pa.ipc.new_stream(pa.PythonFile(f, mode="w"), schema) as writer:
        for batch in reader:
            if finite:
                _require_finite(pa, batch)
            for start in range(0, batch.num_rows, _BATCH_ROWS):
                part = batch.slice(start, _BATCH_ROWS)
                columns = [_as_stored(pa, c, field) for c, field in zip(map(part.column, keep), schema)]
                writer.write_batch(pa.RecordBatch.from_arrays(columns, schema=schema))
            rows += batch.num_rows
    return names, rows


def _stored_type(pa, field):
    """The type that a column is written as. The engine has one width of each
    kind, and keeps a file of those as it is."""
    kind, types = field.type, pa.types
    if types.is_dictionary(kind):
        return _stored_type(pa, field.with_type(kind.value_type))
    if types.is_integer(kind):
        return pa.int64()
    if types.is_floating(kind):
        return pa.float64()
    if (
        types.is_string(kind) or types.is_large_string(kind) or types.is_null(kind)
        or getattr(types, "is_string_view", lambda _: False)(kind)
    ):
        return pa.string()
    if (
        types.is_binary(kind) or types.is_large_binary(kind) or types.is_fixed_size_binary(kind)
        or getattr(types, "is_binary_view", lambda _: False)(kind)
    ):
        return pa.binary()
    if types.is_date(kind):
        return pa.date32()
    if types.is_boolean(kind) or types.is_timestamp(kind) or types.is_decimal(kind):
        return kind
    raise TypeError(
        "column %r of the table is a %s, which a table cannot carry to the next step: "
        "convert the column, or return rows" % (field.name, kind)
    )


def _as_stored(pa, column, field):
    kind = field.type
    if pa.types.is_dictionary(column.type) and column.dictionary.type != kind:
        # The values first: they cannot be taken from a view, as polars has them.
        column = pa.DictionaryArray.from_arrays(column.indices, column.dictionary.cast(kind))
    if column.type == kind:
        return column
    try:
        return column.cast(kind)
    except pa.ArrowInvalid as exc:
        raise TypeError("column %r of the table is a %s: %s" % (field.name, column.type, exc))


def _require_finite(pa, batch):
    for name, column in zip(batch.schema.names, batch.columns):
        if not pa.types.is_floating(column.type) or pa.types.is_float16(column.type):
            continue
        if pa.compute.all(pa.compute.is_finite(column)).as_py() is False:
            raise TypeError(
                "column %r of the table has a value that is NaN or infinite, expected "
                "finite numbers or nulls" % name
            )
