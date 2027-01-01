# Pylon operator CLI

Run `pylon help` over SSH for a short command list. Use `pylon help logs` or `pylon logs --help` for options. The CLI shares the website's Host controller and server feed.

## Inspect

```bash
pylon status
pylon status duels-1
pylon worlds adventure-1
pylon worlds adventure-1 --ids
pylon logs adventure-1 -f
pylon help select
```

- `status` shows the live world while running and the selected save while stopped. A dash means unavailable. Counts are cached, so always assume someone may be connected.
- `status duels-1` includes the save ID and available CPU, RAM and restart counts. When the live world differs from the launch save, both names appear.
- `worlds` lists the saves in `/pylon/servers/<id>/Worlds/`, newest first. Times are in UTC. The selected save has a green `*`. An ID column appears for duplicate names or with `--ids`. Bash completes server IDs and world names, using the ID for ambiguous names or names with spaces.
- Logs come from the individual game's systemd journal. The line limit applies before filtering common config, private and polling messages. Treat log output as private. Ctrl-C ends follow mode.
- Status and world lists adapt to the terminal width. Pipes and files get plain text. Set `NO_COLOR=1` for a monochrome table. Reload Bash suggestions with `source <(pylon completion bash)`.

## Live console

Use `pylon console <server> <command> [args...]` over SSH after the game finishes loading. For example, with the player online, run the first line once and check ErkySSC's reply with the second.

```bash
pylon console adventure-1 admin "Player Name"
pylon logs adventure-1 -n 20
```

ErkySSC's `admin` **toggles** the player's manual grant for this world. Running it again removes that grant. The player needs a verified Steam identity. Access survives reconnects and is saved with the world. To list manual grants, use `pylon console adventure-1 adminlist`.

The CLI joins arguments with spaces. Quote the entire line to keep literal quotes or a Bash comment character, as in `pylon console adventure-1 'admin #3'`. Send one line of at most 1024 bytes. Use `pylon stop` or `pylon restart` for shutdown.

“Sent” confirms a write to the current game's console. Check the game logs for the result, especially after an interruption or an uncertain reply. The controller never retries a command. Keep secrets out of command arguments and shell history.

## Operate

`pylon select <server> <world>` selects an existing save on a stopped server, such as `pylon select adventure-1 Adventure_208`. Use the ID when several saves share the name. `pylon start <server>` starts the selected save. The host supplies the port and world. All games read `/pylon/serverconfig.txt`.

`pylon generate <server> <name>` creates and selects an Adventure world on a stopped server. The production host archives the previous world in `/pylon/backups/archive/worlds/<server>/`. The size comes from the assigned AtlasGen config. By default the world uses Classic difficulty, random evil and a random seed.

```bash
pylon generate adventure-1 Adventure_208
pylon generate adventure-1 Adventure_209 --difficulty expert --evil crimson --seed 12345
pylon start adventure-1
```

Use `Adventure_<next match number>` or enter a custom name. The controller checks match numbers against live and archived worlds on all Adventure servers. It checks custom names on the selected server. ErkySSC shares characters by world name. Only the website reserves match numbers.

The CLI waits up to 16 minutes. After an interruption, `pylon status <server>` still shows the progress.

`pylon stop <server>` and `pylon restart <server>` disconnect players. Type the exact server ID at the prompt. Noninteractive use requires a trailing `--yes`. Restart depends on a clean shutdown. The host handles saving, locking and startup preferences.

Commands use the host revision read before confirmation. If the website or another operator changes it, inspect the new state before acting again. The CLI submits a change once and follows controller stages for up to five minutes (longer for `generate`). Ctrl-C stops waiting. A submitted operation may continue. After a timeout, interruption or uncertain reply, check `pylon status <server>` and `pylon logs <server>`. Running is a service state. Website probes can take longer to report players.

## Build and install on Linux

Run these checks in the repository. The smoke test uses a temporary configuration and a simulated Unix controller. Run it unprivileged with no access to the production socket.

```bash
go test ./internal/cli ./cmd/pylon ./internal/gamehost ./internal/worldgen
go vet ./internal/cli ./cmd/pylon
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags="-s -w" -o ./pylon ./cmd/pylon
python3 -B deploy/test_pylon_cli.py ./pylon
./pylon completion bash > pylon.bash
bash -n pylon.bash
sha256sum pylon pylon.bash
```

Verify the checksums after transfer. Install the binary as `/usr/local/bin/pylon` (root-owned, 0755) and `pylon.bash` as `/usr/local/share/bash-completion/completions/pylon` (root-owned, 0644). Stage each file in its destination directory, then publish atomically. Preserve previous versions for rollback. Verify with `pylon status`, `pylon worlds <server>` and Bash completion. For CLI-only updates, leave services running and compare game PIDs, uptimes and selections before and after. Roll back the CLI by restoring only those two files, or removing them on a first install.

### First console rollout

Build the matching `pylon-host` binary for both the controller and game wrappers.

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags="-s -w" -o ./pylon-host ./cmd/pylon-host
sha256sum pylon-host
```

Schedule the usual host upgrade with the games stopped. Once the games start with that build, console commands work live. Each wrapper opens `Worlds/.pylon-console.sock` for the controller when tModLoader reports `Server started` and closes it before saving on shutdown. Check delivery with `pylon console adventure-1 playing` and `pylon logs adventure-1`.

## Access and sync

The installed CLI and controller both default to `/pylon/config/host.json`. The CLI fails if it cannot read this file.

Use an operator account with access to `/pylon/config/host.json`, `/run/pylon-host/control.sock` and the game journal. No permissions are granted by the CLI. The Host tab sees changes on its next refresh. Socket operations bypass website logins and do not add records to the website admin audit history.

The CLI looks up server IDs and ports on each invocation. The optional `http://127.0.0.1:8080/servers/v1` feed must match both ID and port. The CLI ignores stale samples, samples at least 30 seconds old and samples predating the current process when uptime is known. For isolated tests, pass both `--config FILE` and `--socket PATH` before the command to keep all control operations on the test socket. A nondefault path disables the website probe. Logs always use the local journal.
