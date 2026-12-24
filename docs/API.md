# API

seasonpackarr has a small HTTP API. autobrr calls the candidate, match, and
import endpoints (see the [autobrr setup](AUTOBRR.md)). The
[command-line tools](CLI.md) call the same endpoints. Search runs
[Prowlarr discovery](PROWLARR.md) on demand.

## Endpoints

| Method | Path | Authentication | Body | Purpose |
| --- | --- | --- | --- | --- |
| `POST` | `/api/candidate` | API token | `name`, `clientname` | Candidate check of a release name. Downloads no torrent and changes nothing. |
| `POST` | `/api/match` | API token | `name`, `torrent`, `clientname` | Match: reads the torrent and accepts or rejects the season pack. An accepted match produces an import plan. Changes nothing. |
| `POST` | `/api/import` | API token | `name`, `torrent`, `clientname` | Import: creates hardlinks and adds the season pack to the client. |
| `POST` | `/api/search` | API token | See [Search](#search) | Runs a targeted Prowlarr search. |
| `GET` | `/api/healthz/liveness` | None | None | Returns `200` with the text `OK` while the process runs. |
| `GET` | `/api/healthz/readiness` | None | None | Returns `200` with the text `OK`. It does not check the clients or Prowlarr. |

## Authentication

When `apiToken` is set in the config, every endpoint except the health
endpoints needs the token. Send it in one of these ways:

- the `X-API-Token` request header
- the `apikey` query parameter, for example `/api/import?apikey=<token>`

The header has priority when both are present. A missing or wrong token gets
`401` with `{"error":"unauthorized"}`. When `apiToken` is empty, the API does
not check tokens. Generate a token with `seasonpackarr gen-token`.

## Candidate, match, and import requests

The body is one JSON object:

```json
{
  "name": "Show.S01.1080p.WEB-DL.DDP5.1.H.264-RlsGrp",
  "torrent": "<torrent file bytes>",
  "clientname": "default"
}
```

- `name`: the release name from the announce. It is required.
- `torrent`: the bytes of the `.torrent` file, as a base64 string or as the
  byte list that autobrr writes for `{{ .TorrentDataRawBytes | js }}`
  (`"[100 56 ...]"`). Both are JSON strings, so JSON escapes such as `\n` and
  `\/` are allowed, and the base64 text can have line breaks. An empty string
  or `null` is a missing torrent (`467`). Any other value, for example a JSON
  array of numbers, gets `466`. Match and import require it. The candidate
  check ignores it.
- `clientname`: the name of a client under `clients` in the config. When it is
  empty, seasonpackarr uses the client named `default`.

Each endpoint rejects a key that is not one of these three with `470`, so a
misspelled key such as `client_name` cannot send the request to the client
`default`. The error names each unknown key and the accepted keys, for example
`unknown request key "client_name"; the accepted keys are name, torrent, and
clientname`. Letter case does not matter, so `clientName` is the same key as
`clientname`.

### What each endpoint does

- **Candidate check** (`/api/candidate`) compares the release name with the
  episode torrents in the client. It reads torrent summaries only. It never
  requests torrent bytes or per-torrent file details, so a rejection here saves
  the torrent download. After seasonpackarr finds and connects to the client
  (`472`, `471`), the candidate check gives the first answer that applies, in
  this order:
  1. `469` for an empty release name.
  2. `468` when seasonpackarr cannot read the inventory.
  3. `211` for a name that is not a season pack, also when the client holds no
     torrent of its season.
  4. The result of the compare with the inventory entries of the same season:
     `210`, `200`, or `250`.

  Match and import first need a `torrent` that decodes to bytes (`467`,
  `466`). Then the order above applies, with one addition on import: after the
  name check (`469`), import reads the info hash (`465`) before it reads the
  inventory. Match reads the torrent metadata only after the candidate check.
  So both routes give `211` for a name that is not a season pack.
- **Match** (`/api/match`) reads the torrent file list. It counts MKV and MP4
  files that parse as episodes and ignores samples and extra videos. It finds a
  reusable episode for each distinct episode target, applies
  [smart mode](CONFIGURATION.md#smart-mode), and keeps the accepted import plan
  in memory for a short time. It does not change files or the client.
- **Import** (`/api/import`) uses the import plan from the match, or builds it
  again when the plan is no longer in memory, for example after a restart. It
  resolves the destination folder, creates the hardlinks, and adds the season
  pack through the client's import policy. If a planned source file disappears,
  it refreshes the client inventory and the plan once and tries again. If the
  coverage of the created hardlinks falls below the smart mode threshold, it
  does not add the pack and returns status `230`. If import stops before calling
  the client, it removes the links created by that attempt and preserves
  pre-existing links. Once the client call begins, the pack files stay in place
  because the client may have accepted the torrent before returning an error.

A successful import means the client accepted the pack. The client checks the
data and starts the torrent after the response. seasonpackarr does not wait for
that check.

A normal candidate, match, import sequence reads the client inventory once. The
three requests share a short-lived copy of it.

### Imports to one client

Imports to the same client run one at a time. This includes imports from
autobrr, RSS monitoring, and search. Before an import uses a stored import
plan, it runs the candidate check again. So a request that matched before can
get `210` (release already in client) when another import added the pack first.
After each import attempt, seasonpackarr discards its stored inventory and
plans for that client, also when the attempt failed. A retry reads the client
state again before it imports.

## Responses

A successful request gets status `250` with the text `successful match`. Match
and import both use `250`.

A rejection or failure gets the status code from the table below, with a JSON
body:

```json
{"statusCode": 210, "error": "release already in client"}
```

A body that is not valid JSON gets `470`. The match and the import send an
`ERROR` notification for it with no release name. A body with an unknown key
also gets `470`, and its notification has the release name. The candidate
check sends none.

## Status codes

The notification level is the `notificationLevel` value that sends a
notification for the code. Codes without a level send no notification. A
successful match sends no notification. See
[Notifications and logs](#notifications-and-logs).

| Code | Meaning | Notification level |
| --- | --- | --- |
| `200` | No matching releases in the client | `INFO` |
| `210` | Release already in the client | `INFO` |
| `211` | Release is not a season pack | `INFO` |
| `230` | Coverage is below the smart mode threshold | `INFO` |
| `250` | Successful match or import | `MATCH` (import only) |
| `440` | Could not create hardlinks | `ERROR` |
| `445` | Could not match episodes to files in the pack | `ERROR` |
| `459` | Invalid import config, for example a qBittorrent category that does not exist | `ERROR` |
| `460` | Could not resume the torrent in the client | `ERROR` |
| `461` | Could not recheck the torrent in the client | `ERROR` |
| `462` | Could not find the added torrent in the client | `ERROR` |
| `463` | Could not add the torrent to the client | `ERROR` |
| `464` | Could not get episodes | `ERROR` |
| `465` | Could not parse the torrent info, or the torrent name or a file path leaves the pack folder | `ERROR` |
| `466` | Could not decode the torrent bytes | `ERROR` |
| `467` | Could not get the torrent bytes | `ERROR` |
| `468` | Could not get torrents from the client | `ERROR` |
| `469` | Could not get the announce name | `ERROR` |
| `470` | Could not decode the request | `ERROR` |
| `471` | Could not get the client | `ERROR` |
| `472` | Client not found in the config | `ERROR` |

The `error` text of `440` names the cause of the first failed link, for
example `permission denied`, or that the hardlink source and the import root
are on different filesystems. Each failed link has its own log line:
`hardlink source is missing` at `WARN` for a source that is no longer on disk,
and `error creating hardlink` at `ERROR` for each other cause. A missing source
makes the import refresh its plan once. When no link works, the import
removes each empty folder below the import root that it made, so no empty pack
folder stays in the download folder of the client.

The numbers `201` to `208` and `212` to `215` are retired. No endpoint returns
them, and they get no new meaning.

For diagnostics, read these log lines at `INFO`:

- `client release is not compatible`: the candidate check found a client
  release of the same season that is another release variant. Its `reason`
  field is `compatibility_mismatch`. The `field` value names the first
  property that differs (`resolution`, `source`, `release_group`, `cut`,
  `edition`, `repack_status`, `hdr`, `streaming_service`, or `subtitle`).
  `want` and `got` are the values of the requested pack and of the client
  release, and `client_release` is the name of the client release. `subtitle`
  is for a season pack in the client that holds only a part of the season,
  such as `Show.S01.Part.1...` or `Show.S01.Vol.1...`. It is a different pack
  from the full season and from the other parts, so it gives no `210`, and it
  is not reused.
- `torrent episode is not reusable`: the match did not reuse a torrent
  episode. Its `reason` field is `source_episode_not_found`,
  `compatibility_mismatch`, or `duplicate_torrent_target`. For
  `compatibility_mismatch`, `mismatches[].field` (`size`, `container`,
  `resolution`, or `release_group`) names each property that differs.

The match and the import count only client episode files that are on disk. An
episode file that the client lists is not reusable when it is not a regular
file with the size that the client declares. Each such file gives one
`client episode file is not reusable` log line at `INFO`:

| Field | Value |
| --- | --- |
| `source` | The path of the client episode file |
| `reason` | `missing`, `not_regular_file`, or `size_mismatch` |
| `want_size`, `got_size` | Only for `size_mismatch`: the size that the client declares and the size on disk, in bytes. A declared size of 0 is never reusable, so both can be 0 |
| `error` | Only for `missing`, when the file check failed for a cause other than a file that does not exist, for example a denied permission |

A running episode download is a normal cause of `size_mismatch`. `missing`
on each file usually shows that seasonpackarr and the client do not see the
same paths. The torrent episode of such a file then shows
`source_episode_not_found` in its own `torrent episode is not reusable` line.
When no client episode file is left, the match returns `445`. When the reason
of each file is `missing`, the error text is `could not match episodes to files
in pack: no client episode file is on disk with the declared size; check that
seasonpackarr sees the client files at the paths that the client reports`. A
file that the client preallocated to its full size passes this check before its download
completes.

## Notifications and logs

- The candidate check sends no notifications.
- An accepted pack sends one `MATCH` notification, from the import, with the
  action label `Import`. A successful match sends no notification, because
  nothing is imported yet. If autobrr accepts the match but does not call the
  import, seasonpackarr sends no success notification.
- Match sends a notification with the action label `Match` only for a
  rejection (`INFO`) or an error (`ERROR`). Import sends its rejections and
  errors with the label `Import`.
- A search run and an RSS poll send one notification after each import
  attempt, with the level of the import result. A result that is rejected or
  that fails before the import sends no notification, and a dry run sends
  none.
- The action label shows what sent the notification:

  | Action label | Sent for |
  | --- | --- |
  | `Match` | A rejection or an error of a match on `/api/match`. |
  | `Import` | An accepted pack, a rejection, or an error of an import on `/api/import`. |
  | `Search` | Each import attempt of a search run (`POST /api/search` or `seasonpackarr search`). |
  | `RSS` | Each import attempt of an RSS poll. |

  The `notification test` command sends its test notification with the label
  `Test`.
- The candidate check and match log expected rejections, such as a release
  that is already in the client, at `INFO`. Configuration, decoding, client,
  filesystem, and import failures are logged at `ERROR`. The import logs every
  failure at `ERROR`, also an expected rejection
  ([#194](https://github.com/nuxencs/seasonpackarr/issues/194)).
- When a match does not use a torrent episode, the log shows why: a missing
  source episode, a duplicate target, or the closest client file and each field
  that did not match.
- When a client episode file is not on disk as the client declares it, the log
  line `client episode file is not reusable` shows the path and the reason.
  The webhook endpoints and a search run log the same line.
- Logs never include configured credentials or request tokens.

## Search

`POST /api/search` runs a targeted Prowlarr search. It does not run RSS
monitoring. The body is one JSON object. Unknown fields are rejected.

```json
{"clientname": "default", "dryRun": true, "verify": false, "limit": 100}
```

- `clientname`: one client to scan. Omit it to scan all configured clients.
- `dryRun`: when `true`, report the outcomes without importing. Default `false`.
- `verify`: when `true`, also download the torrents and check exact reuse.
  Requires `dryRun: true`. Default `false`.
- `limit`: the maximum count of search groups that the run queries, a whole
  number. `0` means no cap. A negative number gives `400`. Default `100`. See
  [Search cap](PROWLARR.md#search-cap).

| Status | Meaning |
| --- | --- |
| `200` | The run finished. The report can still contain failures. |
| `400` | Invalid request, negative `limit`, unknown client, or incomplete search configuration. |
| `401` | Missing or wrong API token, when authentication is configured. |
| `409` | Another RSS or search run is active. |
| `500` | The database could not be read before the run. Check the service logs. |

The `200` report contains these fields:

- `dryRun` and `verify`: the request values.
- `limit`: the cap that the run used. `0` means no cap.
- `scannedTorrents`, `episodeTorrents`, and `coveredEpisodeTorrents`: counts of
  the torrents of the clients.
- `scannedFiles`, `episodeFiles`, and `coveredEpisodeFiles`: the same counts for
  the files of the source folders. They are `0` with no source folder.
- `groups`: the search groups from torrents and from files. See
  [Search output](PROWLARR.md#search-output).
- `groupsNotDue`: the search groups that the run skipped, because no query of
  the group to a usable indexer was due. An indexer that failed or went into a
  cooldown earlier in the run is not usable. See
  [Wait time](PROWLARR.md#wait-time). A run in which no search group is due
  sends no query to an indexer.
- `groupsDeferred`: the due search groups that `limit` left for a later run.
  The run queried `groups` minus `groupsNotDue` minus `groupsDeferred` search
  groups. A canceled run does not count the search groups after the cancel.
- `requests`: targeted feed requests. Indexer discovery and torrent downloads
  are not counted.
- `torrentDownloads`: completed torrent downloads. A failed download appears
  as a failed outcome. `torrentCacheHits`: torrent reads from the torrent cache
  that saved a download.
- `outcomes[]`: one entry per evaluated listing, with `clientname`, `title`, `indexerId`,
  `status`, `reason`, `reusableEpisodes`, and `totalEpisodes`. `status` is
  `candidate`, `would_import`, `imported`, `rejected`, or `failed`. The episode
  counts are `null` when the evaluation stops before seasonpackarr reads the
  torrent. A season pack with no reusable episode reports `0`.
- `failures[]`: discovery, client inventory, query, pagination, rate limit,
  database, and cancellation errors, with `clientname`, `query`, `indexerId`,
  and `reason` where they apply.

A `200` status alone does not prove that all work succeeded. Check `failures`.

## Changes from v0.16.0

- `/api/pack` and `/api/parse` are removed. They return `404`. There are no
  aliases or redirects.
- `/api/candidate` is new. It takes `name` and `clientname`, like the old
  `/api/pack`.
- `/api/match` replaces the check part of `/api/pack`. It requires `torrent`
  and never creates hardlinks. In v0.16.0, `/api/pack` could create hardlinks
  when `parseTorrentFile` was `false`.
- `/api/import` replaces `/api/parse`. It now also adds the season pack to the
  client, so autobrr needs no torrent client action.

The [v1 upgrade guide](UPGRADE-v1.md) shows how to update autobrr and scripts.
