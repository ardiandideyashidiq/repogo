# repogo

Standalone, zero-dependency **Go** CLI for resumable Android/LineageOS `repo` syncing on slow or unstable connections. Inspired by [mrzroot/sabr](https://github.com/mrzroot/sabr).

## Why?

Standard `repo sync` runs monolithic `git fetch` commands per project — when a connection drops or stalls at 95%, progress is discarded and the fetch restarts from 0%.

`repogo` splits every project fetch into 4 resumable phases with a progress-reset stall watchdog:

1. **`init`** — fetches a single shallow, blobless commit (`--depth=1 --filter=blob:none`).
2. **`history`** — fetches history in adaptive absolute depth steps (`64 → 128 → ... → 16384` on success, `÷2 → 1` on drop/stall).
3. **`blobs`** — lists missing blob OIDs and fetches them in adaptive batches via `git fetch --stdin` (`128 → 2048` on success, `÷2 → 1` on drop/stall).
4. **`done`** — cleans up `<objdir>/repo-resumable.json` and checks out with `GIT_NO_LAZY_FETCH=1`.

If a remote does not support `--filter=blob:none`, it automatically falls back to adaptive resumable history steps without filtering. Fatal errors (404, auth failure) fail fast.

## Install

### Prebuilt binary (recommended, Linux amd64 / arm64)

The installer resumes interrupted downloads, verifies SHA-256 against `SHA256SUMS.txt`, and installs to `~/.local/bin` without root:

```sh
curl -fsSL https://raw.githubusercontent.com/ardiandideyashidiq/repogo/main/install.sh | sh
```

Optional environment variables:

```sh
REPOGO_VERSION=v0.1.0 REPOGO_BIN_DIR=/usr/local/bin \
  curl -fsSL https://raw.githubusercontent.com/ardiandideyashidiq/repogo/main/install.sh | sh
```

You can also download binaries directly from [Releases](https://github.com/ardiandideyashidiq/repogo/releases).

### Install via `go install` (requires Go 1.27+)

```bash
go install github.com/ardiandideyashidiq/repogo/cmd/repogo@latest
```

### Build from source

```bash
git clone https://github.com/ardiandideyashidiq/repogo.git
cd repogo
make build       # static stripped binary -> bin/repogo (~3.1 MB)
make compress    # optional UPX LZMA compression (~1.1 MB)
```

## Usage

```bash
# 1. Initialize a workspace (defaults to shallow depth 1)
repogo init -u https://github.com/ardiandideyashidiq/lineage-recovery-manifest.git -b lineage-23.2

# 2. Sync all projects concurrently with resumable fetches (default: depth 1)
#    After a completed sync, re-running `repogo sync` checks manifests and
#    uses lightweight `git ls-remote` probes for branch refs only.
repogo sync -j 4 -stall-timeout 30s

# Optional: sync specific project(s) only, or skip remote update checks
repogo sync path/to/project
repogo sync -no-check

# Optional: unshallow existing shallow repos / fetch full history
repogo sync -unshallow -j 4

# 3. Inspect in-progress resumable state after Ctrl+C / drop
repogo status

# 4. Print version info
repogo version
```

### Flags

| Command | Flag | Default | Description |
|---|---|---|---|
| `init` | `-u` | *(required)* | Manifest repository URL |
| `init` | `-b` | `lineage-23.2` | Manifest branch |
| `init` | `-m` | `default.xml` | Manifest XML filename |
| `init` | `-depth` | `1` | Shallow depth (`-depth 1` is default & ignored) |
| `init` | `-unshallow` | `false` | Fetch full history instead of shallow depth `1` |
| `init` | `-g` / `-groups` | `default,-mips,-darwin,-notdefault` | Comma-separated manifest groups filter |
| `init` | `-git-lfs` | `true` | Enable Git LFS support (pull LFS objects during `sync`) |
| `init` | `-no-repo-verify` | `false` | No-op for compatibility with `git-repo` |
| `init` / `sync` | `-stall-timeout` | `3m` | Inactivity timeout before terminating a stalled `git` process (`0` = disabled) |
| `sync` | `-j` | `min(nproc, 24)` | Concurrent project workers (pass `-j N` to override) |
| `sync` | `-depth` | `1` | Shallow depth (`-depth 1` is default & ignored) |
| `sync` | `-unshallow` | `false` | Fetch full history (unshallow existing shallow repos) |
| `sync` | `-g` / `-groups` | *(from `init`)* | Override manifest groups filter (`all` includes everything) |
| `sync` | `-prune` | `true` | Prune deleted remote-tracking refs during fetch |
| `sync` | `-force` / `-force-sync` | `false` | Re-sync projects even if already marked complete |
| `sync` | `-no-check` | `false` | Skip `ls-remote` update checks for already-synced branches (0 network requests) |
| `sync` | `-l` / `-no-manifest-update` | `false` | Skip updating `.repo/manifests` before syncing |
| `sync` | `-git-lfs` | `true` *(or from `init`)* | Enable/override Git LFS object pulls (`-git-lfs=false` to disable) |
| `sync` | `-retries` | `0` | Max transient retries per step (`0` = unlimited) |
| `sync` | `-no-filter` | `false` | Disable `--filter=blob:none` |
| `sync` | `-q` / `-v` | `false` | Quiet / verbose output |

## Development

```bash
make vet     # go vet ./...
make test    # go test -race -v ./...
make fmt     # gofmt -s -w .
```

Releases trigger automatically via GitHub Actions on `v*` tag pushes (`linux/amd64`, `linux/arm64`, UPX-compressed + `SHA256SUMS.txt`).

## License

Apache-2.0
