# Standalone, cluster and node HTTP on one loopback port

Run each selected role with the Go `ato` executable in its own supervised process
and put Apache httpd 2.4 in front of the Unix sockets.
The [Apache configuration](../examples/cluster/colocated-httpd.conf)
listens at `127.0.0.1:8765` and requires that exact incoming Host, including the
port. Apache passes through Host, Authorization, and backend status codes. Use
this HTTP listener for local clients or a trusted tunnel. Keep the example
loopback-only and use the existing HTTPS deployment for remote nodes or clients
over untrusted networks. [Apache mod_proxy directives](https://httpd.apache.org/docs/2.4/mod/mod_proxy.html)

| Client path | Backend path |
| --- | --- |
| `/api/v1/...`, `/mcp`, `/health`, `/workbench`, `/tasks/{id}` | Same path on standalone |
| `/cluster/api/v1/...`, `/cluster/mcp`, `/cluster/health`, `/cluster/workbench`, `/cluster/tasks/{id}` | Same path on cluster |
| `/cluster` or `/cluster/` | `/cluster/` on cluster |
| `/node/v2/rpc` | `/node/v2/rpc` on node |

`/clustered` and other paths outside the exact `/cluster` segment use the
standalone backend. A route for a stopped or omitted role remains reserved and
returns a proxy error. For a cluster OpenAPI client, use `http://127.0.0.1:8765/cluster`
as the API base URL. Existing paths on separate TCP listeners, CLI commands,
task IDs and authorization policies still apply.

## Configure

1. On Ubuntu enable `proxy` and `proxy_http` with `a2enmod proxy proxy_http`.
   On macOS enable the bundled `proxy_module` and `proxy_http_module` LoadModule
   lines. Both use `authz_core` for the Host check. Include the example in a
   dedicated Apache instance and replace its stock `Listen` directive. Keep the
   example as the only virtual host on this address and port. Use `/run/ato`
   on Ubuntu or set `ATO_SOCKET_DIR` to `/private/var/ato` on macOS.
   On macOS, `/private/var/run` can be group-writable, which the listener rejects.
   Reserve this port for Apache and check its configuration with `apachectl configtest`
   before reloading it. [Apache authorization expressions](https://httpd.apache.org/docs/2.4/mod/mod_authz_core.html#require)
2. Have the supervisor or administrator provision the socket directories at
   boot. Make the base directory root-owned and traversable by the services and
   Apache. Create `standalone`, `cluster`, and `node` subdirectories for the
   enabled roles, each owned by its service account. Use mode `2710` with the
   Apache worker group (`www-data` on Ubuntu or `_www` on macOS with stock
   settings). Set the group before setting the mode. With Apache out of the
   setup, an owner-only directory mode of `0700` is sufficient. Keep config
   files, credentials, and persistent service homes outside these directories.
   Keep filesystem ACLs within the same access policy.
3. Use separate configs and service environments. Set `allowed_hosts` to
   `["127.0.0.1:8765"]` for the local-only example. Keep the normal Host, Origin,
   and bearer checks in all three backends. Standalone and node use separate,
   persistent `ATO_HOME` and `CODEX_HOME` directories. The cluster HTTP service
   and its independent scheduler use the same configured PostgreSQL authority
   and registry. Keep the full registry and its token set in the cluster roles.
   A node process needs its own node token and database credentials. Apache
   needs filesystem access to the sockets and receives bearer tokens in transit.
   Leave token and DSN environment variables out of Apache and its config. Use
   separate bearer values for standalone and cluster principals, and keep node
   RPC credentials with the controller and node roles. Keep Authorization out
   of access logs.
4. Launch the enabled roles under their respective supervisors. Use the same
   socket base as in the Apache configuration.

   ```sh
   ato serve --config /etc/ato/server.json --uds /run/ato/standalone/http.sock
   ato cluster serve --config /etc/ato/control.json --uds /run/ato/cluster/http.sock --base-path /cluster
   ato node serve --config /etc/ato/node.json --uds /run/ato/node/http.sock
   ```

   Apache preserves `/cluster` on upstream requests. The cluster service uses
   that mount path in browser links and scopes its session cookie to `/cluster`.
   For browser sign-in over the local listener, include `http://127.0.0.1:8765`
   in `allowed_origins` for each browser-facing service. The standalone
   workbench and task pages are available at `/workbench` and `/tasks/{id}`.

   A cluster browser session works across controllers with the same mount path
   and personal principal token. Signing out clears the browser cookie and
   records the revocation in `browser-revocations.json` under the service state
   root, so it stays valid across restarts and shared standalone/cluster writers.
   A corrupt revocation file fails closed by invalidating older sessions while
   preserving the recovery cutoff for new logins.

   Browser login failure limits and webhook source limits derive the client
   address from trusted forwarding headers. Direct TCP peers ignore
   `X-Forwarded-For` and `X-Real-IP` unless their IP or CIDR is listed in the
   listener configuration's `trusted_proxies`. ATO browser services started
   with `--uds` trust the local Unix-socket proxy automatically. The separate
   `ato-webhook` command listens only on loopback TCP. Configure its proxy
   by IP or CIDR because `"unix"` has no effect on a TCP listener.
   The trusted ingress must supply client identity by overwriting `X-Real-IP`
   with the client address, or by stripping untrusted copies and setting or
   appending the client address to `X-Forwarded-For`; ATO walks
   `X-Forwarded-For` right-to-left and falls back to a single `X-Real-IP`.
   Do not list addresses in `trusted_proxies` unless every connection from
   them is a trusted proxy. Requests without usable identity headers share
   the proxy peer's bucket.

5. When the controller and scheduler are colocated with the node, their node
   registry entry can use `"url": "http://127.0.0.1:8765"` with `"allow_http": true`.
   ATO appends `/node/v2/rpc` itself. Use this registry URL only if every
   controller or scheduler using it can reach the same node at that loopback
   address. Changing a registered node URL changes the pinned policy. Use the
   existing drained-cluster `cluster configure` procedure before restarting with
   a changed registry. [Cluster configuration and fencing](../examples/cluster/README.md)

`--uds` takes an absolute, normalized path on a local filesystem up to 103 encoded bytes.
All components must be free of symlinks. The service needs read and search access
to root- or service-owned ancestors protected from replacement by other users.
The socket directory needs owner access and may grant the Apache group search
access. ATO creates a `0660` socket and keeps a private `http.sock.lock` beside
it. Leave that lock in place across restarts. ATO can recover a recorded socket
left by an interrupted process when the kernel refuses a connection. An unknown
socket or unsafe filesystem entry blocks startup. After stopping all contenders,
verify ownership and inactivity before manually removing an unrecognized entry.

`--uds` cannot be combined with `--tls-cert` or `--tls-key`, and ignores
`--host` and `--port` when opening the Unix socket. The Apache example listens
on `127.0.0.1:8765`, while direct Go TCP listeners default to `127.0.0.1:8787`
for standalone (`ato serve`), `127.0.0.1:8788` for cluster
(`ato cluster serve`), and `127.0.0.1:8799` for node (`ato node serve`). All
three launchers accept paired `--tls-cert` and `--tls-key` settings for direct
TLS listeners.

## Keep existing HTTPS tunnel URLs

A tunnel may already have separate public URLs for standalone and node RPC.
Keep both URLs (including their HTTPS ports) and point each tunnel backend at
`http://127.0.0.1:8765`. Keeping the pinned node URL avoids a registry change.
The configuration below uses the original Host and port. A tunnel that rewrites
Host to the loopback address needs equivalent path restrictions at each public
entry point before cutover.

For a tunnel that preserves Host, replace the single `<Location "/">` block
in the example with the following blocks, in this order. Replace
`ato.example.invalid:11443` and `ato.example.invalid:11446` with the exact
incoming standalone and node authorities. Include only the loopback names
used by local clients.

```apache
<Location "/">
    Require expr "%{HTTP_HOST} in {'127.0.0.1:8765', 'localhost:8765', 'ato.example.invalid:11443'}"
</Location>
<LocationMatch "^/cluster(?:/|$)">
    Require expr "%{HTTP_HOST} in {'127.0.0.1:8765', 'localhost:8765'}"
</LocationMatch>
<LocationMatch "^/node/v2/rpc$">
    Require expr "%{HTTP_HOST} in {'127.0.0.1:8765', 'localhost:8765', 'ato.example.invalid:11446'}"
</LocationMatch>
```

Mirror each block's Host list in the corresponding backend's `allowed_hosts`.
Keep the existing HTTPS Origin allowlists and bearer credentials. This keeps
cluster HTTP local and limits the node tunnel to its RPC path. For rollback,
restore the tunnel backend targets together with the original TCP services.

## Roll back

Save the original service arguments, Host allowlists, client URLs and node
registry before cutover. If a node registry URL changed, restore the original
policy through the same drained-cluster procedure. To return to TCP, stop the
Unix socket service instances and remove the Apache listener before reclaiming
its port. Restore the original TCP/TLS arguments and Host allowlists, restart
the services, and restore the client URLs. Keep the existing homes and database
throughout the change. Remove the dedicated socket directories after every
process using them has stopped.
