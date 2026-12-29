---
title: Core API and project format
description: Configure forge-independent inventory, lock, cache, waves, and task execution.
sidebar:
  order: 2
---

InSitu Core is a Go module for loading and running project tasks. It has no
GitHub-specific types or built-in forge adapter; an extension provides remote
reference resolution and immutable inventory retrieval.

## Project files

The process working directory is not changed. Pass the project directory to
`insitu.Options`; it must contain `insitu.yml` and `insitu.inventory.yml`.

`insitu.yml` defines defaults and waves:

```yaml
defaults:
  parallel: true
  die-on-error: true
  timeout: 5m

waves:
  - id: verify
    entries:
      - id: lint
      - id: tests
        needs: [lint]
        timeout: 2m
```

Waves and tasks share one ID namespace. Entry IDs name tasks or nested waves;
`needs` names other entries in the same wave. Defaults are parallel execution,
stop-on-error, and a five-minute per-task timeout. Wave timeouts are inherited
task timeouts, not deadlines for the entire wave. Entries can override
`timeout`, `die-on-error`, and nested-wave `parallel`.

`insitu.inventory.yml` lists imported task files and project task definitions:

```yaml
inventory:
  - "@tasks/common.yml"
  - "@@provider-specific-reference"
  - id: tests
    name: Run unit tests
    command: go test ./...
    timeout: 2m
```

Local `@` paths are relative to `insitu.inventory.yml` unless absolute. `~/` and
`${NAME}` are expanded. Missing variables, unsupported shell expansion, and
invalid files are errors. Imported files contain only an `inventory` sequence
of task definitions; they cannot import other files or define defaults or
waves. Locked remote imports are loaded first, followed by local imports and
then project task mappings. Within each group, later definitions replace
earlier tasks as a whole. Every available definition is validated, including
definitions that are replaced.

Tasks require nonempty `id` and `command`; `name`, `timeout`, and
`die-on-error` are optional. `verbose: true` is a hint that asks the caller to
show the output of a task even when it succeeds. A task command is not run while
loading configuration or refreshing imports.

## Working directory and `?/`

Every task runs in the project directory, `Project.Dir`, wherever its inventory
is stored. Core loads `Project.Dir` from `Options.ProjectDir`; a caller may
change it before execution, for example to run tasks in the directory it was
started from.

