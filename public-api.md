# Public servers, matches and leaderboards

Anonymous GET routes allow the GitHub Pages origin at
`https://emyhrberg.github.io`. Local Vite development proxies only public reads.

## Game API versions and accolades

Use the exact version segment `v1` for game API reads and JSON writes.
`POST /match/v2` accepts a multipart match submission with a replay.
The separate match log upload still uses `PUT /match-logs/v2/:id`.
Unsupported versions such as `v3` and suffixes such as `v1extra` return
400. Missing or nonnumeric version paths and `v0` return 404.
Game API database failures return 500 with `{"errorText":"database issue"}`.
Gin retains the underlying error for server-side reporting.

`POST /profile/equip/v1` equips an owned `name` for the given `prototype`.
An unknown or unowned item returns 404 and leaves the slot unchanged.
A null or omitted `name` clears the slot. Both successful operations return 204.

`GET /accolades/v1?owners=all` returns every owner as a SteamID string,
grouped by accolade and sorted lexicographically within each array.
For example, `{"gold":["17","42"],"silver":["42"]}` lists two gold holders.
The original `GET /accolades/v1` returns the first owner in that order as
a single string per accolade, such as `{"gold":"17","silver":"42"}`.
Both forms return `{}` when there are no accolades. Supplying `owners`
more than once or with a value other than `all` returns 400.

## Website sign-in

The website at `https://emyhrberg.github.io/PylonWebsite/` calls
`https://api.tpvpa.terraria.sh` with credentials included. Only the Pages
origin is allowed. All projects on that origin share browser permissions.
Game clients continue using Steam tickets and official server keys.

- Send an empty `POST /auth/login`, then navigate to the Steam URL in
  the JSON `url` field. The browser has ten minutes to finish.
- Steam redirects to the Pages site. Remove the query from the browser
  address and forward its parameters once to `POST /auth/callback` as
  `application/x-www-form-urlencoded`. Tavernkeep checks the one-time
  login cookie and verifies the response with Steam. Success returns 204.
- Fetch `GET /auth/session` with credentials included. A guest receives
  `{"steamId":null,"role":"player"}`. Signed-in users receive a SteamID64
  string and either `player` or `admin`.
- Send an empty `POST /auth/logout` with credentials from the website to end
  the current browser session. Success returns 204, including for guests.

Tavernkeep creates `web_sessions` in the existing SQLite database on startup.
Both cookies are Secure, HttpOnly, host-only and partitioned under the
Pages site. All four requests originate there so the browser uses the same
cookie partition. The session cookie contains a random token. SQLite stores its hash,
SteamID64 and fixed expiry, 30 days from sign-in. Restarts preserve completed
sessions. An interrupted sign-in must start again. Successful sign-ins remove
expired rows.

### Website admins

Create `./secret/admin_steam_ids.txt` in the Tavernkeep working directory
to grant admin access. Use one SteamID64 per line. Blank lines and anything
after `#` are ignored. Keep this file private and writable only by trusted
operators. An empty, missing or unreadable file grants no admin access.

The server checks the current file on each session read and protected request.
Use `webAuth.requireAdmin` on any admin endpoint. Removing an ID changes that
user to Player without ending their session. Website roles are independent of
in-game permissions and grant no database editor access.

### Game and inventory controls (admins only)

The website sends a credentialed form POST to `/admin/command` with a
configured server `id`, an `action` and a JSON object in `payload`. The
exact Pages origin, session and current admin list are checked on every
request. Responses are private and uncached. The response is the new state
or an error. A timeout after dispatch means the result is unknown. Refresh
before deciding whether to repeat the operation.

