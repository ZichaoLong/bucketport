---
name: bucketport
description: Use Bucketport for OBS files, transfers, mounts, stream archives, bundle creation or migration, and training data access through Bucketport.
---

# Bucketport

Check `bucketport version` and `bucketport help skill` **on the computer running the command**. Resolve this directory's symlinks before following relative links. An installed client uses its own docs. With `--host SSH_ALIAS` the station authorizes the user and transfers use the client's network. `local:` always refers to this client's files. A personal `--profile NAME` has its own credentials and OBS root. Do not copy station keys or disclose signed links.

## Select the operation

- Use `bucketport` interactively or explicit terminal commands in scripts. Check the selected entry with `status --json`. Review group shares and the destination before a write. Mounts are read-only.
- `cp local:./file obs:file` uploads. Reverse the endpoints to download. Use `cp -r` for trees. An existing directory takes the source name. Append `/.` to copy only its contents. `mv` verifies and then removes source data. Retrying the same paths can continue checkpointed work.
- Compare original `mtime` with OBS `modified` using `stat FILE --json` or `ls --time both --limit 20`. Missing times are omitted in JSON. Prefer `ls --time obs` for large listings. Original times require HEAD requests for ordinary objects. Use CLI operations on `obs:` for transfers, archives and backups that preserve original times.
- Linux mounts expose read-only paths to programs. Starting in v7.2, ordinary files show OBS modification time by default. Choose `mount obs:. ~/obs --time original` for original timestamps with OBS fallback. Warn about per-file HEAD requests on large scans. Bundle members always use index timestamps. Copies from mounted paths see the selected time.
- Preview `sync local:./runs/ obs:runs/ --dry-run --json`. A trailing source slash copies contents. Default matching uses size and mtime. Equal metadata can hide changed bytes. Use `--checksum` when needed. Preserve destination-only entries unless a complete mirror and deletion are authorized. Preview recursive deletion separately. Scripts and JSON do not prompt. See [file operations](../../docs/USER.md).
- With v7 use `tar -caf obs:images.tar.zst local:./images` to compress during upload and `tar -xf obs:images.tar.zst -C local:./restored` to extract while downloading. Use `-C local:./images .` as the source to omit the top folder. Choose new paths. Resume unfinished tar jobs with the version that created them. Extraction can leave partial files and its preview reads the whole archive. Compressing an OBS directory on a laptop downloads the original files. For gzip, xz, bzip2, stdout or replay see [tar](../../docs/USER.md#打包与解包).
- To archive program output use `bucketport cp --exec obs:images/env.tar -- docker save env:dev`. It checks producer success before publishing. Raw stdin needs an expected SHA-256 or explicit acceptance of truncation risk. For a URL use `fetch --url-stdin` on the intended transfer host. Even a preview can consume a one-time URL. See [transfer details](../../docs/INTERFACE.md#fetch-传输边界).
- After an interruption inspect `pending`, the destination and the receipt on the original client. Streams generally need regeneration. Check `error.code` and `error.space` for checkpoint, index or destination space failures. Preview `cleanup --dry-run --json` and confirm scope before discarding state. See [recovery](../../docs/USER.md#空间不足时怎么办).

## Specialized tasks

- For many small files start with `bundle create local:./images obs:images --dry-run`. Whole OBS-to-OBS bundles stay packed. Local restores, subtrees, `--expand` and tar yield the visible tree. Use explicit bundle operations for changes. For incremental inputs, cross-site transfer, numbered volumes and verification read [bundles](../../docs/BUNDLE.md). Verify before removing originals.
- For existing training code, inspect actual accesses and sampler order before changing layout. Compare identical samples, order, ranks and resume behavior. Read [training](../../docs/TRAINING.md), [Python integration](../../docs/PYTHON.md) or [examples](../../examples) as needed. Run `bucketport help python` in the worker environment.
- For packing rules read [layout](../../docs/LAYOUT.md). For index or format work read [format](../../docs/FORMAT.md).
