# Computing a column

An `add_column` rule on a `transform` node adds one column to every row.
Its `expression` computes the value:

```json
{
  "id": "price_orders",
  "type": "transform",
  "name": "Price the orders",
  "config": {
    "rules": [
      { "type": "add_column", "name": "total", "expression": "round(quantity * unit_price * (1 - discount), 2)" },
      { "type": "add_column", "name": "size", "expression": "if(total >= 1000, 'large', 'small')" }
    ]
  }
}
```

| quantity | unit_price | discount | total | size |
| --- | --- | --- | --- | --- |
| 12 | 99.90 | 0.1 | 1078.92 | large |
| 1 | 20 | 0 | 20 | small |

Rules run in order, so a later rule can use a column an earlier one added.

- [Computation or text](#computation-or-text)
- [Operators](#operators)
- [Functions](#functions)
- [Null values](#null-values)
- [Joining text](#joining-text)
- [In the editor](#in-the-editor)
- [Where it is computed](#where-it-is-computed)
- [Limits](#limits)

## Computation or text

An expression is a computation when all of it can be read as one: every name
in it is a column of the rows or a function, and it has at least one operator
other than `+`, a function, or parentheses.

Anything else is written as text, the same in every row:

| Expression | Value |
| --- | --- |
| `manual_import` | `manual_import` |
| `'waiting for review'` | `waiting for review` |
| `not-started` | `not-started` |
| `42` | `42`, as text |
| `quantity` | `quantity`: a name on its own is text, even when it is a column |
| `(quantity)` | the value of the column |

**A misspelt column makes the whole expression text.** `quantty * unit_price`
writes those words in every row. The editor marks a name it does not know, so
look there first when a column holds its own expression.

## Operators

From the ones that apply first to the ones that apply last:

| Operators | Meaning |
| --- | --- |
| `( )` | grouping |
| `-x` | the negative |
| `*` `/` `%` | multiply, divide, remainder |
| `+` `-` | add, subtract. `+` can also [join text](#joining-text) |
| `=` `==` `!=` `<>` `<` `<=` `>` `>=` | compare |
| `not` | the opposite |
| `and` | both |
| `or` | either |

Arithmetic gives a float. A decimal column arrives as text, such as `10.50`,
and takes part as the number it spells.

Two values that are both numbers compare as numbers, so `'9' < '10'` holds.
Otherwise they compare in the order the `sort` rule uses: times by instant,
text by its bytes, which is case-sensitive.

Column names can contain dots, hyphens and spaces. The longest name that fits
is used: with columns `unit` and `unit-price`, `unit-price * 2` reads
`unit-price`. Write `unit - price` with spaces to subtract.

Text goes in single or double quotes. There is no escape character: use the
other kind of quote for text that contains one.

## Functions

Names are not case-sensitive.

| Function | Gives |
| --- | --- |
| `if(condition, a, b)` | `a` when the condition is true, otherwise `b`, or null when `b` is left out |
| `coalesce(a, b, ...)` | the first value that is not null |
| `concat(a, b, ...)` | the values joined as text, or null when one of them is null |
| `upper(x)` `lower(x)` | the text in upper or lower case |
| `trim(x)` | the text without spaces at either end |
| `length(x)` | the number of characters |
| `round(x)` `round(x, places)` | `x` rounded, with half going away from zero. Negative places round to tens, hundreds and so on |
| `floor(x)` `ceil(x)` | the whole number below or above |
| `abs(x)` | `x` without its sign |

A function can go inside another: `coalesce(upper(trim(code)), 'NONE')`.

## Null values

A result that cannot be computed is null. It is never text, so a later `sum`
skips it instead of adding up something wrong:

- arithmetic with null, or with text that is not a number;
- arithmetic with the NaN or the infinity of a `double precision` column;
- a division by zero, or a result too large for a float;
- a comparison with a null value.

`x = null` and `x != null` test for null itself and are always true or false.
In `if`, a condition that is null counts as not true. `and` and `or` give null
only when the other side does not settle the answer, as in SQL.

To treat a missing value as zero, say so: `coalesce(discount, 0) * total`.

## Joining text

`+` joins when one side is text by its form, meaning a quoted string or a
function that returns text:

| Expression | Value |
| --- | --- |
| `first_name + ' ' + last_name` | `Ana Sousa` |
| `upper(country) + '-' + id` | `PT-17` |

**A plain chain of columns also joins.** `price + tax` gives `105`, not `15`,
for 10 and 5, because it always has, and pipelines rely on it. Put the sum in
parentheses to add: `(price + tax)`. Next to any other operator, `+` adds:
`price + tax * 2`.

In a plain chain, a null value is written as `<nil>`. With `concat`, or next
to a function that returns text, one null part makes the whole result null.
When a part can be missing, say what to write instead:
`concat(first_name, ' ', coalesce(last_name, ''))`.

## In the editor

The **Add a column** rule on a Transform node shows the type the expression
gives, and names it cannot find in the upstream columns.

## Where it is computed

The engine computes the expression for each row it moves. When the rows go
from a table to another one on the same PostgreSQL or MySQL server, they do
not have to leave it: the whole transform becomes part of one
`INSERT ... SELECT`, and the run's log says "the engine moved no rows".

An expression can be part of that when it uses only `+`, `-`, `*`, `/`, `abs`,
`ceil`, `floor`, `coalesce`, `if` and parentheses, on numbers and on columns of
whole numbers, `numeric` and `double precision`. Not on a `real` column. `%` can be part of it as well, on PostgreSQL only between
whole numbers: `id % 10`, but not `price % 1`. The condition of an `if` can compare such numbers, ask
whether one is null, and use `and`, `or` and `not`. On PostgreSQL 12 or newer,
`round` can be part of it too, with a fixed number of places from 0 to 15. The
result has to go into a `double precision` column (`DOUBLE` on MySQL) or, on
PostgreSQL 12 or newer, into a `numeric` one: a database rounds a double that
goes into any other type. Only a `length`, and a whole number column in
parentheses, can go into a whole number column.

Text columns and quoted text can be part of it as well:

| Expression | PostgreSQL | MySQL |
| --- | --- | --- |
| `if(status = 'paid', amount, 0)`: `=` or `!=` with a word | yes | yes |
| `if(total >= 1000, 'large', 'small')`, `coalesce(note, 'none')` | yes | yes |
| `concat(country, '-', id)`, `+` that joins text, `trim(code)` | yes | no |
| `length(code)`, `length(trim(code)) > 3` | yes | without `trim` |
| `status = '10'`, `status < 'b'`, or one column with another | no | no |
| `upper`, `lower`, a joined text with a calculated number in it | no | no |

A comparison with text that looks like a number stays in the engine, because
`'10'` equals `'10.0'` there and not in a database.

A database fails the statement when a result is larger than a `double precision`
can hold, where the engine makes that one value null. Nothing is written then,
and the engine does the work of all these nodes from the source. The run's log
has a warning that says so. It can only happen with a `double precision` column
or a `numeric` one without a declared size.

A result that is true or false is not part of it, and neither is a filter on a
column that `coalesce` or `if` took from a number column as it is. A transform
with anything else in it runs in the engine, and gives the same values.

## Limits

- An expression reads one row. For totals over rows, use an `aggregate` rule.
- Parentheses and functions can be nested 200 deep.
- Integers beyond 2^53 lose precision in arithmetic, because it uses floats.
