# Shared gamemode packages

Use **Servers → Admin → Mods** to stage files once for Adventure, Arenas or
Duels. Each gamemode has a default package. Servers follow that default
unless an operator overrides it for a specific server. Changes take effect
on the next start. Deployments leave running games online and stopped
servers stopped.

## Before enabling uploads

- Use the paths in [the host config](pylon-host.example.json) or adjust
  the examples below to match your installation. Install the updated
  `pylon-host` binary for both the controller and game units, and update
  Tavernkeep with the same revision. Back up the DB and each instance's
  Mods, ModConfigs, Worlds and ErkySSC directories before migration.
- Set `"packRoot": "/pylon/gamemodes"` in `/pylon/config/host.json`. The
  parent must be controlled by root. Create the package directory once with
  `install -d -o pylon-host -g pylon-worlds -m 2750 /pylon/gamemodes`.
  Preserve the setgid bit so the game account can read releases and cannot
  change them. Keep the existing `pylon-control` socket private.
- Each launch must supply `-tmlsavedirectory /pylon/servers/<id>/save` and the
  configured world directory must be its `Worlds` child. The game account
  needs write access to this save directory, Mods and ModConfigs. Old rollout
  scripts installed root-owned packages in sticky directories. During
  maintenance with that slot stopped, give the game account ownership of
  the private Mods and ModConfigs folders and writable JSON files. The Linux
  runner links each `.tmod` to an immutable release. Keep its target owned
  by the controller. Protect runtime definitions, keys and controller data.
  No startup script should recopy old configs over these files.
- Keep the dedicated generator separate. Managed Adventure requires Linux
  bubblewrap at `/usr/bin/bwrap`, permitted unprivileged user namespaces,
  a matching tML runtime in `generator.dir` with a `tModLoader-Logs` directory,
  and a complete Adventure package with AtlasGen enabled and
  `AtlasGen_WorldConfig.json`. The host verifies the full assignment, then
  copies only AtlasGen and its config into the temporary save. The game
  installs the full assigned package at startup. Keep the gameplay mods
  enabled in the release. Only the generator runtime and system libraries
  should be in the read-only mounts. Generation uses private networking,
  a disposable save and no official key. Check these settings on a test
  Linux host before enabling Adventure generation.
- Use the existing `TAVERNKEEP_HOST_SOCKET` and configure the API reverse
  proxy to permit 129 MiB only at `/admin/deployments` and an upstream
  timeout of 180 seconds (see `nginx.conf`). Keep all uploads off public
  static storage. Reload the controller and API in your maintenance window.
- Every admin may view package status. Add only trusted release operators'
  SteamID64 values to **both** `secret/admin_steam_ids.txt` and
  `secret/deploy_steam_ids.txt` under Tavernkeep. These are private files,
  one ID per line. A missing deployment list disables website writes.
  There are still two site roles. A mod runs code with the privileges of
  the game account, which may have access to other games' data and keys.
  Anyone with local control socket access is also a trusted operator.
  File checks do not establish authorship or runtime compatibility.

## Mod Manager

- Click **Enabled** or **Disabled** to stage a change. The controller checks
  required dependencies and game mode rules. A disabled mod stays in the
  package along with its settings. Uploading a replacement keeps its state.
  Legacy imports include only enabled mods. Update the controller and game
  runners together before staging disabled mods.
- Open the gear to edit a mod's existing config. The form edits values in
  the file. Use **Advanced JSON** to add fields or **Upload mod** to add a
  new config. Keep secrets out of mod configs. Only deployment operators can
  read their content. JSON checks cannot guarantee a mod accepts every value.
- Click **GitHub** beside a mod or **Upload mod → Add from GitHub** to add
  one. Confirm the preferred branch or select another and choose **Build &
  stage**. Tavernkeep resolves commit IDs for the mod and its dependencies,
  dispatches the PylonTeam/PylonDev workflow on main, verifies the returned
  archive and submits one file to the same staging path used for uploads.
  If the pack changed, refresh and review it before starting a new build.

### Optional GitHub setup

