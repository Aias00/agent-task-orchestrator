# Managed repository and landing repair rollout

Use one verified release for the controller API, scheduler, both execution
nodes, and the default CLI. Keep the previous binaries, configs, policy digest,
and consistent database and node-journal backups. Preserve the existing node
IDs, journals, repository bindings, and provider environments.

## Check before deployment

1. On an isolated host with PostgreSQL IPC enabled, run the storage role and
   settlement tests. Run the cluster integration test there as well. Both use
   a temporary socket-only server.

   ```sh
   PATH="$PG_BIN_DIR:$PATH" ATO_REQUIRE_POSTGRES=1 go test -race -count=1 ./internal/storage/postgres \
     -run 'Test(ManagedRepositoryProvision|LandingRepairSettlement)'
   PATH="$PG_BIN_DIR:$PATH" ATO_INTEGRATION_GIT=1 ATO_INTEGRATION_POSTGRES=1 \
     go test -race -count=1 ./internal/integrationtests \
     -run 'Test(RepositoryProvisionController|ConflictRecoveryClusterScheduler)'
   ```

2. Stage the verified release in an alternate binary directory and check the
   version on each host. Use the installer for a published release.

   ```sh
   sh ./install.sh --version "$ATO_RELEASE" --bin-dir "$STAGED_BIN_DIR" --no-services
   "$STAGED_BIN_DIR/ato" --version
   ```

   For a verified commit before a release is tagged, build from that commit
   with the toolchain declared in `go.mod`.

   ```sh
   ATO_INSTALL_REF="$VERIFIED_COMMIT" sh ./install.sh --from-source \
     --bin-dir "$STAGED_BIN_DIR" --no-services
   "$STAGED_BIN_DIR/ato" --version
   ```

3. Pause upstream submission. Use the current controller config and a maintain
   principal for the drain. Keep the scheduler and nodes running while owners
   settle in-flight work. Check runtime status and reconcile active,
   reserved, and unresolved commands before stopping launchers.

   ```sh
   "$OLD_ATO" cluster runtime-drain --config "$OLD_CONTROL_CONFIG" \
     --mode drain --request-id "$DRAIN_REQUEST"
   "$OLD_ATO" cluster runtime-status --config "$OLD_CONTROL_CONFIG"
   ```

## Apply configuration and privileges

1. On **each execution node**, create a directory with mode `0700` as the
   account that runs `ato node serve`. Use an existing, canonical absolute path
   outside any static repository checkout. Set `managed_repository_root`
   in that node's config to the directory. Keep the node's existing
   `repositories`, authority URL or database configuration, and incoming
   RPC token binding. The default auto-fetch policy retrieves missing fixed
   base commits from the managed origin. An explicit static fetch list keeps
   managed auto-fetch closed.

   ```sh
   install -d -m 0700 "$MANAGED_ROOT"
   (cd "$MANAGED_ROOT" && pwd -P)
   ```

   Managed Git operations accept credential-free HTTPS or SSH clone URLs.
   HTTPS uses anonymous Git access. For private remotes use SSH with the
   `git@` user, a service-owned SSH agent, and known host keys. Check
   `git merge-tree --write-tree --merge-base=<commit>` support on both
   nodes using their system Git. Confirm ordinary branch push permissions
   separately for any task that opts into pushing.

2. On the **controller**, retain both entries under `nodes` and the existing
   static repository lists. On the operator's entry under `principals`,
   include `"maintain"` in `scopes` and add
   `"managed_repository_nodes": ["<node-a-id>", "<node-b-id>"]` with
   the actual configured IDs. Keep `read` and `control` for status and task
   submission. Keep tokens in the existing secret source. Existing static
   grants stay in `grants`. Provisioning binds each managed alias to its
   registering principal, so use that principal for the smoke test.

3. PostgreSQL schema **8** needs no migration for this change. The release
   uses the existing node binding JSON, request ledger, and command tables.
   If starting on an older schema, complete the
   [existing release migration](../../zh/go/operator/go-release.md) first.
   For an existing least-privilege schema-8 installation, apply the narrow
   grants below as the database owner. Substitute the site's runtime role
   names if they differ from the template. The node grant applies to direct
   PostgreSQL mode. Proxy nodes authenticate to the controller.

   ```sql
   GRANT UPDATE (binding) ON ato_cluster.nodes TO ato_controller;
   GRANT SELECT (heartbeat) ON ato_cluster.nodes TO ato_node;
   ```

   Retain the existing controller privileges on `commands`, `tasks`,
   `requests`, and their applicable sequences. New environments can use the
   [full least-privilege role script](../../../examples/deploy/postgres/least-privilege-roles.sql).

