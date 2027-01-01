# Public matches and leaderboards

Anonymous GET routes allow the GitHub Pages origin at
`https://emyhrberg.github.io`. Local Vite development proxies only public reads.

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

Existing databases gain two round indexes automatically at startup.
Run `go test -race ./...` with a CGO-enabled Go toolchain to exercise
the SQLite fixtures.

For repeatable public API benchmarks, use
`go test -run '^$' -bench BenchmarkPublicReads -benchmem -count 5`.
The fixture uses 355 synthetic matches across four modes and reports
response sizes before HTTP compression. No live server is required.