Install PylonDev's `.github/workflows/build-server-mod.yml` on its protected
main branch and configure its `PYLON_MODS_READ_TOKEN` Actions secret for
read-only access to the catalogued source repos. See PylonDev's
`Tools/ServerBuild.md` and PylonInfrastructure's `docs/mod-builds.md`.
Set `TAVERNKEEP_BUILD_TML_VERSION` to the server's release tag (for example
`v2026.10.3.1`). Under Tavernkeep's private `secret` mount, provision
`mod_sources.token` with Contents read on the mod repositories and
`mod_actions.token` with Actions read/write on PylonDev only. Restart the
API after rotating these credentials. Missing settings disable GitHub builds
without affecting the manual controls. Any selected branch can execute code
on the build runner and, once assigned, on game servers. Restrict operators
and review source changes before selecting them.

Build progress is held in memory for up to one running job per mode. Closing
the dialog leaves the job running. Restarting Tavernkeep interrupts tracking.
Check the draft and GitHub Actions before retrying an interrupted operation.

## Import and operate

Run the following on the Linux host as an operator with access to the
source saves and controller socket. Choose an authoritative, backed-up
instance for each mode. Review any existing differences first. Import
reads enabled mods and matching config JSON only. It sets the default for
all servers of that gamemode, including servers added later.

```sh
python3 deploy/deploy.py init adventure --save /pylon/servers/adventure-1/save
python3 deploy/deploy.py init arenas --save /pylon/servers/arenas-1/save
python3 deploy/deploy.py init duels --save /pylon/servers/duels-1/save
python3 deploy/deploy.py status adventure
```

Import is local-operator-only and refuses to replace an initialized mode.
The old rollout scripts assume a fixed directory layout and pinned package
hashes. Retire them once this workflow is enabled.

The same CLI works on Windows or Linux with Python 3 and an SSH host alias.
Files are read on the machine running the script. Remote calls need a known
SSH host key and noninteractive authentication. The Unix socket client
requires curl on the Linux host. This example updates the Adventure default.

```sh
python deploy/deploy.py --ssh games stage adventure PvPFramework.tmod PvPFramework_ServerConfig.json
python deploy/deploy.py --ssh games status adventure
python deploy/deploy.py --ssh games deploy adventure
```

- Staging merges files into the current draft or gamemode default. New mods
  are enabled automatically. Use original filenames. Include dependencies
  together. Upload at most 128 MiB at once, 1 MiB per config and 256 MiB per
  assembled package. The controller checks metadata, declared dependency
  versions, internal checksums, config ownership, JSON and AtlasGen limits.
- Check `status adventure` for the default, draft and each server's installed
  and next-start packages. Add `--revision <prefix>` with at least eight
  characters of the reviewed revision to guard a CLI write.
- `deploy adventure` makes the draft the default. Overrides stay in place
  unless they match the new default, in which case those servers resume
  following it. The legacy `--all` flag works only when no overrides exist.
- With a draft, `deploy adventure --targets adventure-1 adventure-3` uses it
  only for those servers. This consumes the draft and keeps the default.
- Without a draft, the same `--targets` command returns those servers to
  the current default and future updates. Use `discard adventure` to drop
  an unwanted draft first.
- Remove `--restart` from older scripts. The CLI rejects that option before
  contacting the controller or changing any assignments. Schedule any
  restart separately in **Host** between matches.
- The runner verifies the assigned snapshot under the world lock, backs up
  replaced files, then syncs the instance before tML launches. A failed
  installation prevents launch. Existing worlds retain their own dimensions.
  Old `atlas.py` launch wrappers are redundant on managed slots.
- `/pylon/gamemodes/<mode>/Mods` and `ModConfigs` are read-only links to
  the default package. Releases live under `<packRoot>/<mode>/releases/<id>/`.
  Use the website or CLI for changes. Editing snapshots breaks their integrity
  checks. `index.json` records the default, draft, overrides and last 50
  deployment actions. Tavernkeep records website admin writes in SQLite.
- The installed ID is recorded after synchronization. Until the first
  managed start it is unknown. A running version comes from the game probe.
  Monitor disk usage. Previous snapshots, including discarded drafts,
  remain on disk. Keep referenced releases and the instance's
  `save/.pylon-backups/` copies for recovery. To recover manually, stage
  the known-good files as a new release and assign the intended targets.
  The rollback takes effect on their next start. World and character files
  are separate.
