---
name: bucketport
description: Manage OBS files with Bucketport, design and verify small-file bundles, or adapt an existing loader to prefetch or shard-local sampling. Use for Bucketport CLI, mount, layout, migration or performance tasks.
---

# Bucketport

Check `bucketport version`, `bucketport help bundle` and the selected station or personal profile. Keep commands scoped to the user's authorized data and requested effects. An OBS path in this tool is relative to that profile or station. A physical object for OMS and a logical member of a bundle have different identities. Never expose a credential, signed URL or unrelated filenames in reports.

## Shared stations

- Use `bucketport` in an interactive terminal. For scripted work run a specific command with an explicit entry. Browsing commands accept `local:` and `obs:`. Check `status --json` and `ls /` before choosing a destination.
- A station may expose group roots under `shares` in status. A writer can change or remove other members' files there. Keep private data in the personal home. The station authenticates the SSH login and resolves groups. UID 0 management applies to CLI access to active homes. Mounts stay read-only.
- Repeat the original cp or mv after interruption. Check source, destination and `pending` on any mismatch. The current batch needs free checkpoint space, and moves retain paths until cleanup. Favor sync for repeated or very large imports.

## File transfer in v6

- Use `cp local:./file obs:file` to upload or reverse the endpoints to download. Use `cp -r` for directories, `mv` without -r to move after verification. An existing target directory takes the source name. To copy just the contents use `cp -r local:./dir/. obs:target/`. Existing files require a choice or explicit `--overwrite`. A conflict can leave partial results.
- Preview `sync local:./runs/ obs:runs/ --dry-run --json`. Omitting the source slash adds its name. Sync updates by size or mtime, even with an older source. Never assume equal size and time prove equal contents. `--ignore-existing` skips all existing files. `--size-only` misses equal-length updates. Neither is appropriate for changing checkpoints.
- For batches use distinct prefixes, preserve destination-only entries and avoid `--delete`. Only use deletion for an authorized complete mirror after reviewing its preview. Use `--record local:./batch.jsonl` outside the trees and `--check-record` with the same endpoints. Check exit status, skipped files and any failures. This verifies destination identity for written files only. Verify independent digests before any approved cleanup.

## Moving a bundle between locations

- A whole v5 bundle stays packed between OBS paths. `cp -r` creates an independent copy. `sync obs:images/ obs:copy --dry-run` previews a whole-package refresh. Destination-only entries block publication unless deletion is authorized. Use `--expand` to materialize ordinary files. Local restore, subtrees, members and tar give the visible tree. Pack members are read-only.
- `mv` of one whole bundle on one managed site can switch its path with metadata alone. Check both endpoints and the route. A parent directory may contain multiple bundles and ordinary objects. Treat recursive moves as non-atomic. Repack older formats to a fresh destination before migration.
- For `NAME:/absolute` endpoints, confirm the registered profile or SSH alias and preview with `--dry-run`. Authorize `--allow-relay` only after accounting for outbound and inbound traffic. Use `sync --checksum` for ambiguous timestamps. Repeat `--exclude` to protect selected files from transfer and deletion.
- For offline transfer preview `bundle export obs:images local:./disk --dry-run --json`. Keep the source stable and record the plan. Export disjoint ranges using `--volumes 1-3,5` on separate disks. Import each with `bundle import local:./disk obs:images`. Check `pending show obs:images` for missing volumes. Wait for publication and verify before any authorized cleanup. See [bundle operations](../../docs/BUNDLE.md).

## Streams and local mounts