| Action | Accepted input |
|---|---|
| `game.read` | Empty object. Returns the active mode, stage, clock, enabled actions and settings. |
| `game.control` | Current event, stage, revision and control, plus an integer value or previous setting where needed. PylonMatch validates against the active game. |
| `inventory.read` | Optional SteamID64 string. Returns verified online players and the selected player's 58 carried slots. Updated servers include a connection fingerprint, separate `admin.world` and `admin.auto` flags, team, life, session duration in seconds, `heldItem` and `heldItemType` (0 for an empty hand) for each player. |
| `player.admin.grant`, `player.admin.revoke` | Exactly `steamId` (SteamID64 string) and `connection` (the 32 uppercase hex characters from that player's row). Set or remove a grant in the current world only. ErkySSC checks the connection and character again and protects auto admins. Audit targets include both server and player. |
| `player.team`, `player.freeze` | The current row's `steamId` and `connection`, plus `team` (0 through 5) or `frozen` (boolean). A disconnect clears freeze. |
| `player.kick`, `player.ban` | Row identity and a plain single-line `reason` of 1–120 characters. Kick disconnects once. Ban also denies re-entry to this world. Auto admins are protected from both and from freeze. |
| `player.bans`, `player.unban` | Send `{}` to list world bans. Remove a ban with the returned `world`, `steamId` and entry `revision`. An older list cannot revoke a replacement ban. |
| `player.abilities.read`, `player.abilities.edit` | Row identity returns a revision and editable fields with allowed ranges. Send the same identity, `revision`, one `key` and an explicit boolean or numeric `value` to change it. |
| `inventory.edit` | Row identity, active `loadout`, slot target, `expected` item, replacement `type`, `stack` and `prefix`. Use all zeroes to clear. With `moveTo`, these zeroes instead request a move or swap. |
| `message.send` | One line of plain text in `text`, up to 220 characters. Square brackets are reserved for game markup. The website sends one request per selected online server. |

Use the `playerActions` returned by `inventory.read` and the selected
character's `canEdit` flag. Older packs may only provide a viewer. The
connection fingerprint covers both the verified connection and character.
Writes are audited by server and Steam ID. A changed identity, edited item
or stale revision requires a fresh read before another attempt.

Carried targets use `slot` 0–57. Equipment uses `slot: 0`, the opaque
`gear` row ID and `role` (`equipped`, `vanity` or `dye`). Each target,
including `moveTo`, requires `expected` with `type`, `stack`, `prefix` and
`revision`, or null for an empty slot. The game checks the active loadout,
slot unlocks, item compatibility and both revisions before a swap. A save
warning means the live change applied but persistence is unconfirmed.

Pylon on an official dedicated server polls `POST /official/command?port=…`
over HTTPS. The worker must present the official key and connect from the
community host or loopback. Keep the reverse proxy's client IP forwarding
configured. A poll waits up to five seconds. Pylon runs commands on the
game thread and posts the ID and result to `/official/command/result` with
the same port and key. No new game listener is needed. A missing worker
times out after two seconds. A received command expires after five seconds
from submission. Keep both host clocks synchronized. Writes log the admin
SteamID, server ID, action and HTTP status without the command body.

Admins can check game writes in `GET /admin/manage/activity`. A command
event's `result` is `accepted` when the worker confirms success, `failed`
when the worker reports an error or the command never reached it, and
`unconfirmed` when the request times out or is canceled after dispatch.
For a grant or revoke, the target is `<server id>/<SteamID64>`. If the
outcome is unconfirmed, refresh `inventory.read` and check the player's
current `admin.world` flag before deciding whether to try again.

### Linux host controls (admins only)

`POST /admin/host` uses the same credentialed form, allowed origin and
current Steam admin check as `/admin/command`. Send the server `id`, an
`action` below and a JSON object in `payload`. The backend resolves the
configured server port. The browser never supplies a launch command or path.

| Action | Payload |
|---|---|
| `host.read` | `{}` |
| `host.info` | `{}` |
| `host.start`, `host.stop`, `host.restart` | Current `revision` |
| `host.select` | Current `revision` and an opaque `world` ID |
| `host.generate` | Current `revision` and `options` with `name`, `seed`, `size`, `difficulty`, `evil` |

Use lowercase values for size (small, medium, large), difficulty (journey,
classic, expert, master) and evil (random, corruption, crimson). When
`atlas: {width, height}` is present, send `size: "atlas"`. Dimensions come
from the assigned package. A blank seed requests a random seed. On Adventure,
`nextName` suggests the first number above the completed Adventure count,
existing numbered saves and prior SQLite reservations. Omit `name` or leave it
empty to reserve the next number at generation time. An explicit name is used
as submitted and skips reservation. Interrupted automatic requests can leave gaps.

Each successful request returns `revision`, `state`, `worlds`, `selected`,
`canGenerate` and optional `problem` or `nextName`. Each world contains an
opaque ID, name, size in bytes and modification time in Unix milliseconds.
The Host tab polls `host.read` every five seconds while visible, more often
during transitions. States are `stopped`, `starting`, `running`, `stopping`,
`restarting`, `generating` and `crashed`. Running means the service is active.
Use a fresh server probe to determine whether players can connect.

The optional admin-only `operation` holds the current or most recent
`start`, `stop`, `restart` or `generate` run for this slot. Its `id` stays
stable as the revision changes. Use `serverNow`, `startedAt` and optional
`endedAt` (Unix milliseconds) for timers. A run can be `running`, `complete`,
`failed` or `cancelled`. Ordered `steps` have an ID, label, state and their
own observed times. Pending and skipped steps have no measured duration.
`estimated` marks inferred stages or pass ranges. Reopening the page
retrieves the same run until another replaces it or the controller restarts.

During generation, `generation` contains `evil`, the current pass `message`,
and `overall` and `current` percentages from 0 to 100. An empty message means
the generator is preparing. The optional `passes` list preserves order and
repeated names. `passNumber` starts at 1. When `passRangeEnd` is present,
the vanilla progress readings place the current pass in that inclusive
range. `passesComplete` marks the end of generation passes. Only the return
to `stopped` without a problem confirms that the save was verified and selected.

While `state` is `generating`, AtlasGen may include `generation.preview` with
`sequence`, sampled `width` and `height`, and original `worldWidth` and
`worldHeight`. To read that frame, send a credentialed form to
`POST /admin/host-preview` with the server `id`, the same host `revision`
and the advertised `sequence`. The admin-only response is a gzip-encoded
`application/octet-stream`. After browser decompression, read exactly
`width * height` little-endian uint16 tile codes in column order. Cell
`(x, y)` starts at byte `2 * (x * height + y)`. A 409 means the frame
or job changed. Refresh `host.read` before requesting another frame.

Progress updates keep the same `revision` throughout a generation job.
During startup, optional `stage` gives the current milestone. `stageDetail`
can name a task during `mods` or `content`, and `stagePercent` gives a
0–100 reading during `world` or `liquids` when tModLoader reports one.

The optional admin-only `health` object reports the systemd unit's
`cpuPercent` (100 per core), `memoryBytes`, `uptimeSeconds` and `restarts`
(automatic restarts). Alongside unit memory usage, `memoryTotalBytes` gives
the Linux host's usable physical RAM shared by all services. Missing metrics
are omitted. CPU needs two readings one to thirty seconds apart for the
same invocation. The host samples only when queried. No metrics enter
server rows or map feeds.

The Info tab requests `host.info` every five seconds while visible. This
read-only, admin-only action returns the current host state and available
`health` metrics, omits the Adventure name preview and adds an optional
`specs` array of `SpecGroup` objects. Each group and row includes a short
help description. Values include display units.

```ts
type SpecGroup = {
  title: string
  help: string
  rows: { label: string; value: string; help: string }[]
}
```

| Group | Available details |
|---|---|
| System | Distribution, kernel, architecture, uptime, load, motherboard, firmware, virtualization and graphics |
| Processor | CPU model, topology, NUMA nodes, clocks, caches and feature flags |
| Memory | Usable and available RAM, page cache, swap, huge pages and memory modules with ECC mode |
| Storage | Filesystem roles, formats, capacity, free space and disk models, types and sizes |
| Network | Adapter models, link state, speed, duplex and MTU |
| Limits | Game service memory, tasks and file descriptors, plus kernel memory and connection settings |

Linux permissions and hardware support determine which rows appear.
Specifications exclude device serials, network addresses, paths, process
details and environment variables.

Only `host.info` collects these specifications. The controller shares a
30-second sample per configured game server and refreshes it on demand.
Unit health is sampled separately on each read. HTTP responses use
`Cache-Control: private, no-store`.

The controller rejects stale revisions with 409. An unconfigured or
unreachable socket returns 503. Recheck state before retrying a write.
See the [Linux setup and recovery guide](deploy/README.md).

### Deployment Manager

`GET /admin/deployments?mode=adventure` also accepts `arenas` or `duels`.
Same web session and admin check as the Host tab. The response includes
`mode`, `revision`, `canDeploy`, `active`, optional `staged`, `servers` and
`history`. The current assignment is `releaseNumber`. The `releases` array
lists up to 20 assignments per mode, newest first. Each contains `number`,
`at`, `actor`, `files`, `pack` and an optional `restoredFrom` number.
An older imported entry may have no known actor or time.
Each pack lists its content ID, enabled mods with versions and
tModLoader hashes, and config filenames. Each server has an optional last
`installed` release and a fresh `running` mod list when the game reports one.
Compare the first 12 hex digits with the probe.

`POST /admin/deployments` additionally requires membership in the operator's
`secret/deploy_steam_ids.txt`. Send multipart fields `mode`, `revision` and
`action`. For `stage`, repeat `files` with flat .tmod or mod config JSON names.
For `toggle`, send `mod` and `enabled` (`true` or `false`). Packs report
enabled `mods`, optional `disabled`, `configs` and optional `configHashes` by
filename. New manifests can include `requiredBy` on individual mods.
For `config`, send `name` with the exact config filename. This operator-only
read returns the current deployment plus `config: {name, raw}`. Preserve the
JSON text and upload edits as a file with `stage` and the reviewed revision.
`apply` makes the draft the package for every server of the mode.
Its history entry lists changed config filenames and mod versions,
including additions and updates to disabled mods marked `(disabled)`.
`discard` clears the draft. For `restore`, send the positive decimal `number`
of an earlier retained release. Apply or discard any draft first. Restoring
verifies the package and assigns it a new number without changing worlds
or characters. The response has the GET shape. Stale revisions
return 409. Never automatically retry a write. No action restarts a game.
See the [deployment guide](deploy/deployments.md) for privileges and limits.

### GitHub mod builds

Use the build workflow only when the deployment response includes
`buildOnly: true`. Older APIs could deploy a build automatically.
These endpoints require both allowlists. `GET /admin/mod-builds/branches?mod=PvPAdventure`
returns `{mod, branch, branches, live}` with the preferred branch or an empty string
when the preferred branch no longer exists. Require an explicit selection then.
Pass the mod's current `hash` to get the commit it was built from in `live`. It is
empty for uploads. `GET /admin/mod-builds/commits?mod=PvPAdventure&branch=main` lists
the latest 100 commits as `{sha, message, author, avatar, date, tags}`.

Send POST bodies as `application/x-www-form-urlencoded` (up to 4096 bytes).

- `POST /admin/mod-builds` takes `intent=build`, `mode`, `revision`, `mod`,
  `commit` (the full SHA) and optional `branch`. HTTP 202 returns the job,
  possibly an existing one for matching sources. Builds leave the shared
  draft and active package unchanged. A missing builder returns 503.
  A full queue returns 429.
- `GET /admin/mod-builds?mode=adventure` returns the current operator’s
  array of jobs, newest first. Poll every few seconds. Jobs have `id`,
  `mode`, `mod`, `branch`, `commit` and `status` (`queued`, `building`,
  `ready` or `failed`). Optional fields include `runId`, `error`, `hash`,
  dependency `pins` and `expiresAt` in Unix milliseconds. Finished jobs
  expire after 24 hours. An API restart clears all jobs and artifacts.
- `POST /admin/mod-builds/stage` takes `mode`, the current `revision` and
  one `id` field per ready job. Choose at most one build per mod, up to
  128 MiB total. The server checks dependency pins and stages the set
  together. It returns the deployment view. Review the shared draft and
  submit `apply` to `/admin/deployments` separately.
- `POST /admin/mod-builds/discard` takes `mode` and one `id`. It returns
  `{"discarded":true}`. Building and staging jobs cannot be discarded.

On HTTP 409, refresh the deployment and job list. Resolve stale revisions,
incompatible dependencies or unavailable builds before trying again.

### Retrying match reports

Use the same `metrics.match_token` for each attempt at one game. The API
also recognizes `mapReplayToken` and matches older, tokenless reports by
their normalized result. Retries from the same official identity and mode
return 200 with the saved ID. A new match returns 201. Reusing a token for
a different result or changing a bound map GUID returns 409. A retry can
fill in missing diagnostics and supply the original map GUID while the
live recording is still available, even after an Adventure backup arrived
first. Existing private attachments and rewards stay unchanged.

Rotate an official key with `UPDATE official SET key = ? WHERE key = ?`.
The same row keeps its match receipts and log permissions. A new row is a
different host even when the display name matches. Upgrade before rotating
so Tavernkeep can associate earlier receipts with their active keys.
Matches saved before receipts were introduced cannot be deduplicated.

`POST /match/v2` returns the match ID before the Reese upload completes.
Read `replayUrl` from match history once storage confirms the upload.
Submitting the same result and file again can restore a missing replay
without repeating rewards. If local staging fails after the game is saved,
the API returns 503 with the saved `id` and retry instructions.

Keep `data/replays/` private and persistent alongside the database. Tavernkeep
stages Reese files and completed map recordings there, resumes pending uploads
on startup and retries failures every minute. Monitor free space during a
storage outage. Files stay on disk until the database records publication.
Back up and restore the database and queue together. Run one uploader per
data directory. Live map capture stays in memory through its five-second
finishing window.

### Browser map replays (admins only)

An official server running updated Pylon and PylonMatch with `-live` sends
the same `mapReplayToken` (32 lowercase hex digits) in `POST /match/v1`
and every `PUT /live/v1` during gameplay. Pylon normally samples every 500 ms
while active and every three seconds while idle.
The first update also carries `mapReplayStart: true`, retried until accepted.
These fields sit outside the public `state`. Only the same authenticated
host and game token can close a recording. Tavernkeep allows five seconds
for an in-flight update after the match commits. It keeps the active capture
in memory and requires a start marker and matching gameplay timestamps.
A restart mid-match cannot publish just the surviving tail as a full replay.

Tavernkeep stores every part privately under `map-replays/v1/` in the
existing replay bucket. Keep the prefix private. After all parts are stored
and the 90-second spectator delay has passed, history includes
`hasMapReplay: true`. Only website admins can watch the recording.
`GET /admin/map-replays/:id` with credentials returns the first part as
gzip-encoded JSON. Add `?part=<zero-based index>` for another part.
A guest or Player receives 403. Responses are never cached. The former
public `/map-replay/v1` route is gone.
Malformed parameters return 400. Missing, unreleased and out-of-range
parts return 404. Storage errors return 503.

Each response contains `world`, `durationMs`, `parts`, and `frames`.
`durationMs` is the official gameplay interval from start to end, excluding
the countdown. Frame `at` and the ascending start times in `parts` are integer
milliseconds from that start, regardless of network arrival time. For a seek,
choose the last part starting at or before the requested time. Its first
frame starts at `parts[index]` with a `checkpoint` of base64-encoded gzip
terrain in the same column-major, little-endian 16-bit layout as the live
world. Apply each later frame's optional `tiles` pairs in order. Each frame
has players, markers and outlines. Repeated appearances use `lookRef`, a
one-based index into the first 4,096 distinct looks encountered in this part.
The first frame is stamped at zero. The last observed state is held until
the final frame at `durationMs`, without repeating its tile edits.
Chat, inventory, logs and admin commands are excluded.

Live and recorded players can include `motion` (`idle`, `run` or `jump`) and
`attacks` independently of `look`. Each sample carries up to 16 recent
weapon uses in start order. An entry contains `item` (1–65535), `style`
(`swing`, `thrust`, `shoot` or `hold`), `direction` (−1 or 1), `angle`
(radians from right, positive downward, −3.142 to 3.142), `offsetMs`
(−3000 to 0) and `durationMs` (1–3000). Add the offset to frame `at` to
find the start on the live or replay clock. A later observation can
shorten a swing or extend a channel. Overlapping snapshots of the same
use describe a single animation. The synthetic final frame adds no uses.
Older samples without these fields retain their standing pose.

Parts normally cover 15 minutes. A world replacement or size threshold
starts a new part early. Limits are 40 MiB JSON and 16 MiB gzip per part,
64 parts, 50,000 incoming frames, 24 hours and 160 MiB compressed capture.
Oversized, malformed or incomplete recordings (including gaps over 25 seconds)
are withheld without affecting the match report, native Reese downloads or
older match history.

### Live server logs (admins only)

On a dedicated server, Pylon uses `-official` and `-live` to send the file
selected by tModLoader's `Logging.LogPath`. It uploads startup lines once and
then sends new bytes about once per second, independently of map and chat.
Tavernkeep keeps each active log in memory. After 20 seconds without a valid
update the log expires. No additional service or database table is required.

The sender uses its official bearer key for
`PUT /live/v1/log?port=7791&run=<id>&offset=0&length=123`. The ID is a new
32-character lowercase hex GUID for each file or replay. The body contains
up to 256 KiB of raw bytes at that offset. Length is the current file size.
Send an empty update at EOF every five seconds when idle. A 204 acknowledges
the bytes, including an identical retry. A 409 asks for a fresh replay after
a gap or restart. For files over 64 MiB begin the replay 4 MiB from EOF and
add `&tail=1` to the first request. Ports come from the community server list.
The first official key to upload owns that port while its log is active.

Include website credentials on both GET requests below. Tavernkeep checks
the session and admin file each time. A denied request returns 403. A server
without an active, fully received log returns 404. The live log stays out of
public map and chat events, request traces and browser caches.

- `GET /admin/server-log?id=duels-1` returns the latest complete lines within
  256 KiB as `{ "text": "...", "cursor": "...", "reset": true }`. Pass
  `&cursor=...` on the next request. Append the new text unless `reset` is
  true, in which case replace the entire view. Use a separate cursor per server.
- `GET /admin/server-log/download?id=duels-1` downloads the current log up to
  64 MiB. A larger file returns 413 and can still be followed in the live view.

The viewer waits for each line to finish. The download preserves the exact
file bytes, including any unfinished last line. Neither endpoint redacts
credentials or player information. Treat downloaded logs as private.

### Archived match logs (admins only)

The official match owner sends the original attachment to
`PUT /match-logs/v2/:id`. Tavernkeep stores it privately and reports
`hasLog: true` in the match listing when available. It never gives
the browser an object storage link. A signed-in admin can download the
unmodified attachment with `GET /admin/match-logs/:id`. If a match has both
formats, the tModLoader file takes precedence over the legacy transcript.

Restrict anonymous bucket access to the public `replay/` prefix. All
objects under `match-logs/`, including old `match-logs/v2/` attachments,
must have private ACLs. Check that unauthenticated requests to previously
shared links are denied and that Tavernkeep can still read the objects.

### Match diagnostics (admins only)

`GET /admin/match-diagnostics/:id` with website credentials returns one
match's server performance, player ping, hardware and optional timeline.
A malformed ID returns 400. A match without diagnostics returns 404.
A guest or Player receives 403. Responses are never cached. The former
public query `GET /match/v1?diagnosticsFor=` returns 410.

## Community servers

`GET /servers/v1/addresses` returns the public IPs of the community game host,
for example `{"host":"tpvpa.terraria.sh","addresses":["192.0.2.2"]}`.
Pylon checks the connected socket against this HTTPS response and its built-in
port list before sending a Steam ticket. The API returns 503 if no public DNS
record matches a local interface.

`GET /servers/v1` returns the eight configured instances in `servers`.
`onlineServers` counts online and full servers. `countedServers` counts
fresh numeric replies. `onlinePlayers` is the sum of those replies only.
A zero sum with no counted servers means population is unknown. Show
partial coverage when a reachable server supplies no count.

`GET /servers/v1?id=duels-1` returns one expanded row from that same
snapshot. The fixed IDs are `adventure-1` through `adventure-4`,
`arenas-1`, `arenas-2`, `duels-1` and `duels-2`. Unknown IDs return
404. Empty or repeated IDs and other query parameters return 400.
An example response from a population-only server looks like this.

```json
{
  "id": "duels-1", "name": "Duels", "mode": "duels",
  "host": "tpvpa.terraria.sh", "port": 7791, "state": "online",
  "players": 5, "capacity": 16, "stale": false,
  "checkedAt": "2026-12-27T12:13:50Z",
  "lastSuccessAt": "2026-12-27T12:13:50Z",
  "responseMs": 4, "modeVerified": null, "match": null
}
```

- `host` and `port` are the public TCP endpoint. `responseMs` measures
  the API host's first game reply and can be null. `checkedAt` is the last
  check. `lastSuccessAt` is the last online sample or null.
- `worldName` is the loaded tModLoader world name when supplied by Pylon.
  The optional `PylonStatus\x05` frame follows any roster IDs and contains
  the UTF-8 byte length in one byte followed by the name.
  When available, `worldGeneratedAt` gives its generation time in Unix
  milliseconds. For a temporary arena this is when the server created
  the session copy. The optional `PylonStatus\x06` frame follows the name
  and contains one little-endian signed 64-bit timestamp.
- `online` can have a null count on a legacy server. A full admission
  rejection is `full` with unknown counts. Other states are `protected`,
  `rejected`, `refused`, `timeout`, `incompatible` and `unavailable`. Keep
  zero distinct from null. On probe failure, `stale` marks dated counts
  for display only. Do not advance clocks or include stale counts in totals.
- Detail reads can include `requiredMods` with name, version and a 12-digit
  hash prefix. `hashDiffers: true` means the same name and version had
  different full hashes on responding instances. This alone does not prove
  incompatibility. `modeVerified` records whether the expected mode appears
  in the manifest, or null without a manifest. A mismatch suppresses the
  roster and match data.
- `match` is nullable. When supplied it contains `stageId`, `isPlaying`,
  `isPaused`, `seconds`, `clock`, `arenaName`, `bossType`, `redBossDamage`
  and `blueBossDamage`. Hide negative seconds. Keep `snapshot` clocks
  and paused clocks fixed. For `countdown` and `elapsed`, subtract or add
  elapsed time since the match sample became visible, then correct on refresh.
- Only a detail read may include `match.players`, a filtered scoreboard.
  Occupancy is independent of its length. Players have `name`, `team`,
  `kills`, `deaths`, `assists` and optional verified decimal `steamId`
  and `avatarUrl`. Show statistics only during play and results. Read
  Adventure points and Duels team totals from the live map feed when
  available. The filtered roster cannot reproduce these totals.

The public list and detail keep the latest status, population, mods and world
name. Match details, rosters, scores and timers use a snapshot at least
90 seconds old. While the delay fills, `matchPending` is true and `match`
is null. Advance the clock from `matchCheckedAt` plus `matchDelay` seconds.
Website admins use the same GET requests under `/admin/servers/v1` with
credentials for the current match and advance clocks from `checkedAt`.

The handler uses loopback game ports from Pylon's built-in list. Keep
`communityServers` aligned with `Common/MainMenu/ServerList/CommunityServers.cs`
when ports change. Set `TAVERNKEEP_TML_NET_VERSION` on the API host if
the game packs move beyond `tModLoader v2026.10.3.1!2026.10.3`.
All readers share one background 15-second snapshot, with up to four
parallel checks and a four-second overall deadline. Failed instances
back off to 30 then 60 seconds. With the host socket configured, the API
checks the controller once a second for changed game console sockets.
A change triggers a fresh game probe for that slot, bypassing backoff.
This covers both CLI and website actions. After a restart, wait for
the new game's delayed sample before showing its scoreboard.
During host actions the optional `transition` field can be `starting`,
`stopping` or `restarting`. It expires after five seconds without a host
update. It never replaces the probed `state` or advances delayed match data.
HTTP responses use `no-store`. The visible Servers page polls the list every
two seconds, or every second during transitions. Detail and other views
normally refresh every 15 seconds. Hidden tabs pause polling.

### Population history

`GET /population/v1?id=duels-1&hours=24` returns `{id, hours, samples}`.
Choose 24 hours (default) or 168 hours. Each sample has `at` (UTC minute
start in Unix seconds) and `players` (a count, or null for a stale, offline
or unmeasured server). A measured zero means the server was empty.
The existing server monitor records one sample per minute in SQLite and
keeps seven days. There is no backfill during downtime. Skip both null
values and missing minutes when calculating averages.

### Player activity (admins only)

The public population response contains counts only. Website admins read
`GET /admin/population/v1/activity?id=duels-1&hours=24` with credentials.
The response contains `id`, `hours` and up to 100 `events`, newest first.
The same 24-hour and 168-hour options apply. Each event has an opaque `id`,
`at` in Unix milliseconds, `action` (`joined` or `left`), `name` and a decimal
`steamId` string. Activity is private and retained in SQLite for seven days.

Official game servers send individual events as JSON to
`PUT /population/v1/activity?port=7777` using the official key. Retry the
same event with the same 32-character lowercase hexadecimal ID. There is
no backfill from rosters, population changes or log files. A process kill
can leave a join without a matching leave.

### Steam profiles and character portraits

`GET /steam-profile/v1?id=76561198000000001` returns the public Steam
Community profile XML as plain text. Steam privacy settings determine which
fields are available. The request uses no session cookies or API key.

`GET /portraits/v1?ids=76561198000000001,76561198000000002` accepts up to
100 comma-separated individual SteamID64s. The response maps decimal ID
strings to the saved Pylon character's `gender`, `clothingStyle` (Terraria
skin variant), `hairStyle`, `hairColor`, `skinColor` and `eyeColor`.
Colors are XNA packed unsigned integers (`0xAABBGGRR`). Missing profiles
are omitted. The public response excludes gems, equipment and inventory.

