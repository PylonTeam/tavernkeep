# Running the game servers

Use **Host** on the website or the [pylon CLI](pylon-cli.md) over SSH.
See [Mod deployments](deployments.md) to update a gamemode.

For setup, upgrades and moving to another machine, follow
[PylonInfrastructure](https://github.com/PylonTeam/PylonInfrastructure#readme).
It owns the [host config](https://github.com/PylonTeam/PylonInfrastructure/blob/main/host.example.json),
[systemd units](https://github.com/PylonTeam/PylonInfrastructure/tree/main/systemd)
and [Polkit rule](https://github.com/PylonTeam/PylonInfrastructure/blob/main/linux/49-pylon-host.rules).
Build the controller on Linux with `CGO_ENABLED=0 go build -o pylon-host ./cmd/pylon-host`.
Wait until all games have stopped before updating the controller or API.

## How it works

`pylon-host` reads `/pylon/config/host.json`. The controller handles requests from
Tavernkeep and the CLI over `/run/pylon-host/control.sock`. Anyone with socket
access can control every game. Each game runs in its own systemd service,
such as `pylon-game@adventure-1.service`.

All games and the world generator share `/pylon/tModLoader/<version>/`.
Each game keeps its own logs, mods, configs and worlds in `/pylon/servers/<id>/`.
The generator uses a temporary save. Adventure loads only AtlasGen and its
config during generation. The game loads the full package at startup.

## Worlds

Stop the game before switching worlds. Choose an existing world in **Host**
or generate one, then start the game. Generation selects the new world.
Only one generation runs at a time across the host. Restarting the controller
cancels it.

The picker lists `.wld` files directly in `Worlds/`. Keep each `.twld` sidecar
and its backups with the world. `Worlds/.pylon-world` stores the selected ID,
which depends on the relative filename. After a rename, select the world
again. Before the first selection, `initialWorld` can supply a filename such
as `Arenas.wld`.

On the production host, generating a new Adventure world archives the old
save under `/pylon/backups/archive/worlds/<id>/`. The controller reads the
archive location from `PYLON_WORLD_ARCHIVE`. Changing the selection alone
leaves the files in place. To restore a world, stop the server, extract the
ZIP into a temporary directory and copy the `.wld` and `.twld` into
`Worlds/`. Select the restored world with `pylon select`. If you plan to
play on it, move the original ZIP to a separate backup folder first.
The host won't overwrite an existing ZIP if the save has changed.

## Recovery

- `Worlds/.pylon-desired` remembers starts and stops from **Host** or the
  CLI. It takes precedence over `autoStart` when the controller starts.
  A direct `systemctl stop` leaves that preference unchanged.
- A normal stop sends `exit` and waits for the save. After 180 seconds
  systemd may force the game to stop. Check the world and journal before
  retrying a failed shutdown.
- Check `pylon status adventure-1` and `pylon logs adventure-1` for startup
  progress. For controller errors, run `journalctl -u pylon-host.service`.
  Systemd retries unexpected exits after 10 seconds, with a limit of four
  starts per five minutes including manual starts.
