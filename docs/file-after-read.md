# Moving a file after it is read

A partner's drop directory fills up, and a run that finds no new delivery reads
the old one again. Set `after_read` on a `source_file` node, and the run moves
the file it read to another directory:

```json
{
  "id": "orders",
  "type": "source_file",
  "name": "Partner orders",
  "config": {
    "conn_id": "partner-sftp",
    "path": "inbound/orders_*.csv",
    "pick": "newest",
    "after_read": { "move_to": "archive/" }
  }
}
```

It works for a file on the server's own data directories (leave out `conn_id`),
over [SFTP](sftp-file-delivery.md), and in [S3](s3-file-delivery.md),
[Google Cloud Storage](gcs-file-delivery.md) and
[Azure Blob Storage](azure-blob-file-delivery.md), with or without
[`pick`](newest-file.md). In the editor it is **Move to after the run** on the
File Source form.

`move_to` is a directory, written the way `path` is: relative to the
connection's base directory over SFTP, a prefix of the object's name in a
bucket, and inside the data directories on the server. The file keeps its name.
Variables work, so `archive/${interval.start|date:YYYY/MM}/` sorts deliveries by
month. A directory that does not exist is created.

There is no setting that deletes a file. A moved one can be put back.

## When it moves

- **Once every node of the run has succeeded**, not when the source node
  finishes. If a later node fails, the file is still where the retry looks for
  it.
- **The file that was read is the one that moves.** The run records which it
  was. A run you resume does not read the source again, so it moves the file the
  first run read, even if a newer one has arrived.
- **A file that changed after it was read stays.** Its new content has not been
  read yet, and the next run will read it.
- **A preview moves nothing.**

## When it cannot move

The data is delivered by then, so the run stays successful and the log carries
a warning:

```
Could not move inbound/orders_1203.csv to archive/orders_1203.csv, so the next run may read it again: ...
```

- **A name already in the archive is not overwritten.** The run's id is added to
  the new one: `archive/orders_1203-<run id>.csv`.
- **In a bucket or a container a move is a copy and then a delete**, so the
  credentials must be allowed both:

  | Location | What the move needs, beyond reading and listing |
  | --- | --- |
  | S3 | `s3:PutObject` and `s3:DeleteObject` |
  | Google Cloud Storage | `storage.objects.create` and `storage.objects.delete` (`roles/storage.objectUser` has both) |
  | Azure Blob Storage | create, write and delete in the SAS token |

- **A file that changes during the move** is kept: the old content is in the
  archive, the new content stays where it is, and the log has the warning. An
  S3-compatible service that ignores conditional requests cannot promise this,
  nor that a file arriving in the archive at that moment is not overwritten.
- **If the server stops between the last node and the move**, the run is
  recovered as successful, the file stays, and the log says so.
- **S3 copies at most 5 GB in one request.** A larger object stays where it is,
  with the warning above.
- **On the server, both directories must be in the same data directory.** Two
  data directories may be two disks, and a rename cannot cross them.
- **`move_to` cannot be the directory the file is read from**, and a source
  inside a [mapped group](mapping.md) cannot set it, because each of its items
  would move the file. Both are refused when the pipeline is saved.

Two runs of one pipeline at the same time may read the same file. The first to
finish moves it, and the other says it is no longer there.