## Live map and chat

Official servers launched with `-live` send what the in-game map shows.
Tavernkeep delays the public stream, chat, tile changes and world downloads
by 90 seconds from receipt. A new feed needs 90 seconds to fill after startup.
An idle Pylon server sends a state every three seconds. A feed with no state
for 10 seconds stops displaying until the next update.

Website admins can request `GET /admin/live/v1?id=adventure-1` and
`GET /admin/live/v1/world?id=adventure-1` with credentials to see the
current state. The stream rechecks authorization before sending updates.
An `event: denied` closes the stream when the session loses admin access.

- `PUT /live/v1/world?port=7777` requires an official key. Send the whole
  world as gzip, up to 8 MiB compressed and 64 MiB uncompressed. Send it
  first, and again after any failed request.
- `PUT /live/v1?port=7777` requires an official key. Send up to 1 MiB twice
  a second as `{ "state": {...}, "tiles": [index, number, index, number] }`.
  Each pair gives a zero-based tile index and its new unsigned 16-bit value.
  An incomplete pair or out-of-range index or value rejects the entire
  batch with 400. A missing world returns 409.
- `GET /live/v1?id=adventure-1` is a stream of server-sent events. A plain
  message is the newest state. `world` means that the world must be loaded,
  and `tiles` lists changed tiles as above.
