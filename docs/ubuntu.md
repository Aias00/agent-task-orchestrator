# Ubuntu 24.04 LTS setup

Install Git and Python 3.12 with venv support, then run `sh ./install.sh` as
your normal user. Install the agent CLIs you plan to use. Codex uses its
own sandbox. The optional [codex_acpx reviewer](acpx-reviewer.md) needs its
separately configured launcher.

## Optional outer sandbox

Claude, Cursor and Pi workers support `workspace-write` and `read-only`.
Claude and AGY reviewers always use `read-only`. They use Seatbelt on macOS
and bubblewrap with AppArmor on Ubuntu. The POSIX installer and ATO runtime
operate with regular user privileges.

On Ubuntu, an administrator can install the two v1 profiles once, using the
policy files from a trusted ATO release or checkout:

```sh
sudo apt-get install bubblewrap apparmor
sudo install -m 0644 ato/adapters/apparmor/ato-agent-v1 /etc/apparmor.d/ato-agent-v1
sudo install -m 0644 ato/adapters/apparmor/ato-bwrap-v1 /etc/apparmor.d/ato-bwrap-v1
sudo apparmor_parser -r /etc/apparmor.d/ato-agent-v1
sudo apparmor_parser -r /etc/apparmor.d/ato-bwrap-v1
```

`ato-bwrap-v1` enables user namespaces for the packaged `/usr/bin/bwrap`.
If the administrator already has an applicable profile for that executable,
they can retain it and load only `ato-agent-v1`. `ato-agent-v1` confines
the CLI and its descendants. Use the distribution's non-setuid bubblewrap.
Keep the machine's AppArmor and user-namespace settings in force.

## Check the execution host

```sh
ato agent doctor
ato agent doctor | jq '.data.worker.cursor | {available, modes}'
ato agent doctor | jq '.data.reviewers.agy.modes["read-only"]'
```

The adapter's top-level `available` field describes CLI discovery.
`modes` reports the sandbox backend, whether a synthetic command could
enforce it, and whether the adapter is usable in that mode. Workers also
report `network_disabled` under each mode. The legacy doctor
`sandbox_available` and cluster `sandbox_exec` fields refer to the macOS
executable. Cluster heartbeats carry the role and mode details in
`adapter_modes`.

For `UNSUPPORTED_CAPABILITY`, check the reported mode's `reason`, then
verify `aa-enabled`, the versioned profile names in `sudo aa-status`, and
that the host admits unprivileged namespaces for its packaged bwrap.
Containers and managed environments may deny namespace creation even
with the policy installed. ATO checks each launch before starting the CLI.
Doctor's default probes use synthetic files and make no provider requests.
`--probe-versions` additionally runs the discovered CLIs with `--version`.

## Files and network

The CLI starts in `/run/ato/workspace` with the isolated worktree mounted
there. Use relative worktree paths in agent instructions. The sandbox
keeps a read-only host view, provides private temporary and session files,
and permits writes only to the selected worktree and CLI state mounts.
The original absolute worktree path, ATO receipts and the Git metadata
outside the linked worktree are read-only. The AppArmor policy protects
`.git`, `.codex`, `.cursor`, `.ato`, `.pi`, `.aws`, `.ssh` and `.env`
at any depth in the writable worktree, including paths created after
startup. Writable sources must be free of hard links, sockets and nested
mounts. ATO rejects CLI state roots that alias protected locations.

Linux writable vendor state is `~/.claude`, `~/.cursor`, the Pi agent
directory (`~/.pi/agent` or `PI_CODING_AGENT_DIR`), and
`~/.gemini/antigravity-cli` for persistent AGY reviews. Claude receives a
private copy of `~/.claude.json` for the run. Log in as the ATO user before
running an adapter. Desktop keyrings and host Unix sockets are outside
the sandbox's permitted state. The host view grants reads under the
normal user's existing filesystem permissions.

Provider TCP/UDP networking is available by default. Set
`worker_contract.permissions.network_access` to `false` to use an isolated
network namespace on Ubuntu or a Seatbelt network deny on macOS. Use this
setting for offline agents or fixtures that require no provider connection.

The Ubuntu CI job installs the profiles and runs the synthetic CLI tests
under the real kernel as an ordinary user:

```sh
python3.12 scripts/run_tests.py --linux-sandbox --wheel
```

The wheel check uses preinstalled setuptools (77 or newer) and wheel.
The real sandbox tests fail if the host cannot establish either mode.
