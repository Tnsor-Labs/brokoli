# Reading the newest file

A partner that drops a file every night rarely gives it the same name twice.
Set `pick` to `newest` on a `source_file` node, and the last part of `path`
becomes a pattern. The run reads the most recently modified file that matches:

```json
{
  "id": "orders",
  "type": "source_file",
  "name": "Partner orders",
  "config": {
    "conn_id": "partner-sftp",
    "path": "inbound/orders_*.csv",
    "pick": "newest"
  }
}
```

It works the same for a file on the server's own data directories (leave out
`conn_id`), over [SFTP](sftp-file-delivery.md), and in
[S3](s3-file-delivery.md), [Google Cloud Storage](gcs-file-delivery.md) and
[Azure Blob Storage](azure-blob-file-delivery.md). In the editor it is **Which
file** on the File Source form.

The run log names the file it chose:

```
Picked inbound/orders_1203.csv, modified 2026-12-03T02:14:09Z: the newest of 31 matching inbound/orders_*.csv
```

## Patterns

| In the pattern | Matches |
| --- | --- |
| `*` | any characters, or none |
| `?` | one character |
| `[abc]`, `[0-9]` | one character of the set |
| `[^abc]` | one character outside the set |
| `\*` | a star itself; the same for the other special characters |

- Only the file name can be a pattern. `inbound/*/orders.csv` is refused, and
  files in directories below `inbound/` are not looked at.
- A pattern has to match the whole name: `orders_*.csv` does not match
  `orders_1.csv.part`.
- A name that begins with a dot is matched only by a pattern that begins with
  one. Deliveries in progress are often written under such a name.
- Only regular files count. A symlink is not followed, on this server or over
  SFTP.
- Variables work as in any path. `orders_${interval.start|date:YYYYMMDD}_*.csv`
  picks the newest delivery for the run's own day.
- End the pattern in the file's extension. The extension of the chosen file
  decides how it is read, and a CSV is streamed only when the pattern itself
  ends in `.csv`.

## What to know before relying on it

- **When nothing matches, the run fails** and says so. A missing delivery is
  not an empty one.
- **"Newest" is the modification time the server reports.** Of two files with
  the same time, the one whose name sorts last is read.
- **The same file is read again** if no newer one has arrived since the last
  run, unless each run [moves its file aside](file-after-read.md).
- **A retry looks again**, so it may read a file that arrived in between. To
  tie a run to one day's file, put the date in the pattern as above.
- **A file still being written can be picked**, if it already has its final
  name. Ask the sender to write under another name and rename when done, which
  is what Brokoli's own deliveries over SFTP do.
- **The credentials must be allowed to list**, not only to read:
  `s3:ListBucket` on the bucket, `storage.objects.list` (in
  `roles/storage.objectViewer`), or the list permission of an Azure SAS.
- In lineage the asset is the pattern, so it stays one asset from run to run.

Without `pick`, `path` is the name of one file, whatever characters it has.