- `GET /live/v1/world?id=adventure-1` returns the world or 404. It can be 5
  seconds old, so apply every `tiles` event since the `world` event to it.

```json
{
  "at": 1798390430000,
  "world": { "width": 4200, "height": 1200, "surface": 326 },
  "players": [{ "name": "Kite", "team": 3, "x": 498.2, "y": 294, "life": 80, "maxLife": 100, "dead": false }],
  "markers": [{ "kind": "bed", "type": 0, "team": 3, "name": "Kite", "x": 512, "y": 290 }],
  "outlines": [{ "x": 2075, "y": 260, "width": 50, "height": 50, "color": "ff5050" }],
  "chat": [{ "at": 1798390421000, "name": "Kite", "team": 3, "text": "nice shot" }]
}
```

Each player may have a server-verified `steamId` string for portraits and
camera tracking. Treat missing or null IDs as unknown. On older feeds,
only use a name if it identifies one player unambiguously.

During play, the optional `adventureHud` field carries a `teamPoints` array
of `{team, points, bosses}` entries for active teams. Points can be negative.
When available, `bossOrder` lists the configured boss NPC IDs in display
order for the current world. Each team's `bosses` lists its completed
encounters by those same IDs. A boss can count for more than one team.
`modBosses` maps runtime IDs to stable mod names such as
`PvPAdventure/AdventureSantaNPC`. Older feeds can omit boss data. Hide the
boss grid if the data is missing and keep displaying the points and timer.
`lockBoss` is 113 for Wall of Flesh, 262 for Plantera or 0 without a target.
Only display a boss lock during `lock_timer`. During overtime, display
`overtimeSeconds` as a negative clock. Team Duels supplies `duelsHud`
with `redKills` and `blueKills`. Both HUD objects can be null or absent.
They follow the same spectator delay as the rest of the map feed.