- `mkdir`, `rmdir` and `rm` default to OBS, even after `cd local:DIR`. A `local:` path refers to the computer running Bucketport, including when using `--host`. Local mkdir creates a single level. Use `rmdir` for an empty directory.
- Before deleting a directory, verify the intended endpoint and scope with `pwd` and `rm -r PATH --dry-run`. Only proceed for an authorized target. Interactive recursive deletion requires lowercase `y`. **Scripts and `--json` do not prompt.** Deletion is incremental and can leave partial results. A bundle can only be removed as a whole. Consult the [deletion rules](../../docs/USER.md#目录与删除).
- For generated output, run `bucketport cp --exec obs:images/env.tar -- docker save env:dev` in the system terminal. Keep stdout binary. For external stdin require a known `--sha256`. Only select `--trust-eof` with explicit acceptance of truncation risk. See `bucketport help stream`. Verify the archive and restored image identity before removing any originals.
- On a storage failure use `--json` and check `error.code`. For `checkpoint_space` inspect pending tasks. For `index_space` let other builds finish or split the input. For `destination_space` check the local destination, and for `record_space` select a fresh `--record` file. Check `error.space.reason` for bytes, inodes or quota. Do not infer publication or safe cleanup from an error. Verify partial results before retrying.
- Inspect `bucketport cleanup --dry-run --json` and `bucketport pending` in the intended profile. The system service can also show the same account’s registered cloud work across clients. Review the scope before discarding anything. Without `--yes` machine-readable cleanup only previews. Never add `--include-imports` unless the user wants to give up uncollected volumes. Leave active tasks alone. Use the original computer for its local partial files. Avoid deleting private OBS prefixes or using purge for routine cleanup.
- Run `bucketport pending` in the original environment. Check the target and job ID before discarding temporary state. A previous stream may already be published. Never infer producer success from an EOF or assume that a pipe can resume at an offset.
- On Linux use `bucketport --host my-site mount obs:/ ~/obs` or `bucketport --profile east mount obs:. ~/east` with an empty directory. Use `bucketport mount --json` to check the source. Direct writes use the CLI. Keep mount ownership and SSH authorization separate. Do not copy station keys or ticket URLs. Unmount only paths created for this task.

## Save an HTTPS file without staging it

- Run `fetch --url-stdin obs:DEST` on the machine whose network should carry the data. Use a protected pipe or a hidden terminal prompt for a signed link. Never echo it or paste it into command arguments. `--dry-run` performs a real GET and can consume a single-use link.
- Supply a publisher's `--sha256` when available. `--verify` adds one complete, pinned OBS read after publication. A receipt includes the source SHA-256 even when metadata lacks it. Use `checksum` for an independent read.
- Resume with the same client, space, destination and options. A fresh signed link may require reading the source prefix again. Confirm intent before `fetch --abort obs:DEST`, which drops the unfinished upload and its journal while keeping published objects. See [transfer rules](../../docs/INTERFACE.md#fetch-传输边界).

## Batch ingestion, packing and extraction

- For ordinary files, repeat `sync` to the same destination. For a new bundle from an OBS directory, use `bundle create obs:source obs:another-target --dry-run`. Keep roots disjoint and the input stable. Data flows through this client.
- For directory batches, create once. Use `bundle append local:./batch02 obs:images --dry-run` before appending. Match relative paths. Repeated paths must have identical bytes. Reserve `bundle replace` for a complete replacement. Keep sources until the receipt, inventory, `bundle verify` and sample restores match. Do not remove any originals without permission. See [limits and inherited shards](../../docs/BUNDLE.md).
- To export a directory or bundle without OBS write access use `tar obs:images local:./images.tar`. Repeat to resume. For pipes, enable pipefail and use `bucketport tar obs:images --stdout` outside the shell. Check all exit codes.

- To pack directly from local storage, use `tar local:./images obs:images.tar`. To restore ordinary files into a **new** directory use `tar -x obs:images.tar local:./restored`, `tar -x local:./images.tar.zst obs:restored` or `tar -x obs:images.tar obs:restored`. At least one endpoint must be OBS. OBS-to-OBS data travels through the client. Never assume an atomic tree update.
- Use `--dry-run` to inspect totals. Extraction previews read the entire archive. Reject links, duplicates, unsafe paths and special entries. For a retry keep both endpoints unchanged. The same client rereads and verifies prior output. Discarding state keeps published files. See [tar limits and recovery](../../docs/USER.md#打包与解包).
- In a second terminal `pending` can show recent progress for checkpointed tasks. For automation rely on the command's exit status and JSON result.

## Choose the smallest change

- Keep Parquet and existing tar files unchanged when their own readers already work. For a stable directory of many files, start with `bundle create local:./images obs:images --dry-run`. See [file operations](../../docs/BUNDLE.md).
- For training, inspect the dataset and sampler, including which code picks random views, shared inputs, labels, splits and worker sharding. Identify an actual resolved sample and a short series of batches. Do not infer labels, legitimate pairs or the training population from filenames alone.
- Start with a root substitution. To preserve order, record the already chosen paths once and hint them before the worker opens files. See [training](../../docs/TRAINING.md), [Python](../../docs/PYTHON.md) and [examples](../../examples). Run `bucketport help python` on the execution host. Verify import, Python version, mount and socket visibility in the actual worker environment.
- Trace directory listings and first-use inputs too. A lookahead callback may return paths, directories and byte ranges together. Use `buffered` only for a bounded, thread-safe CPU loader. Compare exact tensors and input order, first batch, p95, downloaded bytes and unused prefetch. Directory hints load metadata only.
- Ordinary transfers share --jobs across files and parts. The working window is at most 16. Include hash checks and durable writes when timing. After interruption retry the same paths and inspect receipts before any cleanup.
- For producers, try a path template for matching stems. Use Python for irregular relationships. Inspect the dry run for incomplete, unmatched, duplicate and split groups. Keep manifests outside source trees. See [layout](../../docs/LAYOUT.md).
- Before recommending an expensive repack, compare traces against the index or a representative candidate. Prefer scoped `bundle index ROOT --path RELATIVE` probes. Stream a full index once when justified. Preserve content and layout fingerprints. Estimate request count, useful bytes and amplification, then measure on a held-out trace.
- Change the sampler only with permission to change ordering. Preserve valid multi-view combinations and group membership. For distributed jobs check disjoint ranks, tail padding, epoch seeding, and resume after consumed batches. Test IDs, labels, tensors and their order separately from speed. Report repeats, omissions and changes in distribution.

Use disposable destinations for tests and explicitly distinguish metadata reads from full payload verification. Compare identical input first, measure cold and repeated reads separately, record wall time, waits and GETs. Shared counters include other readers. Do not flush shared caches. Before retrying a failed publish or removing anything, inspect the current generation, previously committed state and original data. See [format](../../docs/FORMAT.md) and [operations](../../docs/ADMIN.md).

On a managed server, root can run `bucketport site usage --json` to inspect cached logical estimates without listing objects. An absent baseline is unknown. Use `bucketport site usage refresh obs:/home/NAME` for an authorized manual calibration. Omitting the root scans all spaces and may incur LIST charges. Never infer billed storage from logical estimates.
