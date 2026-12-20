# bookkeeper

bookkeeper seeds the Anna's Archive torrents that most need seeders. You give it a storage budget; it reads [ATor](https://project-elyx.github.io/ATor/)'s swarm feed, downloads and seeds the most endangered torrents that fit, and swaps them for needier ones as the swarms change.

Anna's Archive keeps having hosting trouble, and its torrents are what lets the collection survive it. Helping is hard when you don't know which of the ~25,000 torrents to pick. bookkeeper picks for you.

## Quick start

```sh
docker run -d --name bookkeeper --restart unless-stopped \
  --security-opt no-new-privileges \
  -e STORAGE_BUDGET=500GB \
  -p 6881:6881 -p 6881:6881/udp \
  -v bk-data:/data \
  ghcr.io/elboletaire/bookkeeper
```

`STORAGE_BUDGET` is the only required setting. Forward port 6881 (TCP and UDP) on your router so other peers can reach you.

To see what it would do without downloading anything, add `-e DRY_RUN=true` and read the `would add` and `would remove` lines in the logs.

## Configuration

All settings are environment variables. Sizes take a unit (`500GB`, `1.5TiB`, `200 MiB`); a bare number means GB. Durations use Go syntax (`30m`, `72h`).

| Variable | Default | Meaning |
|---|---|---|
| `STORAGE_BUDGET` | required | Total size of the torrents to hold. Minimum 100 MB. |
| `ENGINE` | `embedded` | `embedded` or `qbittorrent`. See [Engines](#engines). |
| `STRATEGY` | `mixed-rescue` | How torrents are ranked. See [Strategies](#strategies). |
| `INCLUDE_DEAD` | `false` | Also pick torrents with 0 seeders. |
| `INCLUDE_METADATA` | `true` | Also pick metadata torrents (database dumps), not only book data. |
| `SOURCES` | all | Comma-separated list of feed `source` values to pick from. |
| `MIN_SIZE` | no limit | Smallest torrent to pick. `0` means no limit. |
| `MAX_SIZE` | no limit | Largest torrent to pick. `0` means no limit. Must not be below `MIN_SIZE`. |
| `REFRESH_INTERVAL` | `2h` | How often to fetch the feed and rebalance. Minimum `5m`. |
| `DROP_SEEDERS` | `10` | Seeder count at which a torrent counts as recovered. Minimum 7. |
| `DROP_AFTER` | `72h` | How long a torrent must stay recovered before it is dropped. |
| `MIN_HOLD` | `168h` | Shortest time to keep a torrent before dropping it as recovered. |
| `STALL_AFTER` | `168h` | Drop an incomplete torrent after this long without download progress. At least `REFRESH_INTERVAL`. |
| `DRY_RUN` | `false` | Log what would be added and removed; add and remove nothing. The engine still starts, and the embedded one opens its port. |
| `DATA_DIR` | `/data` | Where torrents and state are stored. |
| `DATA_URL` | ATor's `swarm_triage.json` | Feed URL (`http` or `https`). |
| `LISTEN_PORT` | `6881` | BitTorrent port. Embedded engine only. |
| `QBIT_URL` | required for `qbittorrent` | qBittorrent WebUI address (`http` or `https`), as reachable from bookkeeper. |
| `QBIT_USER` | `admin` | WebUI user. |
| `QBIT_PASS` | empty | WebUI password. Leave empty if the WebUI needs no login. |
| `QBIT_SAVE_PATH` | qBittorrent's default | Download folder, as qBittorrent sees the path. |

An invalid value, including an unknown `ENGINE` or `STRATEGY` or a negative duration, stops the program at start with an error that names the variable (exit code 2).

## How it picks

The feed labels each torrent by seeder count: dead (0), critical (1-2), endangered (3-5) or healthy (6 or more).

bookkeeper only picks critical and endangered torrents. Healthy torrents are never added, whatever the strategy. Dead torrents are skipped by default, because with no seeders there is nothing to download from and they would hold part of your budget without ever completing. Set `INCLUDE_DEAD=true` if you still want to try them.

`SOURCES`, `INCLUDE_METADATA`, `MIN_SIZE` and `MAX_SIZE` narrow the candidates further. Torrents the feed marks obsolete are never picked.

Candidates are ranked by the strategy, then taken in order while they fit the remaining budget. One that does not fit is skipped and the walk continues with the next.

The ranking has a small random offset, so many instances with the same settings spread over different torrents instead of all picking the same ones.

### Strategies

The names match the modes of ATor's seed picker.

| `STRATEGY` | Order |
|---|---|
| `mixed-rescue` | Takes turns between critical, endangered and (if included) dead, most urgent first in each group. |
| `danger-first` | Dead (if included), then critical, then endangered; most urgent first. |
| `anna-formula` | Lowest `anna_score` in the feed first. |
| `smallest-first` | Smallest torrents first, to cover as many torrents as possible. |
| `biggest-impact` | Most dangerous level first, largest torrents first within it. |

"Most urgent" means fewest seeders and leechers, adjusted for whether the swarm is losing or gaining seeders.

## How it rebalances

Every `REFRESH_INTERVAL`, bookkeeper fetches the feed, drops what no longer needs it, deletes that data from disk, and fills the freed space with new picks.

A torrent is dropped when:

- **It recovered.** It has had at least `DROP_SEEDERS` seeders for `DROP_AFTER` without a break, you have held it for at least `MIN_HOLD`, and it is still in the feed. The seeder count includes your own instance.
- **It stalled.** It is incomplete and has made no download progress for `STALL_AFTER`. Complete torrents never stall.
- **It is obsolete.** The feed marks it as superseded. This applies at once.
- **You are over budget.** After you lower `STORAGE_BUDGET`, torrents are removed until the rest fits: incomplete ones first, least progress first, then complete ones with the most seeders. On a tie the largest goes first, so as few torrents as possible are removed.

A torrent dropped as recovered, stalled or obsolete is not added again for 14 days. Neither is one the engine refused to add.

If the feed cannot be fetched, the last good copy is used. When the feed's data is more than 24 hours old or carries no date, no torrent is dropped as recovered; picks and the other removals still run.

## Storage budget

- `GB`, `MB`, `TB` are powers of 1000; `GiB`, `MiB`, `TiB` are powers of 1024.
- Only whole torrents are taken, so usage normally stays somewhat under the budget.
- A torrent counts at its full size from the moment it is added, not by what has been downloaded.
- Feed sizes are rounded, so bookkeeper rounds them up. The real size replaces the estimate once the torrent's metadata is known.
- Lowering the budget deletes data on the next cycle.
- Free space on the filesystem is not checked. Make sure the disk can hold the budget.

## Engines

### embedded (default)

A BitTorrent client built into the binary ([anacrolix/torrent](https://github.com/anacrolix/torrent)). It needs nothing else: the quick start is the whole setup.

Forward `LISTEN_PORT` (TCP and UDP) to the container. Without it bookkeeper can still connect out to peers, but peers cannot connect to it, which helps the swarm much less.

### qbittorrent

bookkeeper tells your own qBittorrent what to add and remove through its WebUI API, and transfers nothing itself.

```sh
docker run -d --name bookkeeper --restart unless-stopped \
  --security-opt no-new-privileges \
  -e STORAGE_BUDGET=500GB \
  -e ENGINE=qbittorrent \
  -e QBIT_URL=http://192.168.1.10:8080 \
  -e QBIT_USER=admin -e QBIT_PASS=secret \
  -v bk-data:/data \
  ghcr.io/elboletaire/bookkeeper
```

- It only lists, counts and deletes torrents in the `bookkeeper` category, which it creates. Your other torrents, including those in subcategories such as `bookkeeper/x`, are never touched and do not count against the budget.
- `QBIT_URL` must be reachable from the container: the host's LAN address, or the service name when both containers share a Docker network.
- Dropping a torrent deletes its files through qBittorrent.
- Your qBittorrent settings still apply, including seeding time and ratio limits. A limit that stops or removes torrents works against bookkeeper; exempt the category or raise the limits.
- qBittorrent's queueing limits (maximum active downloads and torrents) apply too. A torrent left queued makes no progress, so it is dropped as stalled after `STALL_AFTER` and not added again for 14 days. Raise those limits or disable queueing.
- Port forwarding is qBittorrent's business here; bookkeeper publishes no ports.
- The volume holds only state and the feed cache.

This engine also works without Docker: [build the binary](#build-from-source) and run it with the same variables and a writable `DATA_DIR`.

## Compose files

| File | Setup |
|---|---|
| `docker-compose.yml` | Embedded engine, hardened (read-only root, no capabilities). |
| `docker-compose.qbittorrent.yml` | Drives a qBittorrent you already run. The file has no qBittorrent service: add yours, join its network, or use the commented host alternative. `QBIT_PASS` is read from your shell or an `.env` file. |
| `docker-compose.vpn.yml` | Embedded engine behind a [gluetun](https://github.com/qdm12/gluetun) VPN container. Needs a provider that forwards a port; `LISTEN_PORT` must equal that port. Fill in the placeholder provider settings first. |

```sh
docker compose up -d
docker compose -f docker-compose.qbittorrent.yml up -d
```

## Data and volumes

```
/data/torrents/<btih>/     one folder per torrent (embedded engine)
/data/bookkeeper/          state, feed cache, heartbeat
/data/bookkeeper/engine/   embedded engine's own state
```

Keep `/data` on a volume: without it, a new container downloads everything again.

A named volume works as is. The container runs as uid 65532 without root, so a bind-mounted folder must belong to that user:

```sh
sudo chown -R 65532:65532 /srv/bookkeeper
```

## Health and troubleshooting

The image has a health check: `bookkeeper healthcheck` succeeds when the engine has answered within the last 3 minutes. `docker ps` shows the result.

| Symptom | Likely cause |
|---|---|
| Exits at once with code 2 | Invalid setting; the error names the variable. |
| Exits at start with code 1, permission errors on `/data` | Bind mount not owned by uid 65532. |
| Exits at start with code 1, `start engine` in the log | The engine could not start. Embedded: `LISTEN_PORT` already in use. With `ENGINE=qbittorrent`: qBittorrent unreachable or wrong credentials. |
| Turns `unhealthy` | The engine stopped answering. With `ENGINE=qbittorrent`, check that qBittorrent is up. |
| Nothing is added | No candidate fits the remaining budget or filters. Try `DRY_RUN=true` with a larger budget or fewer filters. |
| Torrents download slowly or never finish | Few seeders is why they were picked. They are dropped after `STALL_AFTER` without progress. |

## Build from source

Requires Go 1.26.12 or later.

```sh
go build -o bookkeeper ./cmd/bookkeeper
STORAGE_BUDGET=50GB DATA_DIR=./data ./bookkeeper
```

Or build the image:

```sh
docker build -t bookkeeper .
```

## Credits

The triage data and the strategy names come from [ATor](https://project-elyx.github.io/ATor/), published on the `data` branch of [Project-ELYX/ATor](https://github.com/Project-ELYX/ATor).

bookkeeper is not affiliated with Anna's Archive or with ATor.

## Legal

bookkeeper downloads and shares torrents without asking you about each one. Sharing this content may be illegal where you live. You are responsible for what you share.

## License

[AGPL-3.0](LICENSE). If you run a modified version as a network service, you must offer its source to its users.
