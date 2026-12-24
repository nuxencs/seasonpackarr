# Testing

This guide is for contributors. It defines the test layers, the test conventions, and how to run the tests against real torrent clients, autobrr, and Prowlarr. For the checks to run before a pull request, see [DEVELOPMENT.md](DEVELOPMENT.md#checks).

## Layers

Three test layers use real processes. They are test terms, not product terms,
so the glossary does not define them.

- A *CLI test* builds the binary and runs it against the HTTP fixtures with a
  fake torrent client. It needs no external service.
- An *integration test* runs one client adapter against a real daemon.
- An *end-to-end test* runs real autobrr or Prowlarr, the seasonpackarr
  release image, a real client, and a real seeder over real network
  boundaries. It starts one import at the user's entry point, an announce into
  autobrr or a search request, and checks only what a user can see.

The *in-process `start` test* (`cmd/start_wiring_test.go`) sits below the CLI
test. It runs `start` in the test process through `execute`, the entry function
of the CLI, and checks the wiring order of `start`: load, logger, watch,
database, server. The CLI test keeps one smoke case of `start` for the exit
code of the real binary.

## Files

- `<file>_test.go` tests the code in `<file>.go`. A large set can split by
  aspect: `<file>_<aspect>_test.go` (`search_cooldown_test.go`,
  `client_rss_test.go`, `inventory_benchmark_test.go`).
- `<file>_windows_test.go` tests the Windows part in `<file>_windows.go`
  (`internal/http/server_windows_test.go`). CI has no Windows runner, so
  check that these files compile with
  `GOOS=windows go test -c -o /dev/null ./<package>`.
- `internal/prowlarr/client_transport_test.go` is in the external test package
  `prowlarr_test`. It proves that code outside the package can give the client
  an in-process transport through `prowlarr.New`. The other client tests stay
  in the package.
- The tests of the discovery source live in `internal/discovery/`
  (`source_test.go` for `Begin` and `End`, `run_test.go` for `Indexers` and
  the rules of a whole run, `search_test.go` for `Search`, `feed_test.go`
  for `Feed`, `plan_test.go` for `Plan` and the wait time, and
  `listing_test.go` for `Listing.Torrent`). They are in the
  external test package `discovery_test`, so they call only `Begin`, the
  methods of the run, and the methods of a listing. The fixture in
  `fixtures_test.go` gives the source a real SQLite file in a temporary
  directory. It also gives the source an in-process fake Prowlarr
  (`fakeProwlarr`) as its HTTP transport. The fake serves the indexer list, a
  feed page for each indexer from a list of titles, and the torrent bytes of
  each listing.
  The tests need no torrent client, no pack, and no config provider. A
  restart is: close the store, open it again, and make a new source
  (`restart`). A database failure test closes the store. No test calls
  another store method, reads a cooldown map, or sets a deadline or a search time. A test
  asserts only what a caller can see: the indexers, the listings, the torrent
  bytes and their errors, the failures, `Err`, `Stats`, the requests that the
  fake Prowlarr received, and the log lines. A test that
  waits for a deadline runs in a `testing/synctest` bubble and moves the
  virtual clock with `time.Sleep`. Examples are the end of a cooldown, the
  retention time of a retained listing, the request spacing, the query
  gap, and the wait time. Each test that sends two queries to one indexer runs in a bubble, or it
  waits 60 real seconds for the query gap.
- The discovery run tests in `internal/http/` (`search_test.go`,
  `search_cooldown_test.go`, `search_persistence_test.go`,
  `search_wait_test.go`, `search_limit_test.go`, `search_sourcefolder_test.go`,
  and `rss_test.go`)
  assert what the run adds to the source: the outcomes, the imports, the
  notifications, the log lines of the run, and the report. A search test
  enters through `POST /api/search`. An RSS test enters through the
  unexported poll, because RSS has no route. For each source rule that
  reaches the report, one HTTP test is the wiring guard (for example
  `TestSearch_HonorsRateLimitAcrossRuns` for a cooldown). The other facts of
  a source rule have their test in `internal/discovery/` only. A database
  failure test closes the store through the fixture that opened it
  (`processorHTTPFixture.store`). A test that cannot assert its fact without a
  read of the source shows a gap in the interface of the source. The search
  fixture serves its fake Prowlarr in process (`fakeProwlarrTransport`), so a
  test that sends two queries to one indexer runs in a `testing/synctest`
  bubble. Requests to other hosts go over the network.
- Tests that drive several files through one entry point live with the entry
  point. HTTP endpoint tests live in `internal/http/webhook_test.go`.
- The tests of the candidate check, the match, and the import live in
  `internal/seasonpack/` (`candidate_test.go`, `match_test.go`,
  `import_test.go`). They call the three operations of the season pack
  processor with a real torrent, a real temporary directory, and the fake
  torrent client, and assert only what a caller can see: the outcome, the calls
  that the fake client received, the files on disk, and the log lines. No test
  builds a plan by hand, reads the plan cache, or sets an expiry time. The plan
  expiry test and the endpoint import lock test use `testing/synctest`. The
  test of the pure private helper (`TestEpisodeFilesFromFiles_`) is in the same
  file. `TestCandidate_LogsEachIncompatibleProperty` covers the log line
  `client release is not compatible` for each property of the release variant.
- `internal/release/seasonpack_test.go` holds the table test of the compare
  (`TestSeasonPackCompare`): each relation, each property of the release
  variant, and each fuzzy matching setting. A new matching rule gets a case
  there. The tests call only exported functions of the package.
- The scan tests of the inventory module (`internal/inventory/sourcefolder_test.go`)
  enter through `Store.ReadAtStartup`, the entry of the startup task, with a real
  temporary folder. They assert only the log lines: the line of each scan, the
  warnings, and the file count of each client. No test reads a scan result.
- The scan schedule tests (`internal/inventory/sourcefolder_schedule_test.go`)
  run `Store.ReadAtStartup` and `Store.ScheduleSourceFolderScans` as the server
  does, in a `testing/synctest` bubble, so the timer uses the virtual clock. A
  reload stores the new snapshot and calls `Store.CleanUp`, as the reload
  parties of `start` do. A search scan calls `Store.ScanSourceFolders`, as a
  search run does. The tests assert the scan lines. A test that must see a kept or dropped
  result reads the current file count with `Store.sourceFolderFiles`, and the
  parse test counts the calls of the parse function of the store. The parse
  function also lets a test stall a walk.
- The source folder tests of the season pack processor
  (`candidate_sourcefolder_test.go`, `match_sourcefolder_test.go`,
  `import_sourcefolder_test.go` in `internal/seasonpack/`) scan a real
  temporary folder through `Store.ReadAtStartup`, then call the three
  operations. They assert the outcome, the files on disk and their inodes, the
  calls of the fake client, and the log lines. A test that removes a file after
  the scan proves that the candidate check reads no filesystem.
- A fuzz test is `Fuzz<Function>` in the test file of the function
  (`FuzzDecodeTorrentBytes` in `internal/torrents/decode_test.go`). Its seeds
  include each input that once failed. The default suite runs only the seeds.
- `fixtures_test.go` holds the fakes and fixtures that more than one test file
  of the package uses. A fake that one file uses stays in that file.
- `internal/torrentclient/torrentclienttest` holds the fake torrent client
  (`torrentclienttest.Client`) for tests that need a client and no real
  daemon. The HTTP tests and the season pack processor tests use it. A test sets its exported fields for the
  torrents, the file results, and the import root, and reads its call counts
  and the last import request. A variant that one package needs is a wrapper
  in the test files of that package (`fakeSearchClient`, `fakeClosingClient`).
  The inventory tests keep their own small fake.
- `<file>_integration_test.go` holds tests against real external services.
  Their shared fixtures live in `fixtures_integration_test.go`. Helpers that
  every test against a real daemon uses live in `internal/daemontest`.
- `internal/http/cli_test.go` holds the CLI tests. They build the binary
  with `buildCLI` and run it against the HTTP fixtures. They need no external
  service and run in the default suite.
- `cmd/start_wiring_test.go` holds the in-process `start` tests
  (`TestStartCommand_`). Each test gives `execute` a temporary config
  directory and the environment as a literal list. It reserves a free loopback
  port: it listens on port 0, reads the port, closes the listener, and writes
  that port into its config. Another process can take the port before `start`
  listens. The tests accept this short window, so the server gets no listener
  input for tests. The tests cover these cases:
  - An invalid config returns an error, and the port stays closed until
    `start` returns.
  - A valid config serves an authenticated endpoint.
  - Each host form serves: `127.0.0.1`, `0.0.0.0`, an empty host, and `::`
    and `::1` with and without brackets. A wildcard host also serves when another listener holds only the
    IPv6 port.
  - A port that another listener holds returns one error with the address
    (in brackets for an IPv6 host), the cause, and the fix, and start logs no
    listen failure. The OS writes the cause, and Windows can write it in
    another language, so the test gets it from a second listen on the held
    port.
  - A changed `apiToken` in the file is accepted after the reload.
  - A canceled context shuts down the service.
  - Without a config file and a config directory, the database goes below the
    `XDG_DATA_HOME` of the passed environment.
  - The startup read scans the source folders of the config and logs the
    file count of each folder and each client. A reload with a new folder
    starts a scan of it.
  - A relative `logPath` resolves beside `config.yaml`, not in the working
    directory.
  - A `--config` path that names a file, and a start without a config file,
    return an error that says how to use `--config`.

  The reload case also requires that the reload drops the client connection
  of the startup inventory read. Thus it fails when `start` does not watch the
  config file. It also fails when the clean-up party does not get the
  inventory of the server. These tests use real sockets and real file system
  events, so they poll with a short bound and do not use `testing/synctest`.
  They read the service log from the `logPath` file, not through
  `loggertest`.
- `test/e2e/` holds the end-to-end tests. `harness_test.go` serves the
  `.torrent` files and sets up autobrr. `prowlarr_test.go` sets up Prowlarr and
  serves the fake Torznab feed. `scenarios_test.go` holds the scenarios and the
  `client` interface. `<client>_test.go` implements that interface for one
  client and runs the scenarios. `search_test.go` holds the search tests.

## Names

- Tests are `Test<Subject>_<Behavior>`, or `Test<Subject>` when one test covers
  the whole contract. Behavior is a verb phrase (`ResumesPartialPack`), or a
  noun phrase for the area the test covers (`InvalidAddresses`).
- The subject is one of:
  - the function under test (`TestEpisodeFilesFromFiles_`), or a short type
    name plus the method (`TestQbitImport_` for `qbitClient.Import`). When a
    package has one main type, the method alone is enough
    (`TestCandidate_`, `TestMatch_`, and `TestImport_` for the three operations
    of `seasonpack.Processor`).
  - a type, when the test covers behavior across several of its methods
    (`TestClient_`, `TestStore_`, `TestAPIClient_`)
  - `<Name>Command` for a CLI command (`TestOperationCommand_`)
  - `<Route>Endpoint` for one HTTP route (`TestImportEndpoint_`), or
    `Endpoints` for a test across routes
  - a named feature (`TestSearch_`, `TestRSS_`, `TestInventory_`, `TestCLI_`)
- Subtests use short, lowercase phrases. Names and acronyms keep their case
  (`deluge requires savePath`, `contains HDR`). A named table is `tests`, and
  the loop variable is `tt`. A table written inline in the `range` needs no name.
  A map table names its key and value instead (`for name, mutate := range tests`).
- Test doubles are `fake<Thing>` (`fakeSearchClient`, `fakeQbitAPI`), and their
  methods use the receiver `f`. A test double in a test helper package has a
  short name without `fake`, because the package name gives its role
  (`torrentclienttest.Client`). Fixtures and recorded data keep descriptive
  names (`searchFixture`, `capturedRequest`).
- Common helper prefixes:
  - `new<Thing>`: builds a client, fixture, or fake
  - `write<Thing>`: creates files on disk
  - `require<Fact>` / `assert<Fact>`: checks a fact and stops the test (fails or
    skips it) / continues on failure
  - `wait<Condition>`: polls an external service until a condition is true

## Assertions

- Assertions use testify. Use `require` for setup and for checks that make the
  rest of the test meaningless. Use `assert` for independent facts about one
  final state or for table rows, so every failure shows.
- `require` and `t.Fatal` stop the test only from the test goroutine. Inside
  handlers served by `httptest.NewServer`, fixture callbacks that such a
  handler runs (`respond`, `beforeSearch`), and other goroutines, use `assert`.
  This also applies to the helpers they call (`postRaw`, not `postJSON`).
  A handler that the test calls directly through `ServeHTTP` and
  `httptest.NewRecorder` runs on the test goroutine and can use `require`.
- Benchmarks keep `if err != nil { b.Fatal(err) }` in measured loops.
- Log assertions use `internal/logger/loggertest`. `Events` decodes each line
  and keeps only the last value of a duplicate key, so a test for duplicate
  keys uses `AssertNoDuplicateKeys`, which reads the raw lines.
- Tests that depend on time, or that wait until goroutines block, use
  `testing/synctest`. Production code gets no clock parameter for them.
- A log test for a secret uses a unique sentinel value for each secret kind,
  makes the code fail on the path under test, and asserts with
  `AssertNoSecrets` that no event holds the sentinel in any field. It first
  requires the event of that failure, so the test cannot pass on a path that
  logs nothing. `start` returns a config load error before the service logger
  exists, so its in-process test asserts on the error output of `execute`
  instead.
- Config tests call `config.Load`, `config.New`, or `config.ReadConnectionSettings`
  with a `config.Input` that holds a temporary directory and the environment as a
  literal list. They change no process environment variable and build no
  `AppConfig` literal. No test calls the unexported `reload`. A test of one
  reload (`TestReload_`) uses `reloadWithFile`, which sends one "file changed"
  signal to the reload loop and returns the logged reason of a rejected reload.
- The debounce, stop, and party tests of the config reload (`TestReloadOnChange_`)
  send the "file changed" signal to the unexported reload loop in a
  `testing/synctest` bubble. They count the accepted reloads with a last party.
  The `TestWatch_` tests call `Watch` with `t.Context()`, so the test stops the
  watch. Most of them need real file system events.
- The `cmd` tests of the reload parties (`TestReloadParties_`,
  `TestCleanUpInventory_`) call the parties directly, without a watch.
- Every Go file groups imports as standard library, this module, then external
  modules.

## Torrent-client integration tests

Integration tests run against real daemons. They use the `integration` build
tag, so `go test ./...` does not run them. The harness in `test/harness/`
starts the daemons and runs them, locally and in the integration workflow.

- `internal/torrentclient/<client>_integration_test.go` holds one client's
  tests. `fixtures_integration_test.go` holds the integration fixtures: the
  client environment names, `requireDaemon`, `importRequest`, and the shared
  assertions.
- `internal/daemontest` holds the helpers that every test against a real
  daemon uses: the settings gate `RequireSettings`, the bounded waits
  `WaitFor` and `WaitSeededDownload`, the pack and torrent builders, the
  seeder, and the peer address lookup `PeerAddress`. It has no build tag, so
  `go vet ./...` checks it without Docker.
- Names are `Test<Client>Daemon_<Behavior>` (`TestQbitDaemon_ResumesPartialPack`).
  `Daemon` separates them from the unit tests of the same adapter.
- Each test calls `requireDaemon` first. It skips the test when the client's
  gate variable or `SEASONPACKARR_TEST_IMPORT_DIR` is not set. When
  `SEASONPACKARR_TEST_REQUIRE_DAEMONS=1` (strict mode), it fails the test
  instead and names the missing settings. Skips for features that a daemon
  version does not support stay skips in strict mode.
- `daemontest.PackName` names each pack after the test, so tests do not share pack
  folders. Deluge tests add the client type, because Deluge 1 and Deluge 2 runs
  can share one import root.
- Each client's `import<Client>Pack` helper registers the torrent removal with
  `t.Cleanup` before the import. The cleanup asserts with `daemontest.AssertRemoved` that
  the daemon no longer holds the torrent, so a run cannot leave a torrent
  behind for the next one. Pack data stays on disk for inspection.
- Cleanup calls that take a context use `daemontest.CleanupContext`, because
  `t.Context` is canceled before cleanup functions run.
- `Test<Client>Daemon_DownloadsMissingEpisodes` checks the core promise with a
  real download, for a missing first and a missing last episode.
  `daemontest.NewSeeder` controls the seeder daemon with go-qbittorrent
  directly, not through an adapter. `Seeder.Seed` writes the full pack into the
  seed folder and seeds it. `daemontest.WriteLinkedPack` writes the reusable
  episodes below the import root. Then it parses the torrent of the pack with
  `torrents.ParseInfo` and makes the hardlinks through the placement module
  (`internal/placement`), so these tests run the production link code. The
  destination has that import root and a pack folder below it, and the helper
  links each reusable episode except the missing one to its hardlink target.
  It fails the test when a link outcome is not `Linked`.
  After the import, `daemontest.PeerAddress` resolves the client's host name
  and listen port to the `<ip>:<port>` address, and
  `daemontest.WaitSeededDownload` connects the seeder to it with `addPeers`.
  `assertDownloadedPack` checks the file content, that reused episodes keep
  the inode of their source files, and that only the missing episode
  downloaded.

The import root must have the same path for the test process and the daemon.
It must be an absolute path, because the placement module refuses a relative
import root.

| Client | Gate variable | Other variables |
| --- | --- | --- |
| all | `SEASONPACKARR_TEST_IMPORT_DIR` | `SEASONPACKARR_TEST_REQUIRE_DAEMONS` (`1` turns on strict mode) |
| qBittorrent | `SEASONPACKARR_TEST_QBIT_HOST` | `_QBIT_USER`, `_QBIT_PASS` |
| Transmission | `SEASONPACKARR_TEST_TRANSMISSION_HOST` | `_TRANSMISSION_USER`, `_TRANSMISSION_PASS` |
| Deluge | `SEASONPACKARR_TEST_DELUGE_TYPE` (`deluge-v1` or `deluge-v2`) | `_DELUGE_HOST` (`127.0.0.1`), `_DELUGE_PORT` (`58846`), `_DELUGE_USER` (`seasonpackarr`), `_DELUGE_PASS` (`integration`) |
| Seeder (download tests) | `SEASONPACKARR_TEST_SEEDER_HOST` and `SEASONPACKARR_TEST_SEED_DIR` | `_SEEDER_USER`, `_SEEDER_PASS` |

The seed folder must be on the same volume as the import root. The seeder
must reach the client under test at the host name in the client's host
setting, so the download tests need the harness network.

## End-to-end tests

End-to-end tests use the `e2e` build tag, so `go test ./...` does not run
them. `test/harness/run.sh e2e` runs them. [ADR-0002](adr/0002-e2e-tests-drive-real-autobrr.md) explains why they
drive a real autobrr, and [ADR-0003](adr/0003-e2e-search-drives-real-prowlarr.md)
why the search test drives a real Prowlarr.

- The only seam is the user's entry point. A test sends one announce line
  through autobrr's announce-process endpoint, or one `POST /api/search`, the
  request that `seasonpackarr search` sends. It checks only the client API, the
  `/data` filesystem, the autobrr release status or log, and the search report.
  It calls no other seasonpackarr endpoint. It uses `internal/daemontest`, which
  hashes torrents with `internal/torrents` and imports `internal/placement` for
  its linked packs, only for setup and waits.
- Names are `Test<Client>E2E_<Behavior>` for the announce flow and
  `TestSearchE2E_<Behavior>` for search. `Test<Client>E2E_Scenarios` runs
  every scenario against one client as subtests, in a fixed order.
- The scenarios hold no client-specific code. A client implements the
  `client` interface: its config name, add a torrent with complete data, remove
  a torrent, read the state of a torrent (present, progress, downloaded bytes,
  downloading, seeding), and the address at which the seeder reaches it.
- The scenarios are:
  - `partial pack`: the client has two of three episodes. The pack reuses them
    as hardlinks, downloads only the missing episode from the seeder, and seeds.
  - `complete pack`: the client has every episode, and no seeder has the pack.
    The pack seeds with 0 downloaded bytes, and every episode is a hardlink.
  - `inventory scope`: only for a client that implements `inventoryScoper`,
    because its entry in the harness config has an inventory scope. Today that
    is qBittorrent, with `inventory.excludeTags`. The client has all three
    episodes, but the third has the excluded tag. The pack reuses the first two
    as hardlinks and downloads only the third from the seeder, as in the
    `partial pack`. Without the scope, the pack would be complete.
  - `source folder`: no torrent of the client has the episodes. The source
    folder of the harness config, `/data/media/tv`, has two of three episodes as
    files. It is on the `/data` volume of the import root. The pack hardlinks
    them, downloads only the missing episode from the seeder, and seeds, as in
    the `partial pack`.
  - `candidate rejection`: the client has one episode in another resolution.
    autobrr stores no release row for a rejected announce, so the test reads
    autobrr's log through `GET /api/logs/files/autobrr.log`
    (`AUTOBRR__LOG_PATH` in `compose.autobrr.yaml`). The log must show that the
    filter rejected the release, and that the `1. Candidate check` External
    entry got status `200` for the same trace ID. The client must not have the
    pack, and the files below `/data` must not change.
- `candidate rejection` runs last. seasonpackarr caches the client inventory for
  30 seconds and only an import refreshes it, so a scenario after a rejection
  would get an inventory without its own episodes. For the same reason, the
  scenarios cannot run in parallel or twice in one stack (`-count=2`). Each
  runner call starts a fresh stack.
- seasonpackarr reads a source folder only in a scan, and the test cannot see
  the scan. The harness config sets `sourceFolderScanInterval` to the minimum,
  `1m`. A scan starts at the latest one interval after the end of the last
  scan, and a scan of the test files takes milliseconds. Thus the scenario
  waits one interval and 5 seconds after it wrote the files. `runScenarios`
  writes them before the filter setup, so the wait overlaps the other
  scenarios.
- `requireHarness` gates every test with `daemontest.RequireSettings`, so
  strict mode fails a test with missing settings. Once for each test process,
  it starts the torrent server. `requireAutobrr` and `requireProwlarr` add the
  settings and the setup of their service.
- Once for each test process, `requireAutobrr` creates the first autobrr user,
  logs in, creates an API key, waits until autobrr loaded the custom
  definition, and creates the indexer and then its enabled IRC network. The
  network server does not exist. autobrr retries the connection with a backoff
  and keeps the network enabled and the announce queue intact, so the
  announce-process endpoint works without IRC.
- The driver serves the `.torrent` files and the fake Torznab feed over HTTP
  on the port of `SEASONPACKARR_TEST_E2E_TORRENT_URL`. autobrr keeps only the
  path of the announced URL and joins it to the indexer `base_url`, which the
  driver sets to that URL.
- The driver creates each client's filter with the real `seasonpackarr setup
  filter` command, so the tests prove the filter that users get. Once for each
  test process, `requireAutobrr` builds the binary in the test container. The
  driver runs the command without a config file, with `--webhook-url
  http://seasonpackarr:42069`, `--client`, `--api`, the autobrr URL, the API
  key, and `--json`, and reads the filter ID from the output. The new filter is
  disabled and has no indexers, so the driver then links the test indexer and
  enables the filter, as a user does, and reads the filter back to check both.
  The driver then runs the command again with `--filter-id`. It checks that the
  update removed the import action of the create, and that autobrr kept the
  indexer and the enabled state and stores one action and two External
  entries. After the create and after the update, the result must show that
  the verification passed, so autobrr reached seasonpackarr with the candidate
  check. The verification fills the inventory cache, so the driver waits until
  the cache expires before the scenarios add their episodes. The announce
  scenarios run against the updated filter.
  `TestSetupFilterCommand_MatchesAutobrrGuide` compares the filter definition
  in `internal/autobrr/filter.go` with AUTOBRR.md.
- `packName` makes a unique release name with a letters-only title, so reruns
  do not share releases and both release parsers see the plain title.
- The client already holds the present episodes as real single-episode
  torrents (`daemontest.WriteEpisode`), which it checked and seeds before the
  announce. In the `source folder`, the present episodes are only files that
  `daemontest.WriteEpisode` writes into the source folder. The seeder holds the
  full pack.
- autobrr only queues the announce. The test waits with bounded polling for
  the autobrr release to finish its actions, then for the client state. autobrr
  stores a release only when a filter approves it, and the Webhook action
  ignores the import response, so the client and the disk are the truth.
- Each test removes its torrents from the client and the seeder at cleanup.
- The qBittorrent test turns off the qBittorrent queue. The complete pack is
  the fourth seeding torrent, and the default queue keeps it in `queuedUP`.
- The Transmission test keeps the Transmission defaults. Its seed queue is off,
  and its download queue allows 5 torrents, so no scenario waits in a queue.
- The Deluge test keeps the Deluge queue defaults: 5 active seeding torrents
  and 3 active downloading torrents. At most 4 torrents seed at a time, so no
  scenario waits in a queue. The test enables the Label plugin, so the import
  applies the label of the committed config. The client type in that config
  must be the type of the newest Deluge entry, and the test checks it.

The search test:

- `TestSearchE2E_PartialPack` runs the `partial pack` against qBittorrent. In
  place of the announce, `addRelease` adds the pack to the fake Torznab feed,
  and the test sends `POST /api/search` with `clientname: qbit` and
  `dryRun: false`. The other clients of the harness config do not run in this
  entry. The report must have one `imported` outcome for the pack, one torrent
  download, and no failures. The download proves that seasonpackarr accepted
  the proxy link of Prowlarr. The client and disk checks are those of the
  announce flow.
- Once for each test process, `requireProwlarr` reads the indexer schema and
  creates a Generic Torznab indexer with the base URL
  `SEASONPACKARR_TEST_E2E_TORRENT_URL` and the default app profile. Before
  Prowlarr saves the indexer, it reads `t=caps` and sends an RSS query, a
  search without a title. The save fails when that query returns no release,
  so the fake feed returns one release that no test adds for it.
- A search with a title gets every release that a test added. Prowlarr filters
  them by the title and by the category `5000` that seasonpackarr sends. Each
  item has the fields that Prowlarr requires: a `pubDate`, an `enclosure` with
  the size as `length` and the torrent MIME type, and the category `5040`.
- seasonpackarr spaces its Prowlarr requests by 10 seconds, the minimum of
  `search.requestInterval`. One search sends three requests: indexer
  discovery, the search, and the torrent download. A second query to the
  indexer waits for the query gap of 60 real seconds, so each test sends one
  query to the indexer.
- RSS monitoring has no end-to-end test. Its minimum interval is 10 minutes,
  and it has no startup poll (ADR-0003).

| Setting | Value in the harness |
| --- | --- |
| `SEASONPACKARR_TEST_E2E_AUTOBRR_URL` | `http://autobrr:7474`, only in `e2e-<client>` |
| `SEASONPACKARR_TEST_E2E_PROWLARR_URL` | `http://prowlarr:9696/prowlarr`, only in `e2e-search` |
| `SEASONPACKARR_TEST_E2E_PROWLARR_API_KEY` | the `search.apiKey` of `test/harness/seasonpackarr/config.yaml` |
| `SEASONPACKARR_TEST_E2E_SEASONPACKARR_URL` | `http://seasonpackarr:42069` |
| `SEASONPACKARR_TEST_E2E_API_TOKEN` | the `apiToken` of `test/harness/seasonpackarr/config.yaml` |
| `SEASONPACKARR_TEST_E2E_TORRENT_URL` | `http://test:8000` |

The tests also read `SEASONPACKARR_TEST_IMPORT_DIR`, the seeder settings, and
the settings of the client under test from the integration table.

## Commands

```sh
go test ./...
go test -race ./...
go test -tags=integration -count=1 -v -run 'Daemon_' ./internal/torrentclient
go test -tags=integration -count=1 -v -run 'Qbit' ./internal/torrentclient
go test -tags=integration -count=1 -v -run 'Transmission' ./internal/torrentclient
go test -tags=integration -count=1 -v -run 'Deluge' ./internal/torrentclient
```

`-run 'Daemon_'` runs only the integration tests. The client-specific commands
run that adapter's unit tests and integration tests together. Every test of an
adapter has the client name in its name (`TestBuildDelugeSettings`,
`TestNewTransmissionClient_UsesBasicAuth`), so the patterns are not anchored. `-count=1`
prevents cached results from hiding changes in an external service.

## Harness

`test/harness/run.sh` runs the integration and end-to-end tests against
pinned daemon versions in Docker Compose. It needs only Docker. Local runs and
the integration workflow use the same command ([ADR-0001](adr/0001-integration-tests-run-in-compose.md)).

```sh
test/harness/run.sh                # default integration entries, the CI set
test/harness/run.sh all            # default entries and the middle versions
test/harness/run.sh e2e            # every end-to-end entry
test/harness/run.sh qbit-4.3.9     # one or more named entries, also e2e-<client> and e2e-search
test/harness/run.sh list [all]     # integration entries as a JSON array
test/harness/run.sh list e2e       # end-to-end entries as a JSON array
```

The no-argument run, `all`, and `list [all]` stay integration-only.

- An entry is `<client>-<version>`. The default entries are the oldest and
  newest supported version of each client. `all` adds the middle qBittorrent
  versions. Bump the newest pins by hand. An automatic bump tool would also
  move the oldest pins.
- For each entry, the runner pulls or builds the images, starts the daemon,
  waits for its health check, and runs that client's `Test<Client>Daemon_`
  tests with `-tags=integration -count=1` in strict mode. A failed image pull
  gets two more tries after 10 and 20 seconds, because registries limit bursts
  of pulls from shared CI addresses.
- `go test` passes when `-run` matches no test. Thus for each entry, also an
  end-to-end entry, the runner first lists the tests with `-list` and fails
  the entry when no test matches its pattern.
- The tests run in a Go container that uses the Go image of the release
  `Dockerfile`. It shares one named volume at `/data` with the daemons, and
  the import root is `/data/import`. The tests and the daemons run as uid
  1000, so a daemon can write into the packs that the tests create.
- Every entry starts with fresh containers and volumes, and the runner removes
  them after the entry, also when it fails. Only the Go cache volume
  `seasonpackarr-harness-go-cache` stays.
- A failed entry writes the daemon logs to `test/harness/artifacts/<entry>/`,
  which git ignores. For each container, it also writes the exit state
  (`<service>.state.json`) and a status line in `containers.txt`. The runner
  prints the status lines and the last 20 log lines of each container that
  exited with an error, so the job log shows why a container stopped. The
  integration workflow uploads the folder as `daemon-logs-<entry>`.
- The seasonpackarr container reserves its API port 42069 with
  `net.ipv4.ip_local_reserved_ports`. Docker's embedded DNS listens at a random
  port of the ephemeral range in each container, and 42069 is in that range.
- The compose project name comes from the checkout path, so two worktrees can
  run the harness at the same time.
- `compose.yaml` holds the Go test service and the seeder. Each client adds a
  `compose.<client>.yaml` overlay with its daemon and its test settings.
- An end-to-end entry is `e2e-<client>` or `e2e-search`. It uses the daemon
  image of the newest default integration entry of its client, so one bump
  updates both layers. `e2e-search` uses qBittorrent. Each end-to-end entry
  adds `compose.e2e.yaml` with seasonpackarr. `e2e-<client>` then adds
  `compose.autobrr.yaml` and runs `Test<Client>E2E_`. `e2e-search` adds
  `compose.prowlarr.yaml` and runs `TestSearchE2E_`. An entry starts only the
  services that its tests use. The tests run with `-tags=e2e` in strict mode.
  The test container runs with `--use-aliases`, so autobrr and Prowlarr reach
  its torrent server at `test`.
- autobrr is pinned by tag and digest in `compose.autobrr.yaml` and bumped by
  hand. It starts with an empty `/config` tmpfs and loads
  `autobrr/definitions/`. It calls the external webhooks with a fixed 120
  second timeout. A match on a cold inventory in the harness takes milliseconds.
- Prowlarr is the hotio image, pinned by tag and digest in
  `compose.prowlarr.yaml` and bumped by hand. It starts with an empty
  `/config` tmpfs. Environment variables set its API key, the URL base
  `/prowlarr`, the auth method `External`, and debug output on the console,
  so no first-run setup is necessary. `External` turns off the web UI login,
  and the API still needs the API key. `docker cp` cannot read log
  files on a tmpfs, so a failed entry saves only the container output.
- seasonpackarr runs from an image that the runner builds once for each call
  from `ci.Dockerfile`, the file of the published release image. It runs as
  uid 1000 with `seasonpackarr/config.yaml` mounted read-only into its
  `/config` volume: an API token, one entry for each client, smart mode with
  a threshold below the partial-pack coverage, the import policy on
  `/data/import`, the Prowlarr connection with RSS monitoring off, and no
  notifications. Only a search contacts Prowlarr, so the `e2e-<client>`
  entries never contact it. A failed end-to-end entry also saves the logs of
  autobrr or Prowlarr and of seasonpackarr.
- The seeder is hotio qBittorrent 5.2.4 (`SEEDER_IMAGE` in `run.sh`) with the
  committed `qBittorrent.conf`. It runs in every entry, and the tests start
  only after its health check. Its seed folder is `/data/seed`. The `qbit`
  service extends the seeder service, so both qBittorrent daemons start the
  same way. Bump the seeder pin with the newest qBittorrent entry.
- Daemons use committed credentials, and DHT, PEX and LPD are off. qBittorrent
  uses hotio images and `qbittorrent/qBittorrent.conf` (`admin:integration`).
  hotio publishes 4.3.9 only under the moving `legacy` tag, so the runner
  pins it by digest. Transmission uses linuxserver images from `ghcr.io`, which set the RPC
  credentials (`admin:integration`) from the `USER` and `PASS` environment
  variables. The runner pins their build tags (`4.1.3-r0-ls363`), because the
  plain version tags move with each weekly rebuild. The daemon starts from
  `transmission/settings.json`, which also turns off port forwarding and the
  incomplete and watch folders of the image defaults. No maintained image has
  Deluge 1.3.15 or 2.0.3, so the runner builds `deluge/Dockerfile` from Debian
  packages: 1.3.15 from the buster archive, 2.0.3 from bookworm, and 2.2.0
  from trixie. The build args are the Debian release and the exact `deluged`
  package version. The base image follows the Debian release, and the build
  fails when the mirror no longer has the pinned package version. `deluge/entrypoint.sh` writes the
  auth entry (`seasonpackarr:integration:10`) and `core.conf`, then starts
  `deluged` on all interfaces.

`.github/workflows/integration.yml` runs the harness in CI. It has two job
groups, and neither is a required check. A manual run starts both groups and
has a `full` input for the integration group.

- The integration group runs on pull requests and pushes to `develop` that
  change the torrent client package, the harness, the internal packages that
  its tests import (including `internal/daemontest`), `go.mod`, `go.sum`,
  `Dockerfile`, or the workflow.
- The end-to-end group runs on pull requests and pushes to `develop` that
  change the production source (`main.go`, `cmd`, and `internal` without the
  test files, so also the files that Go embeds), the harness, `test/e2e`,
  `go.mod`, `go.sum`, `Dockerfile`, `ci.Dockerfile`, or the workflow.
- The workflow paths are the union of both lists. The setup job checks the
  paths of each group again with `dorny/paths-filter`, so a change to one
  list needs the same change in the workflow paths.
- The setup job reads the matrix of each group from `run.sh list` (or
  `run.sh list all` when `full` is set) and `run.sh list e2e`. Each entry is
  one parallel job that runs `run.sh <entry>`, so a new runner entry needs no
  workflow change.
- Jobs do not retry, and one failed entry does not cancel the others. A failed
  job uploads the logs that the runner saved as the `daemon-logs-<entry>`
  artifact. For an end-to-end entry, they include the logs of autobrr or
  Prowlarr and of seasonpackarr.
- The workflow sets `HARNESS_GHA_CACHE=1`, and the Deluge overlay then uses the
  GitHub Actions layer cache with one scope for each package version. Local
  runs leave it unset, because the default docker build driver cannot export a
  cache.
- Each harness job logs in to `ghcr.io` with `GITHUB_TOKEN` before it pulls.
  Anonymous GHCR pulls share a rate limit with every job on the same runner
  address. The daemon, seeder, autobrr, and Prowlarr images are on `ghcr.io`. Use
  `ghcr.io` and not `lscr.io` for linuxserver images, because a Docker login
  applies only to its own registry host. The Go test image and the Debian and
  Alpine base images come from Docker Hub, which this login does not cover.

## Coverage

Packages without tests: `internal/api`, `internal/buildinfo`,
`internal/daemontest`, `internal/logger`, `internal/logger/loggertest`,
`internal/torrentclient/torrentclienttest`.

High-value regression targets:

- fuzzy matching options
- smart mode threshold behavior
- torrent parsing path/name mismatches
- episode-to-pack file matching
- config migrations/default changes
