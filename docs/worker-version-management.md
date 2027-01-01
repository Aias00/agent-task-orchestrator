# Manage Worker CLI versions

ATO measures Worker CLI versions from the executable selected by the Worker
resolver. Codex has separate rows for batch and app-server. Claude, Cursor,
and Pi have batch rows. DSH appears with its existing installation facts and
an unsupported management status. Reviewers have their own selection rules.

## Inspect and install

```sh
ato agent worker-versions
ato agent worker-version-preview --provider claude --version 2.0.0
ato agent worker-version-upgrade --provider claude --version 2.0.0 --request-id install-claude-001 --confirm
ato agent worker-version-status --request-id install-claude-001

ato cluster worker-versions --config controller.json
ato cluster worker-versions --config controller.json --node edge --refresh
ato cluster worker-version-preview --config controller.json --node edge --provider pi --version 1.0.0
ato cluster worker-version-upgrade --config controller.json --node edge --provider pi --version 1.0.0 --request-id install-pi-001 --confirm
ato cluster worker-version-status --config controller.json --node edge --request-id install-pi-001
```

Use an exact version available for the node's OS and architecture. The versions
above are examples. Preview checks catalog eligibility and measures the
current version without downloading or installing an archive. A receipt's
`result`, `stage`, and `rollback` fields describe the outcome. The command
returns the receipt even when an attempted change fails.

Node startup measures versions. Cluster inventory uses heartbeat snapshots.
Use `--node … --refresh` to probe one node immediately. Observations expire
after 15 minutes. The node refreshes expired probe evidence on the next
dispatch. Use a manual refresh to investigate missing observations. The
installed version, protocol flags, and host sandbox are separate facts.
A CLI can report its version and fail protocol validation. Login or keychain
failures and quota errors that occur during a version probe appear as separate
probe outcomes. Task-bound authentication and quota evidence comes from actual
Worker runs and can be inspected with [Worker diagnostics](worker-diagnostics.md). Version checks submit no model request and do not establish login or
quota availability.

The local commands use the OS operator's ATO home. Initialize its task ledger
before installing. Use the cluster interface on an enrolled node so the
controller can fence cluster reservations alongside the local run ledger.
A remote reader needs `read` plus visibility through a
repository grant or the node's Worker maintenance grant. An upgrade or
receipt lookup needs the `maintain` scope and an explicit
`worker_maintenance_nodes` grant on the calling principal in the controller
configuration.

```json
{
  "scopes": ["read", "maintain"],
  "worker_maintenance_nodes": ["edge"]
}
```

The controller must apply this policy using the existing cluster configuration
flow. The execution node also needs `allow_remote` enabled. The controller
binds each upgrade request to a node and generation. Keep the request ID for
a retry or receipt lookup. Reusing it with other arguments is rejected.
After an ambiguous response across a node restart, look up the receipt on
the same node before starting another change.

The cluster operations are also available through REST and MCP. Use
`GET /api/v1/worker-versions` with optional `node` and `refresh=true`.
Use `GET /api/v1/nodes/{node}/worker-versions/preview` with `provider` and
`version`. Send an upgrade to
`POST /api/v1/nodes/{node}/worker-versions/upgrade` with an
`Idempotency-Key` header and a JSON body containing `provider`, `version`
and `confirm: true`. Read the receipt from
`GET /api/v1/nodes/{node}/worker-versions/receipt?request_id=...`.
Completed cluster receipts are available from the controller ledger during a
node outage. The corresponding MCP tools are `ato_worker_versions`,
`ato_worker_version_preview`, `ato_worker_version_upgrade`, and
`ato_worker_version_status`. Provide `request_id` as an MCP argument.

## Configure a trusted catalog

On the execution host, configure `worker_versions` in the ATO state directory's
`settings.json`, normally `$ATO_HOME/v2/settings.json`. Restart the node
service when changing its settings. Catalog contents can be replaced atomically
at the configured path as newer releases are approved.

```json
{
  "worker_versions": {
    "manifest": "/opt/ato-worker-catalog/releases.json",
    "allow_remote": true,
    "adopt_pins": ["codex"]
  }
}
```

Keep `allow_remote` off for an installation managed only by the OS operator.
Set `adopt_pins` only for Workers whose executable selection the operator
explicitly delegates to ATO. ATO honors configured executable overrides and
`ATO_*_BIN` or `CTASK_*_BIN` before the first managed install. After adoption
and a successful install, the managed release takes precedence for that
Worker. Both Codex protocols must pass against the same managed release.
Keep controller, node, and local installer processes on the intended ATO home
and service environment. A pin conflict identifies which Worker to review.
Review the existing override and either remove it or explicitly adopt that
provider in the node settings.

The catalog and offline archives must be regular files owned by the ATO
service account or root and writable only by the file owner. Catalog
administration is an execution-host privilege.
Verify the original vendor signatures or checksums on a trusted build host. During installation, ATO checks the native
Codex stdio handshake or runs the other package's version command in the
Worker sandbox with a disposable profile.
Record the SHA-256 of the exact final archive that nodes will receive. Each
entry has either a **file** basename alongside the manifest, or a credential-free
**url** using HTTPS system trust. Fetches use that URL directly and reject
redirects. ATO accepts no source location or command from the control plane.

