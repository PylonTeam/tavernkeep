# Shared tModLoader runtime

Each game can use a specific tModLoader version. systemd mounts that build
read-only at `/pylon/servers/<id>/server/` for that game alone. This is a
real directory. Over SSH you see the underlying directory, which may be
empty. The generator keeps its own installation.

| File or directory | Stored on the host |
|---|---|
| tModLoader, bundled dotnet, native libraries and content | `/pylon/tModLoader/<version>/` |
| `server/tModLoader-Logs/` inside the unit | `/pylon/servers/<id>/logs/` |
| `server/banlist.txt` and `server/steam_appid.txt` inside the unit | Separate files under `/pylon/servers/<id>/` |
| Steam home, workshop, worlds, mods, configs and characters | Each server's `home/` and `save/` |

The [gamemode package store](deployments.md) remains independent. A runtime
assignment changes neither the selected world nor the mod release.

## Install and migrate

1. The helper assumes the new layout is in place. It does not move data or
   rewrite `host.json`. Keep `/pylon/`, `/pylon/servers/` and each server's
   top-level directory under root control and accessible to `pylon-worlds`.
   Check every absolute path in [the host config](pylon-host.example.json).
   The launch directory, dotnet and native libraries use
   `/pylon/servers/<id>/server/`. Check `HOME`, `-tmlsavedirectory`, the
   workshop directory and any `-config` or wrapper paths. Keep each game's
   ports and create its workshop directory before launch.
2. As root, stage one trusted Linux build with a `.ver` file, executable
   `dotnet/dotnet`, content and native libraries. Use an unpacked, verified
   copy with real files. Check the build before trusting it across modes.

   ```sh
   bash deploy/shared-runtime.sh stage /path/to/verified/build
   ```

3. During maintenance, stop a pilot instance through **Host** and keep it
   stopped until assignment finishes. Back up the original runtime, bans
   and game data. With the version printed by the previous command, run

   ```sh
   bash deploy/shared-runtime.sh assign v2026.10.3.1 adventure-1
   ```

   This seeds the private files once and saves the chosen version in
   `/pylon/systemd/pylon-game@<id>.service.d/50-shared-runtime.conf`.
   It copies that file to the matching directory under `/etc/systemd/system/`
   and reloads unit definitions. It never starts or stops games. If a
   first assignment finds conflicting private files, reconcile the copies
   before retrying. Keep them owned by `pylon` with mode `0600`. Old logs
   stay in the original installation. New logs go to the instance's `logs/`.
4. Start that instance through **Host**. Verify the selected world, game
   probe, log feed and clean save on stop. Check the mounted version and
   permissions inside the running unit with

   ```sh
   pid=$(systemctl show -p MainPID --value pylon-game@adventure-1.service)
   nsenter -t "$pid" -m -- findmnt -R /pylon/servers/adventure-1/server
   nsenter -t "$pid" -m -- cat /pylon/servers/adventure-1/server/.ver
   ```

   Expect a read-only runtime and three writable mounts. Repeat for the
   other stopped instances. One assignment can name multiple stopped IDs.
5. To reclaim space, archive each inactive instance's old installation
   off-host after verification. Retain an empty real `<id>/server/` directory
   as the mount point. Do this only while the unit is stopped. Do not remove
   `logs/`, `banlist.txt`, `steam_appid.txt`, `home/` or `save/`.

## Upgrades and recovery

Stage a new version alongside the old one. Assign it to stopped instances
and start them normally. To revert, assign the previous version while the
instance is stopped. Keep versions referenced by running units or drop-ins.
The helper refuses to overwrite a staged version.

To leave shared mode, stop the unit, restore its original installation if
archived, move the latest private ban list and Steam app ID back into
the instance's original `server/` directory after backing up both copies.
Remove that game's `50-shared-runtime.conf` from both `/pylon/systemd/` and
`/etc/systemd/system/`, then run `systemctl daemon-reload` before starting.
The two private files are bind mounts. Update them in place while running,
or replace them while stopped. Additional mods that write into the runtime
directory need their own writable path or a change to use the save directory.
