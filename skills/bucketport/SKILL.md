---
name: bucketport
description: Manage OBS files with Bucketport, design and verify small-file bundles, or adapt an existing loader to prefetch or shard-local sampling. Use for Bucketport CLI, mount, layout, migration or performance tasks.
---

# Bucketport

Check `bucketport version`, `bucketport help bundle` and the selected station or personal profile. Keep commands scoped to the user's authorized data and requested effects. An OBS path in this tool is relative to that profile or station. A physical object for OMS and a logical member of a bundle have different identities. Never expose a credential, signed URL or unrelated filenames in reports.

## Choose the smallest change

- Keep Parquet and existing tar files unchanged when their own readers already work. For a stable directory of many files, start with `bundle create local:./images obs:images --dry-run`. See [file operations](../../docs/BUNDLE.md).
- For training, inspect the dataset and sampler, including which code picks random views, shared inputs, labels, splits and worker sharding. Identify an actual resolved sample and a short series of batches. Do not infer labels, legitimate pairs or the training population from filenames alone.
- Start with a root substitution. To preserve order, record the already chosen paths once and hint them before the worker opens files. See [training](../../docs/TRAINING.md), [Python](../../docs/PYTHON.md) and [examples](../../examples). Run `bucketport help python` on the execution host. Verify import, Python version, mount and socket visibility in the actual worker environment.
- For producers, try a path template for matching stems. Use Python for irregular relationships. Inspect the dry run for incomplete, unmatched, duplicate and split groups. Keep manifests outside source trees. See [layout](../../docs/LAYOUT.md).
- Before recommending an expensive repack, compare traces against the index or a representative candidate. Prefer scoped `bundle index ROOT --path RELATIVE` probes. Stream a full index once when justified. Preserve content and layout fingerprints. Estimate request count, useful bytes and amplification, then measure on a held-out trace.
- Change the sampler only with permission to change ordering. Preserve valid multi-view combinations and group membership. For distributed jobs check disjoint ranks, tail padding, epoch seeding, and resume after consumed batches. Test IDs, labels, tensors and their order separately from speed. Report repeats, omissions and changes in distribution.

Use disposable destinations for tests and explicitly distinguish metadata reads from full payload verification. Compare identical input first, measure cold and repeated reads separately, record wall time, waits and GETs. Shared counters include other readers. Do not flush shared caches. Before retrying a failed publish or removing anything, inspect the current generation, previously committed state and original data. See [format](../../docs/FORMAT.md) and [operations](../../docs/ADMIN.md).