4. Use the migrator's existing credentials to apply the new controller
   config while intake is drained and quiescent. Read and record the current
   policy digest from `ato_cluster.meta.policy_sha256` with the database
   operator's existing access. Pass that digest as the expected old value.

   ```sh
   "$STAGED_BIN_DIR/ato" cluster configure --config "$NEW_CONTROL_CONFIG" \
     --expected-policy-sha256 "$OLD_POLICY_SHA256" --confirm
   ```

5. Activate the matching binaries and configs by using each host's existing
   launcher. Bring the controller API up before nodes that use its proxy.
   Check fresh heartbeats and expected node instances before restarting the
   scheduler. Install the verified build at the normal CLI entry. Use the
   matching release tag or substitute the verified source ref as in step 2.
   Confirm the shell resolves the intended binary and reports the staged version.

   ```sh
   sh ./install.sh --version "$ATO_RELEASE" --bin-dir "$CLI_BIN_DIR" --no-services
   command -v ato
   ato --version
   ato cluster nodes --config "$NEW_CONTROL_CONFIG"
   ato cluster runtime-status --config "$NEW_CONTROL_CONFIG"
   ```

6. Reopen admission. On both nodes, register the same disposable test
   repository using different request IDs. Repeat each request with its
   original key and compare the receipts. Check that a different principal
   with no grant sees neither registration. Submit a smoke task with the
   returned alias and a full base commit. In a disposable remote, advance
   the target while an opted-in task finishes. Confirm the rejected
   publication, the fresh run and passing checks, and the preserved upstream
   history in the final remote branch.

   ```sh
   ato cluster runtime-drain --config "$NEW_CONTROL_CONFIG" \
     --mode open --request-id "$OPEN_REQUEST"
   ato cluster repository-provision --config "$NEW_CONTROL_CONFIG" \
     --node "$NODE_ID" --remote "$SMOKE_REMOTE" --request-id "$PROVISION_REQUEST"
   ato cluster validate --config "$NEW_CONTROL_CONFIG" --node "$NODE_ID" \
     --repo "$MANAGED_ALIAS" --spec "$SMOKE_SPEC"
   ato cluster submit --config "$NEW_CONTROL_CONFIG" --node "$NODE_ID" \
     --repo "$MANAGED_ALIAS" --spec "$SMOKE_SPEC" --request-id "$SUBMIT_REQUEST"
   ```

An interrupted publication with an uncertain task ref update still requires
reconciliation. The repair budget is retained across worker resumes and
host restarts.

## Back out

Drain using the active config, allow in-flight work to finish, then stop the
scheduler before changing policy. Backout of managed access uses the current
release and the previous principal policy. This also removes the principal's
access to its managed aliases, so record affected jobs before changing policy.
Retain the checkouts, receipts, and Git refs.

```sh
ato cluster runtime-drain --config "$NEW_CONTROL_CONFIG" \
  --mode drain --request-id "$BACKOUT_DRAIN_REQUEST"
"$STAGED_BIN_DIR/ato" cluster configure --config "$OLD_CONTROL_CONFIG" \
  --expected-policy-sha256 "$NEW_POLICY_SHA256" --confirm
```

Restart the compatible controller and nodes against the restored policy,
verify the pinned node bindings, and reopen admission when ready. Before
activating pre-feature binaries, confirm the deployment has no managed
registrations or landing repairs that require the upgraded readers. An older
node heartbeat compares the stored binding to its static map and can reject a
node with managed registrations. Keep the compatible binaries in service if
managed rows exist. A full rollback to a pre-upgrade snapshot requires a
separate recovery decision for tasks written since that snapshot.

After confirming compatibility, restore the previous default CLI release and
check the resolved binary before reopening admission.

```sh
sh ./install.sh --version "$PREVIOUS_ATO_RELEASE" --bin-dir "$CLI_BIN_DIR" --no-services
command -v ato
ato --version
ato cluster runtime-drain --config "$OLD_CONTROL_CONFIG" \
  --mode open --request-id "$BACKOUT_OPEN_REQUEST"
```
