# file-drop

A small file-sharing app (Node, on a volume). Upload files (several at once). The page lists them with size, date and download count, and lets you download, delete, or copy an unguessable share link (`/s/<id>`) that opens a download page. It also shows the disk usage of `DATA_DIR`.

Files are streamed to disk and stored under random ids (`DATA_DIR/files/<id>`). Their original names are kept only as metadata (`DATA_DIR/meta/<id>.json`), so user input never becomes a path. Downloads are always sent as `application/octet-stream` attachments with `nosniff`, so uploaded HTML or SVG never renders on the app's origin. A file over the limit is discarded and a clear error is shown.

## Pages

| Path | What |
|---|---|
| `/` | Upload form, file list, disk usage |
| `POST /upload` | Multipart upload (field `file`, up to 20 files per upload) |
| `/files/<id>` | Download |
| `POST /files/<id>/delete` | Delete |
| `/s/<share id>` | Share page; `/s/<share id>/download` downloads |
| `/healthz` | `checks.data_dir` is `ok` when the volume is writable; 503 otherwise |

## Env and volume

| Var | | |
|---|---|---|
| `DATA_DIR` | optional | Default `./data`. Mount a volume (e.g. `/data`) and point this at it |
| `MAX_UPLOAD_MB` | optional | Per-file limit, default 50 |
| `PORT` | optional | Default 8080 |

There is no login: anyone who can reach the app can upload and delete. Share links are the only access control for files you hand out.
