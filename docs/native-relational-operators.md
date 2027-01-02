# Native Relational Operators

Native relational nodes keep common row operations in the pipeline IR instead
of routing them through a language runtime.

## Filter

`filter` accepts `expression_version: 1` and a `predicate` expression. Supported
predicate operators are `eq`, `neq`, `lt`, `lte`, `gt`, `gte`, `and`, `or`,
`not`, and `is_null`. Scalar expressions also support `case_when` with
`branches` containing `when` and `then`, plus an `else` expression.

Native filtering preserves input columns and treats a null comparison as
false. `is_null` is the explicit null predicate.

Two numbers compare by their exact value, also whole numbers from 2^53
(9,007,199,254,740,992) on, which a double cannot tell apart. A filter on a
64-bit id keeps that id and not its neighbours. A number and a text compare by
their text. Arithmetic (`add`, `subtract`, `multiply`, `divide`) uses doubles.

## Code Output Schemas

Code nodes may declare `output_schema` using the
`brokoli.dataset-schema/v1` contract. The engine validates the declaration and
propagates its column names and known primitive types to downstream sinks.
Undeclared output columns are controlled by the schema's `additional_columns`
setting.

## Pushdown

A native filter may be compiled into a same-database source-to-sink segment
when its predicate is proven equivalent to SQL for the source column types.
Unsupported predicate shapes remain on the interpreted path rather than
changing results.

A comparison of a whole-number column with a whole number, and `eq` on a text
column, are sent so that PostgreSQL and MySQL can use an index on that column.
The same holds for the `filter_rows` rule of a transform, with `id = 50`,
`id > 1000` and `country = MZ`.
