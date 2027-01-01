# Mod deployments

Use **Servers → Admin → Deployments** to update Adventure, Arenas or Duels.
Each gamemode has a default package and one shared draft. Applying a change
updates the default. Each server installs it the next time it starts.
Running games keep their current mods.

## On the website

- Use the **On** switch to enable or disable a mod. Required dependencies
  must stay on. Disabled mods keep their files and settings.
- Use the gear to edit a config, **Edit JSON** to add fields or **Add mod**
  to upload a file. Keep secrets out of configs.
- Select **Build** beside a GitHub commit. You can start other builds while
  you wait, even for the same gamemode. A build leaves the draft and
  running games alone.
- Select the finished builds you want and stage them together. Include
  matching dependencies when updating several mods. If a build fails,
  open the GitHub run and retry that mod.
- Review the whole draft, including any edits from other operators.
  Deploy it once to create one release, or discard the changes.
- Open **Releases** to inspect an earlier pack or restore it. Finish or
  discard any draft before restoring.

## From the command line

Run `deploy/deploy.py` with Python 3 on Windows or Linux. Files come from the
machine running the script. The host needs curl and the operator needs access
to `/run/pylon-host/control.sock`. For remote use, configure an SSH alias,
known host key and noninteractive authentication. Omit `--ssh games` when
running on the host.

```sh
python3 deploy/deploy.py --ssh games stage adventure PvPFramework.tmod PvPFramework_ServerConfig.json
python3 deploy/deploy.py --ssh games status adventure
python3 deploy/deploy.py --ssh games deploy adventure
```

`status` lists the default and draft mods, then compares each server's
installed package with the one it will use at its next start. A server
shows `unknown` until it records its first installation.

Staging adds to the current draft or starts from the default. Include
dependencies in the same upload. New mods start enabled. Use
`discard adventure` to drop the draft. Add `--revision <prefix>` to
`stage`, `discard` or `deploy` to require the revision you reviewed.
Use at least eight characters from the revision shown by `status`.

Upload at most 128 MiB at a time, 1 MiB per JSON config and 256 MiB per
assembled package. Keep original filenames. Only deploy trusted code.
A mod runs with the game account's access to server files and keys.

## First import

Skip this step if the gamemode already has a package. Unpack each pack into
a separate directory with regular files. `Mods/enabled.json` lists the mods
to import. Include their `Mods/<name>.tmod` files and any matching
`ModConfigs/<name>_<config>.json` files. The importer rejects symlinks,
including links in a running server's mod directory.

```sh
python3 deploy/deploy.py init adventure --save ./import/adventure
python3 deploy/deploy.py init arenas --save ./import/arenas
python3 deploy/deploy.py init duels --save ./import/duels
```

## Host setup

Start with the [host setup guide](README.md). Set `packRoot` to
`/pylon/gamemodes` in `/pylon/config/host.json`. The controller owns this
directory (`pylon-host:pylon-worlds`, mode `2750`). Use
`-tmlsavedirectory /pylon/servers/<id>` and set `worldDir` to
`/pylon/servers/<id>/Worlds`. Adventure generation requires bubblewrap,
user namespaces, AtlasGen and `AtlasGen_WorldConfig.json`.

Admins can view package status. For website writes, add the operator's
SteamID64 to both `admin_steam_ids.txt` and `deploy_steam_ids.txt` under
`/pylon/backend/secret/`, one ID per line. The
[production proxy](https://github.com/PylonTeam/PylonInfrastructure/blob/main/proxy/nginx.conf)
allows 129 MiB requests and 180-second timeouts at `/admin/deployments`.

### GitHub builds

Follow [PylonDev's build guide](https://github.com/PylonTeam/PylonDev/blob/main/Tools/ServerBuild.md).
Set `TAVERNKEEP_BUILD_TML_VERSION` to the installed release tag. Put the
following tokens in `/pylon/backend/secret/`.

| File | Access |
| --- | --- |
| `mod_sources.token` | Contents read on the mod repositories |
| `mod_actions.token` | Actions read/write on PylonDev |

Build dependencies first, then their dependents with the same operator
and mode. If commit pins conflict, rebuild the affected dependents before
staging. Discarding a build removes it from the queue or cache. It leaves
any already-staged changes in the shared draft.

Tavernkeep runs up to three builds at a time. Each job records the exact
source commits used by GitHub Actions. Verified builds are available for
up to 24 hours. Closing the page leaves the jobs running. Restarting the
API clears the temporary builds and interrupts live map recording.
After a token change, schedule an API restart and check GitHub Actions
before retrying interrupted work. Already-staged changes survive a restart.

## Releases and rollback

`/pylon/gamemodes/<mode>/Mods` and `ModConfigs` link to the default release.
The controller keeps releases under `releases/<id>/` and records the last
50 actions in `index.json`. Editing a release directly breaks verification.

Before launch, the runner verifies the assigned package, links the server's
`.tmod` files to it and writes local configs and `Mods/enabled.json`.
`.pylon-installed` records the pack ID. A failed installation blocks startup.

Release numbers start at 1 for each gamemode. The controller keeps the
latest 20 releases, including the default. It also protects the draft
and packs still installed on a server. Older installations start with the
assignments recoverable from the index and the packs still on disk.

Back up each mode’s `index.json` and `releases/` together before upgrading.
When the controller links defaults at startup or first reads an unnumbered
index, it verifies the available assignments and persists their numbers.
Keep that backup for rollback. An older controller can discard numbering
on its next write.

Restoring #17 while #20 is active creates #21 with the exact contents
of #17. Both numbers refer to the same verified files. This restores mods,
configs and the enabled list. On the next launch, the installer backs up
and removes files unique to the previous installed manifest, including
configs added after #17. Unmanaged files, worlds and player data stay as
they are.
Keep an independent backup if you need a release beyond the last 20.