`?/` in a command means "the folder of the inventory that defines this task",
for example `command: ?/scripts/check.sh`. Core replaces it with that folder's
absolute path while loading the project: the cached folder of a remote import,
the folder of a locally imported file, or the folder of
`insitu.inventory.yml`. It is replaced at the start of the command, or after
whitespace, `'`, `"`, `` ` ``, `=`, `(`, `;`, `|`, `&`, `<`, or `>`. Quote it
when the folder may contain spaces: `"?/check.sh"`. The marker works only in
inventory commands. A script finds its own neighbors with `$(dirname "$0")`.
`./`, `../`, and `~/` keep their usual shell meaning.

## Public Go API

An extension implements `insitu.RemoteProvider`, which combines the small
`insitu.RemoteResolver` and `insitu.RemoteFetcher` interfaces:

```go
type RemoteProvider interface {
    ResolveRemote(context.Context, string) (insitu.RemoteLocation, error)
    FetchRemote(context.Context, insitu.RemoteLocation) (insitu.RemoteFolder, error)
}
```

The resolver returns provider and inventory identities, a selected relative
folder, and an immutable revision. The fetcher receives that exact location
and returns the folder's regular files as slash-separated relative paths. Each
`insitu.RemoteFile` contains its bytes and whether it is executable; the folder
must include `insitu.inventory.yml` or `inventory.yml` at its root. If both exist,
`insitu.inventory.yml` takes precedence. Unsafe paths and file/directory collisions
are rejected. These types are forge-neutral; reference syntax is owned by the
extension.

The core operations accept `insitu.Options{ProjectDir, Provider}`:

- `insitu.RefreshLock(ctx, options)` resolves every remote reference again,
  validates and caches content, then atomically writes `insitu.inventory.lock`,
  including for projects without remote imports.
- `insitu.Sync(ctx, options)` reads only the existing lock and restores each
  locked folder from its immutable revision. It never updates the lock.
- `insitu.LoadProject(ctx, options)` loads available locked content offline,
  followed by local content, and validates the graph. It never fetches.
  `Project.Incomplete` describes unavailable imports; `ResolveTask` and
  `SelectedTasks` reject selections that may depend on them. Local tasks can
  still run without a lock, and `ManifestImports` and `LockedImports` expose
  differences without changing the selected remote imports.
- `insitu.RunWaves(ctx, project, names...)` runs the named waves in argument
  order. `insitu.RunTask(ctx, project, id)` runs a task independently.
- `insitu.RunWavesWithObserver(ctx, project, observer, names...)` and
  `insitu.RunTaskWithObserver(ctx, project, id, observer)` also notify an
  `insitu.TaskObserver` immediately before and after each task. Observer
  methods may run concurrently and must synchronize shared state. A start
  observer error prevents that task from running; any observer error is
  included in the execution failures.
- `insitu.RunTaskWithOptions` accepts a timeout override;
  `insitu.RunWavesWithOptions` accepts a forced error policy for all nested
  entries. Both accept an observer.

Execution returns `insitu.ExecutionResult`, including each command, exit code,
output, duration, and all observed failures. `TaskResult.Output` holds stdout
and stderr combined in the observed order. Core prints nothing; the caller
decides which output to show. Continued execution after an allowed failure does
not turn the overall result into success. When a parallel wave stops on failure,
already-running tasks finish.

## Lock and cache

Each entry in `insitu.inventory.lock` version 3 records the requested reference
and its provider identity, inventory identity, selected folder, immutable
revision, task IDs, and the SHA-256 digest and executable bit of every file.
Older lock versions require an explicit refresh. Refresh leaves an existing lock
and cache untouched unless every remote import validates.

Inventory folders are cached in a readable layout without the revision:

```text
.insitu.cache/<provider>/<owner>/<repository>/<inventory>/
```

Provider and repository names are lower-cased. A project can therefore use only
one revision of an inventory, and two imports may not nest. A cached folder
whose listed files are missing or differ from the lock is not used; `Sync`
replaces the folder with the locked content, removing extra files, and fails if
the fetched content does not match the lock. On first creation, the cache
contains a `.gitignore` with `*`; an existing cache directory is not modified.

Local-only projects do not require a lock, cache, provider, or network access.
The lock selects the active remote imports even if the manifest changes; cache
reuse does not contact the provider.

## Development and checks

Use Go 1.24 or newer. From a prepared checkout:

```sh
GOWORK=off go build ./...
GOWORK=off go vet ./...
bash scripts/test.sh
```

The test script runs the full Go regression suite with coverage and writes
coverage output under `/tmp` by default. Override the destination with
`COVERAGE_FILE`. `GOWORK=off` makes this module build independently. During sibling-checkout
development, a shared workspace at the dev-container workspace root can include
both checkouts, for example:

```sh
cd /workspaces/mom
go work init ./insitu-core ./gh-insitu
```

Keep the `go.work` outside this repository; no sibling checkout is needed to
build or test InSitu Core.

For the complete repository checks, run `bash scripts/bootstrap.sh` in a
prepared environment and then `gh insitu run trunk-worthy`. Bootstrap uses the
GitHub CLI; the InSitu wave also runs Go formatting, vet, build, coverage tests,
spell checking, Markdown checks, and the documentation build. CI and the
dev-container use the same checked-in InSitu wave. Cloud sandboxes do not run
the GitHub Actions setup step automatically, so bootstrap explicitly before
checks. The dev container provides Go, Node.js, and GitHub CLI; documentation
builds require Node.js 20 or newer (`npm ci && npm run build`).

TakT work begins on the issue branch with `gh tt workon -i <issue>` and is
saved with `gh tt wrapup`. Human maintainers run `gh tt deliver`; this project
does not automatically merge or publish a module release. The extension issue
depends on this core issue being delivered and a core version being published.

## Trust boundaries

Loading, validating, refreshing, and syncing never execute task commands.
Running a task executes its configured command using `sh -c` in the project
directory, including tasks from remote imports, so they can read and change the
project. Remote commands reach their own cached files with `?/`; if they modify
those files, later loads report the cache as stale.
Project configuration and imported inventory are trusted code.
Local imports can name absolute paths and are not restricted to the project
directory. Remote providers are responsible for authenticating and retrieving
the exact immutable location supplied by the core.
