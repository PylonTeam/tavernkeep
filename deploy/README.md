# Linux game host

One binary has two jobs. The optional [controller](pylon-host.service) handles
worlds and listens on a private Unix socket for admin requests from Tavernkeep.
An independent [systemd template](pylon-game@.service) runs each configured
game. For example, `pylon-game@adventure-1.service` starts the same binary with
`-game adventure-1`. Its only game child has a console pipe for saving on exit.
Assign mod updates for the next game start with the [deployment CLI](deployments.md).
Keep stop and restart commands separate from deployments. Replacing the shared
runner can cause automatic service restarts, and a backend restart interrupts
in-memory map recording.

The [example](pylon-host.example.json) puts each game under `/pylon/servers/<id>/`.
Games can [share a read-only build](shared-runtime.md) from
`/pylon/tModLoader/<version>/`.
For shared mods, file uploads and selective releases, see the
[deployment guide](deployments.md). Hosts without `packRoot` can still start
existing worlds.

## Setup

Tested with systemd 252, cgroup v2, D-Bus and Polkit on Debian 12. The
controller uses `/usr/bin/systemctl` locally. No inbound control port is needed.

1. Build on Linux from the repository root with
   `CGO_ENABLED=0 go build -o pylon-host ./cmd/pylon-host`. Install the binary
   as root-owned `/usr/local/bin/pylon-host` on first setup. For the production
   layout, install the game service exclusion and `pylon-publish` from
   PylonInfrastructure as described in its `docs/operations.md`. Use
   `sudo pylon-publish pylon-host ./pylon-host "$HOST_SHA256"` for upgrades
   and `sudo pylon-publish tavernkeep ./tavernkeep "$API_SHA256"` for backend
   uploads. Use the expected SHA-256 from each build. These commands require
   downtime, retain the previous binary and leave service activation to the
   operator. If a game is busy, defer publication until maintenance.
2. Use separate unprivileged service accounts with writable home directories.
   Keep the units, config, binary and authorization rule operator-owned.
   Grant the Tavernkeep service `SupplementaryGroups=pylon-control` for the
   socket only. Anyone with socket access can control every configured game.

   | Account | Access |
   |---|---|
   | Tavernkeep | `pylon-control` for the Unix socket |
   | `pylon-host` | `pylon-control` primary group, `pylon-worlds` supplementary group |
   | `pylon` | `pylon-worlds` group, read access to tModLoader, individual game logs, mods, saves and official credentials |

3. Adapt [the example](pylon-host.example.json) to `/etc/pylon/host.json`
   (owner `root:pylon-worlds`, mode `0640`). Give each game the exact ID and
   port from `servers.go`. Use a separate world directory per game, owned by
   `pylon-host:pylon-worlds` with mode `2770`. Setgid keeps the selection
   and new saves accessible to both accounts. Give both users directory
   traversal on parent paths and group access to existing saves. Keep keys
   readable only by the game account. Config contains file paths, never keys.
4. Use absolute paths and a matching tModLoader installation with writable
   logs and a private Steam home per game. The example uses the bundled Linux
   dotnet runtime under each unit's `server/` path. Preserve the instance's
   mod set and launch arguments. Each
   argument is literal. The runner adds `-server`, `-port` and `-world`.
   Omit these flags, `-worldname`, `-autocreate` and conflicting config
   entries. Use a foreground process without any other restart wrapper.
   `-official` takes the secret file path. `-live` enables map capture. For
   isolated tests omit both, use an empty mod set, a disposable save and a
   loopback binding.
5. Install both service files under `/etc/systemd/system/` and
   [the Polkit rule](49-pylon-host.rules) in `/etc/polkit-1/rules.d/`.
   The rule permits only starting and stopping the eight named game units.
   Keep the ID list aligned with `servers.go`. Add
   `TAVERNKEEP_HOST_SOCKET=/run/pylon-host/control.sock` to Tavernkeep's
   environment. The API returns 503 when the socket is unavailable.
6. For the initial handover, schedule a maintenance window, back up worlds
   and retire the previous launcher. The controller cannot adopt outside
   processes. Reload systemd, enable and start **only** `pylon-host.service`
   and restart Tavernkeep to pick up its group and environment. The template
   instances are started on demand. Check the Host tab for each instance.

## Startup and recovery

- The example starts with all games stopped. Select a world in
  **Host**, then choose **Start**. Optional `initialWorld` is a top-level
  filename including `.wld` used before the first saved selection.
  `autoStart` is the initial policy. Website Start and Stop persist the
  requested state in `.pylon-desired`. On startup the controller restores
  requested games only when their unit is inactive. A direct operator
  `systemctl stop` does not update that preference. For maintenance, stop
  through the website or keep the controller disabled until ready.
- Stop sends SIGTERM to the wrapper, which sends the game's `exit` command
  and waits. A website restart requires a successful stop before starting
  a replacement. A stop timeout can force termination after 180 seconds.
  Inspect the game journal and saved world before starting after a failure.
- The wrapper copies tModLoader output to the journal and writes startup
  milestones to `.pylon-progress` in the instance's world directory. The
  controller only reads a milestone for the current systemd invocation.
  Update both Tavernkeep and the `pylon-host` binary for progress reporting.
  Existing game processes pick up the wrapper on their next normal start.
- Systemd retries unexpected exits after 10 seconds, with a limit of four
  starts per five minutes including manual starts. A failed unit stays
  down after the limit. Check `journalctl -u pylon-game@adventure-1.service`
  and resolve the cause before trying again. Controller logs are under
  `journalctl -u pylon-host.service`.
- CPU, memory, uptime and automatic restart counts are read on demand
  from each unit. A sustained 100% CPU equals one core. Memory includes
  the unit's cgroup cache. For host-specific limits, use per-instance
  systemd drop-ins. The supplied template does not cap CPU or memory.
  A running process is shown as online only after a fresh server probe.
- Older worlds in `PylonWorlds/world-*/` stay available. The picker persists an opaque ID in `.pylon-world`. The game
  holds an exclusive world directory lock through save and exit.
  Older saves remain until an admin deletes them in
  **Host**, which also removes their `.bak` copies. The selected world
  cannot be deleted. Monitor disk usage.
- To go back to an older world, stop the game, select it and start. To retire the controller, stop all games first. Disabling
  the controller alone leaves running units active. Remove the socket
  setting and rule and point replacement launchers at the selected saves.
