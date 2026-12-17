---
name: bucketport
description: Manage OBS files with Bucketport, design and verify small-file bundles, or adapt an existing loader to prefetch or shard-local sampling. Use for Bucketport CLI, mount, layout, migration or performance tasks.
---

# Bucketport

Check `bucketport version`, `bucketport help bundle` and the selected station or personal profile. Keep commands scoped to the user's authorized data and requested effects. An OBS path in this tool is relative to that profile or station. A physical object for OMS and a logical member of a bundle have different identities. Never expose a credential, signed URL or unrelated filenames in reports.

## Streams and local mounts

- For generated output, run `bucketport put --exec obs:images/env.tar -- docker save env:dev` in the system terminal. Keep stdout binary. For external stdin require a known `--sha256`. Only select `--trust-eof` with explicit acceptance of truncation risk. See `bucketport help stream`. Verify the archive and restored image identity before removing any originals.
- Run `bucketport pending` in the original environment. Check the target and job ID before discarding temporary state. A previous stream may already be published. Never infer producer success from an EOF or assume that a pipe can resume at an offset.
- On Linux use `bucketport --host my-site mount obs:/ ~/obs` or `bucketport --profile east mount obs:. ~/east` with an empty directory. Use `bucketport mount --json` to check the source. Direct writes use the CLI. Keep mount ownership and SSH authorization separate. Do not copy station keys or ticket URLs. Unmount only paths created for this task.

## Save an HTTPS file without staging it

- Run `fetch --url-stdin obs:DEST` on the machine whose network should carry the data. Use a protected pipe or a hidden terminal prompt for a signed link. Never echo it or paste it into command arguments. `--dry-run` performs a real GET and can consume a single-use link.
- Supply a publisher's `--sha256` when available. `--verify` adds one complete, pinned OBS read after publication. A receipt includes the source SHA-256 even when metadata lacks it. Use `checksum` for an independent read.
- Resume with the same client, space, destination and options. A fresh signed link may require reading the source prefix again. Confirm intent before `fetch --abort obs:DEST`, which drops the unfinished upload and its journal while keeping published objects. See [transfer rules](../../docs/INTERFACE.md#fetch-传输边界).

## Batch ingestion and tar export

- For ordinary files, repeat `sync` to the same destination. For a new bundle from an OBS directory, use `bundle create obs:source obs:another-target --dry-run`. Keep roots disjoint and the input stable. Data flows through this client.
- For directory batches, create once. Use `bundle create local:./batch02 obs:images --append --dry-run` before appending. Match relative paths. Repeated paths must have identical bytes. Never use overwrite to add a batch. Keep sources until the receipt, inventory, `bundle verify` and sample restores match. Do not remove any originals without permission. See [limits and inherited shards](../../docs/BUNDLE.md).
- To export a directory or bundle without OBS write access use `tar obs:images local:./images.tar`. Repeat to resume. For pipes, enable pipefail and use `bucketport tar obs:images --stdout` outside the shell. Check all exit codes.

## Choose the smallest change

- Keep Parquet and existing tar files unchanged when their own readers already work. For a stable directory of many files, start with `bundle create local:./images obs:images --dry-run`. See [file operations](../../docs/BUNDLE.md).
- For training, inspect the dataset and sampler, including which code picks random views, shared inputs, labels, splits and worker sharding. Identify an actual resolved sample and a short series of batches. Do not infer labels, legitimate pairs or the training population from filenames alone.
- Start with a root substitution. To preserve order, record the already chosen paths once and hint them before the worker opens files. See [training](../../docs/TRAINING.md), [Python](../../docs/PYTHON.md) and [examples](../../examples). Run `bucketport help python` on the execution host. Verify import, Python version, mount and socket visibility in the actual worker environment.
- Trace directory listings and first-use inputs too. A lookahead callback may return paths, directories and byte ranges together. Use `buffered` only for a bounded, thread-safe CPU loader. Compare exact tensors and input order, first batch, p95, downloaded bytes and unused prefetch. Directory hints load metadata only.
- For repeated directory copies, preview `bucketport sync local:./runs obs:runs --dry-run --json`. Explicitly choose the direction. Preserve conflicts unless replacement is authorized. Extra destination files always stay. Check exit status and summary even on failure. Matching sizes without digest metadata can incur a full OBS read. Sync ordinary directories only. Restore bundles with `get -r`.
- Ordinary put/get share --jobs across files and parts. The working window is at most 16. Include hash checks and durable writes when timing. After interruption retry the same paths and inspect receipts before any cleanup.
- For producers, try a path template for matching stems. Use Python for irregular relationships. Inspect the dry run for incomplete, unmatched, duplicate and split groups. Keep manifests outside source trees. See [layout](../../docs/LAYOUT.md).
- Before recommending an expensive repack, compare traces against the index or a representative candidate. Prefer scoped `bundle index ROOT --path RELATIVE` probes. Stream a full index once when justified. Preserve content and layout fingerprints. Estimate request count, useful bytes and amplification, then measure on a held-out trace.
- Change the sampler only with permission to change ordering. Preserve valid multi-view combinations and group membership. For distributed jobs check disjoint ranks, tail padding, epoch seeding, and resume after consumed batches. Test IDs, labels, tensors and their order separately from speed. Report repeats, omissions and changes in distribution.

Use disposable destinations for tests and explicitly distinguish metadata reads from full payload verification. Compare identical input first, measure cold and repeated reads separately, record wall time, waits and GETs. Shared counters include other readers. Do not flush shared caches. Before retrying a failed publish or removing anything, inspect the current generation, previously committed state and original data. See [format](../../docs/FORMAT.md) and [operations](../../docs/ADMIN.md).
