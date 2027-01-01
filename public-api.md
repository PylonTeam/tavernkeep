# Public matches and leaderboards

Anonymous GET routes allow the GitHub Pages origin at
`https://emyhrberg.github.io`. Local Vite development proxies only public reads.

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

## Character portraits

`GET /portraits/v1?ids=76561198000000001,76561198000000002` accepts up to
100 comma-separated individual SteamID64s. The response maps decimal ID
strings to the saved Pylon character's `gender`, `clothingStyle` (Terraria
skin variant), `hairStyle`, `hairColor`, `skinColor` and `eyeColor`.
Colors are XNA packed unsigned integers (`0xAABBGGRR`). Missing profiles
are omitted. The public response excludes gems, equipment and inventory.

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
then queues only missing or expired profiles from recorded matches.
It shares up to 512 pending IDs and retains up to 4,096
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
