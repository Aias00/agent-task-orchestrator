# Controller-proxied node authority

Execution nodes can use HTTPS for shared authority while keeping their journal,
workflow mirror, and repository operations local. The controller-side proxy
uses the configured cluster authority for leases, placement, commands, inputs, and heartbeats. The
controller continues to dispatch work over the existing `/node/v2/rpc` route.

## Controller setup

`ato cluster serve` automatically mounts `cluster.NewNodeProxyHandler` at
`cluster.NodeAuthorityPath` (`/controller/v1/node-authority`) using the
controller's configured authority, per-node
tokens from `nodes`, and reloadable `allowed_hosts`/`max_body_bytes` policy.
When `--base-path` is configured (for example `--base-path /cluster`), both
`/controller/v1/node-authority` and `<base-path>/controller/v1/node-authority`
are routed to the node authority handler before user-principal auth. On
shutdown (`SIGTERM`/`SIGINT`), `ato cluster serve` immediately calls
`proxy.Shutdown` to cancel and roll back open fence transactions before closing
the HTTP listener and authority connection. Use TLS for remote nodes.

A custom controller host that composes its own mux can also wire the handler
directly:

```go
nodeAuthority := host.WrapPostgresNodeAuthority(store)
proxy, err := cluster.NewNodeProxyHandler(cluster.NodeProxyHandlerConfig{
    Backend:      nodeAuthority,
    NodeTokens:   nodeTokens,
    AllowedHosts: map[string]bool{"controller.example.com:8788": true},
})
if err != nil {
    return err
}
mux.Handle(cluster.NodeAuthorityPath, proxy)
```

Call `proxy.Shutdown(ctx)` as soon as listener shutdown begins. It cancels
active fence transactions and waits for cleanup up to the supplied context's
deadline. `proxy.Close()` waits for all fence workers to exit. Shut down the
handler and drain the HTTP listener before closing the shared store.

## Node configuration

Use the controller authority listener's origin as `controller_url` and supply
the node-specific bearer credential via `token_env`.

```json
{
  "cluster_id": "example",
  "node_id": "worker-a",
  "controller_url": "https://controller.example.com:8788",
  "token_env": "ATO_CLUSTER_WORKER_A_TOKEN",
  "capacity": 2,
  "repositories": {"example": "/srv/repos/example"},
  "allowed_hosts": ["worker-a.example.com:8799"]
}
```

`allowed_hosts` in `node.json` controls inbound controller-to-node RPC. The
controller proxy has its own host allowlist. `controller_url` takes an origin
with no credentials, URL path beyond `/`, query, or fragment. Set `ca_file` to
an absolute PEM path to trust a private CA for the controller. For local
fixtures, `allow_http: true` permits an `http://` URL with a literal loopback
IP such as `127.0.0.1` or `[::1]`.

## Initialize a new execution root

Use the node service account and separate, private absolute paths for
`ATO_HOME` and `CODEX_HOME`. Set them in the service environment as well as
the initialization shell. Prepare the configured checkouts and node token
under this account. On an empty execution host, initialize the task store
and command journal once before the first start.

```sh
export ATO_HOME=/srv/ato/worker-a
export CODEX_HOME=/srv/ato/worker-a-codex
ato system initialize --target node --confirm
ato node serve --config /etc/ato/node.json --host 0.0.0.0 --port 8799 \
  --tls-cert /etc/ato/node.crt --tls-key /etc/ato/node.key
```

On restart, use the original service environment, execution root, node ID
and journal so the controller can reconcile the same instance. Use the
listener address, certificate and host allowlist for the enrolled endpoint.
The service binds its
existing journal incarnation to the controller and sends subsequent heartbeats
through the same proxy. In this mode the node opens no PostgreSQL pool and
requires no PostgreSQL credential or route to the database.

## Repository auto-fetch and Git state

For either node authority mode, add an optional `auto_fetch` object to the node
configuration to let validation retrieve a missing fixed base commit.

```json
{
  "auto_fetch": {
    "enabled": true,
    "repositories": ["example"],
    "remote": "origin",
    "timeout_seconds": 30
  }
}
```

