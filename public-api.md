# Public matches and leaderboards

Anonymous GET routes allow the GitHub Pages origin at
`https://emyhrberg.github.io`. Local Vite development proxies only public reads.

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
