# Reload HTTP configuration

`ato serve` and `ato cluster serve` read their configuration at startup and
again on SIGHUP. Use `token_file` for credentials that need to rotate while the
process is running.

## Principal credentials

Set exactly one of `token_file` and `token_env` for each principal in the
standalone server or cluster controller configuration. For example, the
credential field for a principal can be
`"token_file": "/run/ato/credentials/operator.token"`. Keep the principal's
other fields, including its scopes and repository grants.

- Use an absolute, canonical path to a regular file with no symbolic links in
  any parent directory or at the final filename.
- Use mode `0600` or `0400`. The file must have zero group and other permission bits.
- Keep the file at or below 8192 bytes. Put one token on one line, with an optional
  final LF or CRLF. After trimming spaces and tabs at the ends of the line, the
  token must contain 32–4096 printable ASCII characters in the range 33–126.
- Each principal must have a distinct token. Controller principal tokens must
  also differ from all configured node RPC tokens.

`token_env` reads the listener process's own environment. Changing the variable
in another shell requires starting a new process with that environment.
Controller database and node RPC credentials continue to use their existing
environment settings.

## Apply a reload

1. Stage each replacement file in its destination directory with the required
   permissions, then rename it over the active file. Finish replacing the files
   and the configuration before signalling the listener.
2. Send SIGHUP to the PID of the running HTTP listener.

   ```sh
   kill -HUP "$ato_pid"
   ```

3. Check the listener's stderr for `config reload succeeded (generation N)`.
   Generation 1 is the startup configuration. Each successful reload increments
   it. On `config reload failed (ERROR_CODE)`, the active configuration and its
   generation are retained.

## Fields applied together

Both listeners reload `allowed_hosts`, `allowed_origins`, `max_body_bytes`,
principal tokens and browser eligibility. Standalone also reloads HTTP
principal membership, scopes, repository and worktree permissions for existing
repository bindings, and DSH session registrations.

Standalone repository aliases and resolved Git identities, the GitHub client
token and repository bindings, insight pricing,
the stdio principal, and any credential whose value remains present in the
scrubbed launch environment require a restart. Moving between a startup
credential file and a preloaded `ATO_SERVER_TOKEN_*` variable (already stripped
from the launch environment at startup) is supported.

Cluster principal membership, scopes, node/repository grants, DSH registrations,
the stdio principal, and insight pricing require a restart. Cluster identity,
the database connection, lease settings, node RPC URLs and credentials, node
repositories and capacity, and node CA trust also require a restart. A changed
cluster ID is rejected as invalid. Changes to other startup bindings reject the
whole reload with `BINDING_CHANGED`. Listener flags such as the bind address,
base path and TLS certificate paths are startup settings.

A cluster reload rotates HTTP credentials in each signalled `ato cluster serve`
process without dropping active connections. Because the durable cluster policy
stored in PostgreSQL hashes principal token digests, note how CLI commands and
schedulers interact with a rotated `control.json`:

- While running HTTP controllers have switched via SIGHUP and PostgreSQL still
  holds the previous policy digest, existing `ato cluster serve` and
  `ato cluster scheduler` processes keep running against the previous digest,
  while newly invoked CLI commands (such as `ato cluster status`) reading the
  rotated `control.json` will see a policy digest mismatch until the durable
  policy is updated.
- To update the durable policy cleanly: (1) drain admission, (2) run
  `ato cluster configure --config control.json --expected-policy-sha256 <NEW> --confirm`,
  and (3) restart `ato cluster scheduler` and `ato cluster serve` processes so
  every process holds the updated durable policy digest.
[Cluster policy update procedure](https://github.com/Aias00/agent-task-orchestrator/blob/8d703524bbf2cb4491aca7dfeca7b351af710732/docs/history/records/distributed-control-implementation.md)

## Requests and browser sessions

Each REST, MCP HTTP, and browser request captures the active HTTP policy when it
enters authentication. Requests already using the previous policy can finish
with it, including body size checks. Subsequent requests use the newly published
policy, even over an existing connection. Rotating a personal principal token
invalidates its existing browser cookies on the next request. A rejected reload
leaves existing bearer authentication and browser sessions active.