Positions are in tiles. Marker kinds are `spawn`, `bed`, `portal`, `death`,
`pylon`, `town` and `boss`. `type` is the pylon type or the index of the town
NPC's or boss's map icon. Team chat is never sent.

The world is one little-endian 16-bit number per tile, column by column: 0
open sky, 1 to 4 water, lava, honey and shimmer, 5 to 7 the dirt, rock and
underworld background, 16 plus a wall id, 4096 plus a tile id.

## Match and player totals

`GET /stats/v1/summary` returns the number of matches and distinct player IDs
for each recorded game mode. For example, a new installation returns

```json
{
  "modes": {
    "pvpa":   { "matches": 0, "players": 0 },
    "arenas": { "matches": 0, "players": 0 },
    "duels":  { "matches": 0, "players": 0 },
    "ctg":    { "matches": 0, "players": 0 }
  }
}
```

The totals correspond to the lengths of `/match/v1?gameMode=...` and
`/leaderboard/v1?gameMode=...`. An individual can appear in more than one
mode. Do not sum the player counts to get an overall player total. The
server shares a snapshot for up to 60 seconds and discards it immediately
after a successful match upload. The remaining lifetime determines the HTTP
cache duration. Treat a failed request as an unavailable count and reserve
zero for an empty mode.

## Leaderboard detail

