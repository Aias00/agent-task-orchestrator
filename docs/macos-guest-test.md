# macOS guest tests

Run `ato guest-test -- COMMAND [ARG ...]` from the root of the task’s Git worktree.
This is a local CLI command for worker-run tests that need a real macOS kernel,
such as `sandbox-exec` tests. ATO advertises it to workspace-write workers when a
guest is configured and the task permits networking. The worker’s existing permissions must allow OpenSSH to
reach the configured loopback port and read the two SSH files. The command uses
the guest’s environment, streams stdout and stderr, and returns the command’s
exit status. It runs without a terminal or stdin. With no configured guest it
exits promptly with a configuration message. Independent acceptance checks
continue to run on the execution host.

## Operator setup

1. Provision a dedicated Lima macOS VM on a compatible Apple silicon host. Set
   `LIMA_HOME` to a private directory on a volume with room for the recovery
   image and the VM disk. Choose a guest macOS
   version compatible with the host and create the instance in plain mode. Keep
   host mounts disabled, including read-only mounts, and use a fixed SSH port
   bound to `127.0.0.1`. Verify the actual listener before configuring ATO.
   [Lima macOS guests](https://lima-vm.io/docs/usage/guests/macos/),
   [plain mode](https://lima-vm.io/docs/config/plain/),
   [Lima settings](https://github.com/lima-vm/lima/blob/master/templates/default.yaml).

   ```yaml
   base:
   - template:macos-15
   vmType: vz
   plain: true
   mounts: []
   ssh:
     localPort: 60222
     loadDotSSHPubKeys: false
     forwardAgent: false
     forwardX11: false
   ```

2. Use a dedicated, unprivileged guest account with a POSIX-compatible login
   shell such as the default macOS zsh. Generate a guest-only SSH keypair and
   install only its public key for that account. Use the `restrict` authorized
   keys option to disable forwarding and PTY allocation. Keep the private key
   outside all source repositories, under `ATO_HOME`, with mode `0600`. The key
   must work in OpenSSH batch mode without an agent or passphrase prompt.
3. From the trusted guest console or provisioning channel, read the public
   key from `/etc/ssh/ssh_host_ed25519_key.pub` and verify its fingerprint.
   Create a separate known-hosts file with one line, beginning with
   `[127.0.0.1]:60222 ssh-ed25519` followed by the public key’s base64 field.
   Protect the file from group and world writes. ATO uses this pin exclusively.
   On a rebuild or key rotation, verify the replacement from the trusted
   channel before updating the pin.
4. Add `macos_test_guest` to `$ATO_HOME/v2/settings.json`, or use
   `~/.local/share/ato/v2/settings.json` when `ATO_HOME` is unset. File paths can
   be relative to `ATO_HOME` or absolute paths within it.

   ```json
   {
     "macos_test_guest": {
       "port": 60222,
       "user": "ato-test",
       "identity_file": "v2/macos-test-guest/id_ed25519",
       "known_hosts_file": "v2/macos-test-guest/known_hosts"
     }
   }
   ```

   On macOS Codex hosts, `"codex_worker_local_socket_dirs": []` in the same
   settings file enables the existing worker loopback policy. Keep any directories
   already configured for local socket tests. An explicit task-level
   `permissions.network_access: false` disables this route.

## Offline Go example

Install a native Darwin Go toolchain and any required build tools in the VM.
For cgo, include the macOS SDK and command line tools. Populate the guest
account’s module cache ahead of time or include vendored dependencies in the
source. Use the installed guest Go path in the command.

```sh
ato guest-test -- /usr/bin/env GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local \
  /usr/local/go/bin/go test -race -buildvcs=false -count=1 ./...
```

Set `-mod=vendor` for a project that uses `vendor/`. Add the project’s kernel
test tags or selectors as needed. The `GOPROXY` and `GOSUMDB` settings govern Go
module resolution. Guest networking for the tests themselves is governed by
the VM and its network policy.

## Source, cleanup, and rollback

ATO copies current tracked files and nonignored new files, including working
tree changes beyond the index. Deleted paths, Git metadata, nested repos,
gitlinks, hard links, and special files are excluded. Relative symlinks without
`..` or `.git` components are copied as links. Host dependency and cache links
with absolute targets are excluded. Keep credentials out of tracked and
nonignored files. The copy is streamed and can reflect concurrent edits, so
finish writing the source before starting a test.

The guest must report `Darwin` and a `VirtualMac` hardware model. Each run gets
a private `/private/tmp/ato-guest-test.*` directory that the guest shell tries
to remove on exit. A disconnect or forced termination can leave processes or
files behind. SSH uses status `255` for transport errors, which is also a valid
guest exit status. Inspect guest state before deciding whether to repeat a run.
ATO never automatically replays a command, and guest file changes are discarded
with the staging directory.

Remove `macos_test_guest` from settings to disable the entry point. Stop the
instance and revoke the guest key separately if retiring the setup.
