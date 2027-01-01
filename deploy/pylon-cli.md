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

## Operate

`pylon select <server> <world>` selects an existing save on a stopped server, such as `pylon select adventure-1 Adventure_208`. Use the ID when several saves share the name. `pylon start <server>` starts the selected save. The host supplies the port and world. All games read `/pylon/serverconfig.txt`. Leave `world` and `port` commented there.

`pylon generate <server> <name>` creates an Adventure world on a stopped server, then selects it. Existing worlds are kept. The size comes from the assigned AtlasGen config. Defaults are Classic, random evil and a random seed:

```bash
pylon generate adventure-1 Adventure_208
pylon generate adventure-1 Adventure_209 --difficulty expert --evil crimson --seed 12345
pylon start adventure-1
```

Use `Adventure_<next match number>` or enter a custom name. The CLI checks `Adventure_` names across Adventure servers and rejects any name already used on the target server because ErkySSC shares characters by world name. Only the website reserves numbers, so avoid generating the same number in both places at once.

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

Verify the checksums after transfer. Install the binary as `/usr/local/bin/pylon` (root-owned, 0755) and `pylon.bash` as `/usr/local/share/bash-completion/completions/pylon` (root-owned, 0644). Stage each file in its destination directory, then publish atomically. Preserve previous versions for rollback. Verify with `pylon status`, `pylon worlds <server>` and Bash completion. Compare game PIDs, uptimes and selections before and after. Roll back by restoring only those two files, or removing them on a first install. Leave `pylon-host` and running services alone.

## Access and sync

The installed CLI and controller use `/pylon/config/host.json`. The CLI fails if it cannot read this file. Deploy both together so generation warnings remain visible in status without interrupting progress for start, stop and restart.

Use an operator account with access to `/pylon/config/host.json`, `/run/pylon-host/control.sock` and the game journal. No permissions are granted by the CLI. The Host tab sees changes on its next refresh. Socket operations bypass website logins and do not add records to the website admin audit history.

The CLI looks up server IDs and ports on each invocation. The optional `http://127.0.0.1:8080/servers/v1` feed must match both ID and port. The CLI ignores stale samples, samples at least 30 seconds old and samples predating the current process when uptime is known. For isolated tests, pass both `--config FILE` and `--socket PATH` before the command to keep all control operations on the test socket. A nondefault path disables the website probe. Logs always use the local journal.