```json
{
  "version": 1,
  "releases": [
    {
      "provider": "pi",
      "version": "1.0.0",
      "os": "darwin",
      "arch": "arm64",
      "sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
      "url": "https://releases.example.com/ato/pi-1.0.0-darwin-arm64.tar.gz"
    }
  ]
}
```

Replace the placeholder digest with `shasum -a 256 release.tar.gz` or
`sha256sum release.tar.gz`. Supported platform labels are `darwin` and
`linux` with `arm64` or `amd64`. Match the archive's native executable
and runtime to that platform. ATO bounds catalog size, archive count and
expansion, and rejects path escapes, links, device entries, duplicate files,
and special permission bits. Archives may contain up to 512 MiB compressed
and 2 GiB expanded.

## Prepare actual CLI archives

Use the directory layout below on a trusted packaging host. Put the entrypoint
at the archive root's **bin/** directory. Keep its executable bit and include
all data, binaries and dependencies referenced relative to it. The execution
host extracts regular files and directories, runs the CLI probes, and switches
its private installation. It runs no installer hooks. Avoid symlinks and
hard links in the packaging tree. Ensure any helper binaries and dynamic
libraries are relocatable to the new release directory.

- **Claude**. Fetch the vendor's exact native Claude Code executable for the
  target OS and architecture, verify the vendor release, and copy it into
  `bin/claude` with its executable bit. If the chosen distribution uses Node
  and JavaScript, package the complete CLI and a supported pinned Node runtime
  using the layout below. Test the entrypoint with the account's regular
  Claude configuration and ATO's protocol requirements, including
  `--restricted`, `--safe-mode`, and `--strict-mcp-config`.
- **Pi**. On a target-compatible build host, resolve the exact supported Pi
  coding-agent npm release and lock its production dependency tree. For the
  `@mariozechner/pi-coding-agent` distribution, install the exact version to
  the staging `lib` prefix using a reviewed lockfile and
  `npm ci --omit=dev --ignore-scripts --prefix "$stage/lib"`. Copy the
  verified platform-specific Node runtime into `runtime/bin/node`. Resolve
  the package's `bin.pi` from its package manifest. A typical path is
  `lib/node_modules/@mariozechner/pi-coding-agent/dist/cli.js`. Include its
  npm tree, production assets and platform-specific dependencies. Replace
  any npm bin symlinks needed at runtime with relocatable regular launchers.
  Include any required prebuilt native components from the pinned dependency
  tree. Verify the packaged launcher with Node on the target OS, including
  Pi's `--no-mcp` and offline flags.
- **Codex**. Package a verified native release as `bin/codex`. For a Codex
  standalone bundle, keep its upstream `codex-package.json`, all its
  companion programs under `bin/` and the `codex-resources/` and
  `codex-path/` directories in their original relative positions. Verify
  both `codex exec --help` and `codex app-server --help`.
- **Cursor**. Package the licensed CLI distribution for the node as
  `bin/cursor-agent` with its runtime assets. Use a relocatable entrypoint
  that invokes the extracted release and preserves the service account's
  existing auth environment. Check its Worker flags with self-update
  disabled according to the distribution's supported configuration.

For a Pi Node archive, save a launcher like this as `bin/pi` and set its
executable bit. Adjust the JavaScript path to the verified package metadata.

```sh
#!/bin/sh
set -eu
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)
export PATH="$root/runtime/bin:$PATH"
exec "$root/runtime/bin/node" "$root/lib/node_modules/@mariozechner/pi-coding-agent/dist/cli.js" "$@"
```

Create the archive from the staging directory with `tar -czf release.tar.gz
-C "$stage" .` and publish those exact bytes to the catalog source. Avoid
including private npm configuration, provider settings, login data, or any
configuration that bootstraps an update outside the archive. Use vendor
licensing and distribution terms to choose where to publish artifacts.

## Recover a failed change

A busy response means another install, run admission, or unsettled run owns
the maintenance boundary. Let the active work settle and retry the same
request. A failed digest, unsafe archive, identity or protocol check keeps
the old executable selected. Fix catalog or package issues and use a new
request ID for a fresh attempt. On a failed post-switch check, ATO restores
the prior selection and tests it again. Pending changes are also recovered
when the node restarts or an operator retries an upgrade. An interrupted
receipt with `rollback=failed` requires checking the previous executable
and node sandbox before returning the node to service. Keep the managed
directory and ledger intact while investigating.

For a deliberate downgrade after a successful upgrade, preview the earlier
exact version from the trusted catalog and use a new confirmed request.
Running and reserved local or cluster work blocks maintenance. The repository task
ledger, system installations, login stores, model settings and user CLI
configuration stay in their existing locations throughout an upgrade.

The acceptance tests use synthetic programs, isolated homes and catalogs,
and short-lived loopback services. Real deployments also need the correct
vendor distribution, a compatible host sandbox for the Worker, and any
required login or keychain access for the service account. See
[Worker discovery and execution](workers.md).
