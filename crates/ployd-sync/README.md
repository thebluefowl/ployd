# ployd-sync

Uploads an SPA build output to Ployd's content-addressed object storage and
writes the release manifest (`contracts/manifest.schema.json`). Runs inside the
build:

```sh
ployd-sync --dir dist --release rel_01jf3vc12b4c6d8e0f2g4h6j8k \
  --bucket ployd --endpoint http://seaweedfs:8333 [--prefix p] [--config sync.json]
```

Credentials come from `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` (and the
other usual `AWS_*` variables). Requests are path-style, so SeaweedFS and MinIO
work. On success it prints one line of JSON and exits 0:

```json
{"releaseId":"rel_…","files":2000,"uploaded":13,"skipped":5587,"bytes":12344,"ms":241}
```

`uploaded` and `skipped` count blobs (files and their variants); `bytes` is
what was uploaded. Any failure prints the reason on stderr and exits 1, with no
manifest written.

## Object layout

| Key | What |
| --- | --- |
| `blobs/<blake3>` | Every file, and every precompressed variant, under the BLAKE3-256 (lowercase hex) of its own bytes. A variant is an ordinary blob, named in the manifest's `encodings[]`. |
| `encodings/<blake3>.json` | ployd-sync's own cache, not a shared contract: the variants made from text blob `<blake3>` (`[{encoding,hash,size}]`). Written after the blob and its variants, so its presence means all are stored, and a re-run neither compresses nor HEADs them again. |
| `manifests/<release-id>.json` | Written last. |

## How it works

1. Walk `--dir` (symlinks not followed) and BLAKE3 every file in parallel (rayon).
2. For each distinct hash, 64 at a time (`--concurrency`): a binary file is
   HEAD-checked against `blobs/`; a text asset of 256 bytes or more
   (HTML, JS, CSS, JSON, SVG, WebAssembly, …) needs one GET of its
   `encodings/` record. Only what is missing is read, compressed (Brotli
   quality 11, 9 above 2 MiB; gzip level 9; a variant is kept only if at most
   95% of the original) and uploaded. Files from 16 MiB are sent as multipart
   uploads, 8 MiB parts, 8 in flight. A file whose hash changed since the scan
   fails the run.
3. Write `manifests/<release-id>.json` with one PUT. An S3 PUT is atomic
   (readers see all of it or nothing), and it is made only after every blob
   succeeded, so a manifest never names a missing blob. Re-running a release
   id overwrites its manifest.

## `--config`

JSON written by the builder from `ployd.toml`; every key optional:
`routes`, `headers`, `redirects` (as in the manifest schema), `fallback` and
`publicEnv`. With no `fallback` key the fallback is `/index.html` when the
output has one, else `null`; `"fallback": null` turns it off. A fallback that
is not a file in the output, or anything the schema would reject, fails before
any upload.

## Tests

`cargo test -p ployd-sync` runs everything against object_store's InMemory.
`tests/s3.rs` runs against real S3-compatible storage when
`PLOYD_TEST_S3_ENDPOINT` is set (bucket `PLOYD_TEST_S3_BUCKET`, default
`ployd-sync-test`, must exist): 2,000 files, then 5 changed, then none. The
under-1.5 s gate on the 5-changed run is checked only with
`PLOYD_SYNC_TIMING=1`.

```sh
docker run -d -p 8333:8333 chrislusf/seaweedfs:4.57 server -s3 -s3.port=8333
curl -X PUT http://127.0.0.1:8333/ployd-sync-test
PLOYD_TEST_S3_ENDPOINT=http://127.0.0.1:8333 PLOYD_SYNC_TIMING=1 \
  cargo test --release -p ployd-sync --test s3 -- --nocapture
```