Fetching is disabled by default. Each listed alias must appear once in the
node's top-level `repositories` mapping. An omitted or empty list permits no
fetches. `remote` defaults to `origin` and names a Git remote configured in
each participating repository. Use a single name beginning with a letter or
digit and containing letters, digits, dots, underscores, or hyphens.
`timeout_seconds` defaults to 30 and accepts
integers from 5 through 120. A shorter caller or RPC deadline takes precedence.

For standalone and parent validation, the node first checks the requested
commit locally. If it is missing from an eligible repository, the node fetches
the full object ID noninteractively. If the server declines the direct fetch,
the node tries its advertised branch tips. Fetches for one repository share a
lock and a waiting request rechecks its commit after acquiring the lock.
The timeout includes waiting and fallback. Both fetch paths download objects
without updating branches, tags, remote-tracking refs, the index or the working
tree. The node retries validation once after a successful fetch. A base that
is still unavailable returns `BASE_COMMIT_UNAVAILABLE`.

`ato cluster nodes`, `GET /api/v1/nodes`, and MCP `ato_nodes` expose the
optional `repository_states` array from the latest heartbeat. Each entry
contains the authorized `alias`, effective `auto_fetch_enabled` flag, and
`observed_at` in Unix seconds. `head_commit` identifies the local checkout.
`remote_head_commit` identifies the locally cached
`refs/remotes/<remote>/HEAD`, which can lag the remote. Sampling reads only
local Git metadata. Unavailable commits are omitted, and `error` contains a
public error code if the repository or either ref could not be read.
These rows contain only alias-based repository identifiers. Older nodes can omit the
array, and a repository observation error does not change node readiness.

## Security and fence sessions

Every request carries a bearer token and cluster/node binding. A token
identifies one configured node. The controller checks the operation's task or
workflow placement against that identity, including the named child on child
fences. Workflow participants can read the shared workflow snapshot because
execution and bundle validation depend on its DAG. Parent command history
exposes parent-wide commands and commands for the caller's placed members.
The endpoint accepts JSON POST requests on allowed hosts. Its operations cover
execution, observation, and settlement. Admission and scheduling remain on
controller authority.

Once execution nodes have the compatible decoder, a controller-first rolling
upgrade can add fields to response payloads, including fence snapshots. Nodes
ignore those additions. Keep the RPC envelope and request fields compatible with
the running protocol version. Both ends reject invalid JSON and duplicate object
members. The controller rejects unknown request fields, and nodes reject unknown
response envelope fields.

A begin request enters the existing PostgreSQL fence transaction and returns
its snapshot with a random, node-scoped session ID. The node runs the existing
short local callback under a deadline, then sends `finish_fence`. A successful
callback requests commit and receives the transaction result. A callback
error, cancellation, or panic requests rollback. The controller also rolls
back abandoned transactions when their deadline expires or it shuts down.
The transaction budget starts before PostgreSQL acquires locks. It defaults
to 10 seconds, with a maximum of 15 seconds. Each node has 64 active fence
slots by default, including transactions waiting to acquire locks.

Callbacks must honor their local deadline and keep external effects within the
short operation that the original fence protected. The finish request reports
the transaction outcome after rollback or commit. If the controller shuts
down during a callback, the node discovers the rollback when it tries to
finish. If connectivity fails during finish, the node can lose the commit
result. Reconcile using the existing journal and durable state before
retrying any local effect. An expired session ID cannot be reused.

## Migration from direct PostgreSQL

1. Stand up the controller-side authority route and verify the node can reach
   it over TLS using its existing controller token and cluster registration.
2. Stop one node. Replace `dsn_env` in its `node.json` with `controller_url` and
   keep its cluster ID, node ID, token, repositories, and local state directory.
3. Restart the node and verify its heartbeat, readiness, and task reconciliation
   from the controller. Remove the database credential and network route from
   the migrated node once verification passes.

A node configured with `dsn_env` keeps the direct PostgreSQL mode. Provide
exactly one of `dsn_env` and `controller_url` per node, so direct and proxied
nodes can coexist during migration. Configure legacy Python workflow dispatch
with direct PostgreSQL nodes. Proxied nodes serve the Go controller's typed
node RPC operations.
