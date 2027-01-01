# Running the game servers

Sign in with Steam on [Servers](https://emyhrberg.github.io/PylonWebsite/#servers),
select a server and open **Server Manager → Host**. Website admins can use
**Start**, **Stop** and **Restart**. Check **Info** for players first.
Stopping or restarting disconnects everyone and discards any temporary arena.

To update a whole gamemode, open **Deployments** at the bottom of the server
list. Pick the mode. Use **Add mod** for a `.tmod` or select the gear, edit the
settings and choose **Save config**. Open **Review changes** to check the
shared draft, then confirm the mode, for example **Deploy to Adventure**.
Each server loads the release on its next start. See [Mod deployments](deployments.md)
for [access requirements](deployments.md#host-setup), builds and rollback.

Over SSH, run `pylon status` to check all servers. Use the
[pylon CLI](pylon-cli.md) for individual commands such as `pylon stop adventure-1`.

## Host setup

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

All games read `/pylon/serverconfig.txt` and share the tModLoader install
at `/pylon/tModLoader/<version>/` with the world generator.
Each game keeps its own logs, mods, configs and worlds in `/pylon/servers/<id>/`.
The generator uses a temporary save. Adventure loads only AtlasGen and its
config during generation. The game loads the full package at startup.

## Worlds

Stop the game before switching worlds. In **Host**, pick an existing save
under **Select world** and press **Start**.

For a new Adventure world, leave the suggested name untouched under
**Create new world**. The website reserves `Adventure_<next match number>`
when generation begins. Choose **Create world**, wait for the new save to
be selected, then press **Start**.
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

### Migrating older saves

Before generating a world after an upgrade, check `Worlds/PylonWorlds/` and
the former `save/Worlds/` under each server directory. The host blocks
generation if it finds an old world there. It never picks a version for you.

1. Stop the game and back up the complete server directory, including hidden
   files. Record which world was selected.
2. Copy each `.wld` and its matching `.twld`, `.bak` and `.bak2` files directly
   into `Worlds/`. Preserve dated backup ZIPs in `Worlds/Backups/`. Keep
   conflicting versions separately until you have identified the right pair.
   Never overwrite an existing file.
3. Verify the copies against the originals. Move the old directories to your
   backup storage. Run `pylon worlds <id> --ids`, then `pylon select <id> <world>`
   to record the new ID. Confirm the selection before starting the game.

## Backups

The scheduled database backup excludes game saves. With the game stopped,
back up the complete `/pylon/servers/<id>/` directory, including hidden files,
`Worlds/` and the characters in `ErkySSC/`. The server's `.pylon-backups/`
holds files replaced during package installation. Preserve the Adventure
archive ZIPs and [gamemode releases](deployments.md#releases-and-rollback)
separately.

## Recovery

- After an interrupted deletion or archive cleanup, restart the controller
  with the game stopped. It restores files from `Worlds/.pylon-removing/`.
  A conflict blocks use of the save. Back up both versions, check the host
  journal and move the conflicting live copy to separate storage before
  retrying recovery.
- If ZIP publication failed after selection, check the selected world and
  keep the old live saves. The next generation can reuse an identical ZIP.
  If a save changed, preserve the old ZIP separately before retrying.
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