`GET /leaderboard/v1` returns the full ranked list with item breakdowns.
All variants accept an optional `gameMode` and preserve ranks, team points,
damage and other aggregate player stats.

- `?gameMode=pvpa&compact=true` skips all item aggregation. Each player's
  `stats.itemStats` is an empty object.
- `?itemsFor=76561198100000000` includes the item breakdown only for the
  selected player. An unranked player gives empty item objects throughout.
  This filter never submits a player ID to Steam.

Send IDs as positive decimal uint64 strings. Malformed IDs and combining
`itemsFor` with `compact=true` return HTTP 400.

`GET /match/v1?id=76561198100000000` returns all of that player's matches,
including opponents. The optional `gameMode` filter applies here too.

## Steam avatars

Each player entry in `GET /leaderboard/v1` and each value of the `players`
map in `GET /match/v1` can include an `avatarUrl` string. Use the player's
regular placeholder when it is absent or the image fails to load.

Tavernkeep reuses the existing server Steam Web API key by default. To use
a separate key, set `TAVERNKEEP_STEAM_AVATAR_KEY` in the server environment.
An explicitly empty value disables avatar lookups. The existing game
authentication key file remains required. Keep keys out of browser builds.

One background worker warms up to 200 players from the last 100 matches,
then queues only missing or expired profiles from recorded matches and
verified identities in community server scoreboards. It shares up to
512 pending IDs and retains up to 4,096
profiles. If the queue is full, a later read can retry. It calls
[GetPlayerSummaries](https://partner.steamgames.com/doc/webapi/ISteamUser#GetPlayerSummaries)
with up to 100 IDs per batch. Only the medium avatar URL is retained.
Avatars are cached for 24 hours and missing results for 30 minutes.
If Steam fails, reads keep working with the last available URLs and the
worker waits five minutes before retrying. Immediately after a restart
the first request can arrive before warmup completes.

Existing databases gain two round indexes automatically at startup.
Deploy the API first to populate the new
fields before updating the website. Run `go test -race ./...` with a
CGO-enabled Go toolchain to exercise the SQLite fixtures and mocked Steam
transport without external credentials.

For repeatable public API benchmarks, use
`go test -run '^$' -bench BenchmarkPublicReads -benchmem -count 5`.
The fixture uses 355 synthetic matches across four modes and reports
response sizes before HTTP compression. No live server is required.
