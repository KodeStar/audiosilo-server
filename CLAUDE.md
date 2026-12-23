# CLAUDE.md - AudioSilo Server

Guidance for working in this repository. Keep this file updated as the codebase
evolves.

## What this is

A self-hosted **audiobook server** in Go: a JSON API plus a **baked-in
admin/connect web UI**; the separate player frontend is served at `/web` from
`web_dir` (not vendored). It must be **safe to expose to the internet** for
inexperienced users: secure defaults, no default passwords, app-layer hardening,
configurable TLS.

Module path: `github.com/kodestar/audiosilo-server`.

## Build / test / run

```sh
go build ./...                 # build everything
go vet ./...                   # static checks
go test -race ./...            # unit + integration tests (SQLite + testdata fixtures)
golangci-lint run              # lint (v2 required since Go 1.25; config .golangci.yml)
go build -o bin/audiosilo ./cmd/audiosilo
./bin/audiosilo --data ./data  # first run prints admin creds + auth code ONCE

AUDIOSILO_WEB_DIR=… ./bin/audiosilo  # serve the web player at /web from that dir
CGO_ENABLED=1 go build -tags "sqlite_native sqlite_fts5 sqlite_preupdate_hook" -o bin/audiosilo ./cmd/audiosilo
                                     # native C SQLite compiled in (AUDIOSILO_SQLITE=modernc picks the pure-Go one; see SQLite in CONVENTIONS.md).
                                     # The Dockerfile builds this by default, static against glibc (SQLITE_ENGINE=modernc: pure Go)
scripts/build-web.sh                 # dev helper: build the frontend export locally (prints the env to set)

scripts/build-admin.sh               # the admin console's gate + build (Node 24): npm ci, check, build into internal/web/adminui/dist
```

Flags: `--data` (config/db/certs dir), `--ffprobe` (`""` disables ffprobe),
`--ffmpeg` (`""` disables on-the-fly transcoding), `--setup` (first-run **web
setup wizard** instead of the auto-admin banner - see below). Commands: `version`,
`reset-admin [username]` (a new admin password, printed once: lost first-run password; flags go
before the command, `audiosilo --data /data reset-admin`; see First-run setup in CONVENTIONS.md),
`checkdirs` (the image's bounded startup checks for writable data and backups and readable mounts, run as the server user),
`chowndata UID:GID` (the image's root ownership walk of the data folder, `fsaccess.ChownTree`: never through a link, never off its mount; exit 3 after 30 s without progress),
`healthcheck` (`launcher.Healthcheck`: GET `/healthz` on the bind address and TLS mode `config.yaml` +
env give, exit 0 on 200 or a 503 `"status":"starting"` (the launcher listens before the database
opens, `server.StartGate` answering until the start is done, under the API's CORS policy (`api.CORS`) and with
`starting_for_seconds`: past `stuckStartAfter`, 30 minutes, the start is stuck and the check fails), else 1; under autocert it names a host
only while its certificate is cached, valid and not yet due for renewal (`server.CachedCertName`), else a TLS hello naming no host,
never one that could start an order, plus the start marker `<data>/starting.json` (`launcher.markStart`: written before the
listener opens, over any a crashed start left, rewritten every 30 s, removed when the gate opens or the start fails) for the
same 30-minute bound; a browser (Accept preferring `text/html`) gets the 503 as a self-reloading page; the Dockerfile's `HEALTHCHECK` via `docker-entrypoint.sh healthcheck`, which
reads the start's recorded `--data`, server#217).

**Native distribution** (GoReleaser → GitHub Releases on `v*` tags, see
`.goreleaser.yml` + `.github/workflows/release.yml`, and the workspace
`DISTRIBUTION.md`): the Linux binaries build the native SQLite engine in, static
against glibc like the Docker image (see the Dockerfile's build stage), and
macOS/Windows stay CGO-free (the pure-Go engine). Two build-time knobs make it
self-contained for home users: `-tags embedplayer` bakes the web player into the
binary (`internal/web/player/`, gitignored, populated from
the pinned web image by `scripts/fetch-web-player.sh`) so `/web` works with no
`web_dir`. **ffmpeg/ffprobe are NOT bundled** (large, and usually already present):
`internal/launcher.resolveTools` prefers a local copy (explicit `--ffmpeg`/`--ffprobe`
path → next to the binary → `$PATH`) and, only if none is found, auto-downloads a
cached static build into `<data>/tools` (`internal/toolfetch`, HTTPS, redirects https only, self-checked
by running `-version`; degrades gracefully offline and retries next start). Native
GUI installers + a system-tray launcher are not planned (DISTRIBUTION.md: no desktop
installers).

**First-run setup wizard** (`--setup`):
instead of auto-creating the admin and printing credentials, the server mints a
one-time setup token and enables a guarded browser wizard at `/setup` (handlers in
`internal/api/handlers_setup.go`, page in `internal/web/assets/setup.{html,js}`).
The wizard creates the admin account only and hands over to the console's "Set up your
server" flow (`/admin`; see First-run setup in CONVENTIONS.md); the `library_name` +
`library_root` pair the archived manager sent was retired in v2.7.0 (400). The token rides in the URL
**fragment** (`/setup#token=…`, never logged), POST verifies it in constant time,
and the wizard **self-closes the moment an admin exists** (`GET /setup` then redirects to `/admin`, as
when never enabled: one answer, so the console's sign-in page probes it without a 404).
`API.EnableSetup(token)` turns it on; `internal/launcher` prints the URL.

**Before a change is done, run `go build ./... && go vet ./... && go test -race ./...
&& golangci-lint run`**, plus **`scripts/build-admin.sh`** (npm ci, then `npm run check` =
typecheck + eslint + prettier + vitest, then the build) when `admin-ui/` changed - CI ([`.github/workflows/ci.yml`](.github/workflows/ci.yml))
gates all of them on every PR/push in six parallel jobs (Go tests + coverage; the same suite with `-race` + lint on the native SQLite engine (`test-native`, the only race run: see ci.yml); lint with govet, plus `scripts/test-floor.sh` (every package under `internal/` and `pkg/` has a `*_test.go` or a `// no-tests: <why>` line); a non-gating `deadcode` report in the run's summary; admin console; `snapshot`: GoReleaser's linux_amd64 build booted by `scripts/smoke-boot.sh`, the release smoke test's boot check),
the Go job building the console first (`--vite-only`) so the embed tests in
`internal/web/adminui` run against a real build (locally they skip without one). A few scanner tests need `ffmpeg` (ffprobe);
without it they `t.Skip` (CI puts a pinned static FFmpeg build of the image's release on PATH in both Go test jobs: `.github/actions/setup-ffmpeg`). The `probe-drift` workflow compares the in-process probe
with the Docker image's ffprobe (see In-process probe in CONVENTIONS.md). The linter is adopted at a **green
baseline** - its suppressions in `.golangci.yml` are documented and intentional;
fix new findings rather than widening the excludes.

> Before adding code, read the workspace **[CODE-HEALTH.md](../CODE-HEALTH.md)** -
> Definition of Done + the recurring drift patterns (wire-contract, dead code,
> stale docs, untested packages) a full review found. Conventions only help if
> they're checked; that file is the checklist.

## Documentation

The product docs live in [`../audiosilo-docs`](../audiosilo-docs/) (Docusaurus:
User Guide + Developer Docs, generated screenshots). **Updating them is part of
Definition of Done**: a change here that touches behaviour, UI, config, or the
wire format updates the affected pages in the same logical change - for this
repo that's chiefly `docs-developers/server/**` (the **API reference**
`server/api/reference.md` on every wire change, `server/configuration.md` on
any config/flag change) plus the User Guide's getting-started/admin pages, and
regenerated screenshots (`audiosilo-docs/screenshots/run.sh`) when the baked-in
admin/connect UI changes. Mapping table:
`audiosilo-docs/docs-developers/contributing/documentation.md`. Docs gate:
`npm run build` in audiosilo-docs.

## Design priorities (in order)

1. Safe to expose to the internet.
2. Fast regardless of library size (FTS5 + keyset pagination).
3. No-wait first connection (the filesystem view needs no indexing).
4. Portable: the filesystem is the source of truth for content; the database is
   a **rebuildable** index/cache. Never put content only in the DB.

## Package layout

```
cmd/audiosilo/        entrypoint: flag wiring; delegates to internal/launcher.Run
internal/launcher/    shared run loop (config→store→services→bootstrap→serve) behind cmd/audiosilo; not an embedding API (the overrides the archived audiosilo-manager used were retired in v2.7.0)
pkg/match/            PUBLIC fuzzy book matcher (Best/CleanTitle/SeqFromTitle; PackOf: a title stating a pack of volumes, meta's packVolume; NewIndex: a candidate list prepared once for many Best calls, the listening import's per-author pools) - same-book identification across messy titles; shared with the Bridge (its Audible import and internal/metaops), usable for server-side enrichment/dedup; Recordings (one recording's copies told apart: the same ASIN, else the same ISBN when the later book has none; other_recordings and local_others); BestWith (Best under opt-in Options, with the winning score; NewIndexWith + Index.BestScore its prepared form); options.go: Options and ImportOptions (the Bridge's Audible rules: series "Book N" marker, exact title, wordless fallback, "(Unabridged)" drop), never used by the server's own callers; language.go: TitleLanguage (the language a title's function words clearly name, meta's otherLanguageListing); scan.go: hand-written scanners for its title regexps, checked against them in scan_test.go
internal/config/      YAML + env config, validation, secure defaults
internal/store/       SQLite open + embedded migrations (internal/store/migrations); engine*.go: the library (modernc, pure Go; native C with -tags sqlite_native); stmtcache.go: each connection keeps its statements prepared (see SQLite in CONVENTIONS.md)
internal/auth/        users, argon2id, opaque hashed tokens, auth codes; hash.go has the crypto
internal/relpath/     library-relative path rules shared by catalog and auth: Clean (canonical form) and Within (the segment-boundary rule of share scopes and cast tokens)
internal/epubpos/     KOReader sync's positions (pure, imports no internal package): XPointer <-> EPUB CFI by crengine's and foliate-js's rules, the spine-start and fraction fallbacks (never a bare percentage), PartialMD5 (KOReader's binary document id); caps give ErrTooLarge, anything that doesn't resolve ErrUnresolved
internal/catalog/     libraries, access grants, books, FTS search, listening state (the data layer)
internal/library/     filesystem view (fsview.go: SafeJoin, SafeJoinListed for the stream, /fs and a book read on demand (each name looked for in its folder's listing first, see Path spelling), and ContentPath/ContentJoin, the one hidden-segment rule) + background scanner (scanner.go: incl. IndexMoved and the .audiosilo/ walk; scanread.go: a scan reads several files at once, `scan.concurrency`, default one per CPU up to 8, and writes the index in discovery order (a request waiting on a finished read publishes that book first, `bookRead.publish`), a few books a transaction: `catalog.UpsertBooks`, which owns the bound (`UpsertBatch`, its hold), each book under its own savepoint); attachments.go (a book's Bridge attachments: signatures, RefreshAttachments); givenup.go (givenUp: a file beside a book's audio whose bounded look was given up on keeps the book as stored, its problem recorded); ebook.go (BookEbook, the Bridge's own .epub rule, for the estimate and, through the one rule function ebookCandidate fed by the walk, books.ebook_path, the reader's ebook; a readable one only: a zip whose directory lists META-INF/container.xml, as the Bridge reads it; OpenEbook, every open of one: a regular file inside the library, checked before it is opened and the same file once open; OpenBookEbookBounded, the reader's, a bounded call, opening a real ebook or the narration EPUB)
internal/metadata/    dhowden/tag + ffprobe extraction (fastprobe*.go: the in-process probe, ffprobe's answer read in Go by the configured ffprobe's release's rules, but a header-less VBR MP3's frames counted where ffprobe estimates, ffprobe for a file it is unsure of, see In-process probe; probeview.go: ProbeView, the comparison cmd/probediff and the fixture tests make; bounded.go: Bounded, every other look at a library file a share that stopped answering would hold (a stat, a listing, an open and its reads) under a scan read's bounds and per-mount cap, given up on as GaveUp (see In-process probe), TransientFault (the share-fault rule's transient list, see Share faults), and NamesListed; openbelow.go: Below, a request's open through an os.Root at the library's root (OpenRegularBelow, ReadDirBelow); belowcache.go: BelowFolder, the scan's (OpenBelow, StatBelow, LstatBelow), through the file's folder kept open a moment, one openat a file; toolinput.go: ToolInput (bounded, one entry point), ffprobe and ffmpeg handed the file opened so, never its path (see Path spelling, links out of the root), and InputFormats/InputFormatArgs, the one demuxer list every tool run on a library file or an episode takes; dirnames.go: DirNames, the folder listings the spelling checks read, kept 3 s (see Path spelling); tagreader.go: ReadTags, the tag reads outside Extract (media.EmbeddedCoverBelow; Extract reads through the probe's block cache): dhowden reads an ID3v2 tag through a buffer up to the tag's end, not a byte per read system call; a narrator tag beats composer in both passes; mp4narrator.go reads the iTunes \xa9nrt item, which neither reads, with a bounded box walk; a series tag ending in a marked position, "Discworld, book #40", is the series and that position: seriestag.go SplitSeriesTag; a `series-part` tag "1-3" is a range: seriesrange.go, ParseSeriesRange, the one grammar of a range position, and ParseSeriesPosition, a number or a range; incl. ReleaseDate: a date tag as YYYY[-MM[-DD]], stored as books.released, never as published); DeriveFromPath (structural path parsing, the scan's baseline: the folder holding the book is the series and the one above it the author, but a lone folder is the author; a leaf named `Author; Series; Book NN[; Title]` states the series and position, a range or none, `@rev` 3); layout.go: ReadPathLayout (author/series/book LAYOUT, the match's path facts) and FromPathLayout (a path-first library's values); absfile.go: ParseABSFile/ReadABSFile (an Audiobookshelf metadata.json, see Metadata overrides); attachments.go: AttachmentsDir `.audiosilo`, Read/ParseCharacters, Recaps, Description and Provenance (the Bridge's generated files, checked against audiosilo-meta's formats; see Bridge attachments); chapterlist.go: Read/ParseChapterList (the Bridge's `chapters.json`, chapters found in the narration; see Generated chapters); narration.go: ReadNarrationEbook (the Bridge's narration EPUB, `.audiosilo/readalong.epub`, a regular file up to MaxNarrationEbook, ReadableEpub's zip check) and OpenAttachmentFile (an attachment's one open, no link followed; see A book's ebook in CONVENTIONS.md); foldercode.go: FolderCodePosition (a position or range from the code leading a folder name, "DH06 - ...", "LAM05-06", its letters the series' initials; read only by the Bridge's books listing); discfolder.go: IsDiscFolder ("CD 2", "Disc 3": the scan's join rule, and the Audible backup destination check); titlepos.go: PositionInTitle (a series position read from a title that is the series' name then a number, "He Who Fights with Monsters 4: ..."; narrow: set off by a space or comma, 1-3 digits, then the end or a separator, never a range); seriestitle.go: TitleNotSeries (an album tag naming only the book's series gives way to the title tag or the path's title; LeafSeries reads an `Author; Series; Book NN; Title` leaf (a `Leaf`: series, title part, position or range) and PathLeafSeries also recognizes a disc below a leaf; MaybeSeriesTitle, the scan's re-read test for a snapshot before `@rev` 2; Metadata.PartsTitle: a book of several files takes the album over its first file's title tag, unless its folder or its last file's tag says the tag is the book's (PartNamed: when that file is worth reading), `@rev` 5; `@rev` 6 takes the folder over unconfirmed multi-file titles and reads a structured leaf's title, its own series position, and its author at the root; see Metadata overrides in CONVENTIONS.md)
internal/media/       Range streaming, download, embedded cover extraction, transcoding (the file opened through the library root and handed over as a descriptor: fd:, else as metadata.ToolInput hands it, /dev/fd/3 through a link on Unix, a re-checked, held path on Windows, for an ffmpeg older than 6.1, a cached copy's run too; pipe:0 for a podcast episode on an older ffmpeg; every input whose demuxer ffmpeg guesses an audio container only, metadata.InputFormatArgs); filecache.go: FileCache, a cache of copies ffmpeg makes from a cacheSpec (LRU by mtime, single-flight, .part + rename, disk guard, refusals remembered for an hour; Open/Status/Queue/WarmAll); remux.go: NewRemuxer, the MP3-in-MKA remux spec (<data>/cache/remux, 8 GiB, warmed by /item and /chapters, a cold stream transcoded after 2 s (a download, or with every transcode slot busy, after up to 45 s), own ETag; see Recognized audio); rendition.go: NewRenditionCache, the watch rendition spec (<data>/cache/renditions/watch, AAC-LC mono 48 kbps, 10 GiB; see Watch renditions); remoteart.go: ArtFetcher, the one remote art fetcher (community covers, podcast artwork, person portraits) over a caller's netguard transport: no user info, <= 3 redirects without a downgrade, a 200 only, a byte cap; NewHostArtFetcher holds one to https on one host, its redirects included (person portraits)
internal/names/       reading people in an Author/Narrator credit: Split (the deliberately shy co-credit rule), Reversed ("Surname, Given"), PersonKey (one key for two spellings of a name), MatchKey (the exact key a credited name is linked to a community person by, person portraits), SortKey (surname first; the catalog registers it as the SQL function name_sort for the admin list's surname sort)
internal/meta/        Phase 1.5 community metadata lookup: HTTP client + Service (asin/isbn, or the book's recorded match in book_matches via EnrichMatch when it names another work or those find nothing -> composed enrichment envelope; a LibriVox recording's `librivox` id and links) with a bounded TTL cache and its persistent SQLite level (store.go); the /meta bundle's previous works and spoiler gating (bundle.go); the admin console's match (match.go: metaserve works/match over tag + path facts, metadata.ReadPathLayout; works/search fallback for an older metaserve); a bulk run's spacing of its requests (pacer.go: `Pacer`, `WithPacer`, the remote leg's `pacedTransport`); a call's time budget (budget.go: `withBudget`, which a bulk run's Retry-After waits don't count against, and `WithSharedBudget` for a request that composes twice); community cover fetches (cover.go: public addresses only); person portraits and descriptions (people.go: `WorkPeople`, `Person`, `PortraitVersion`, and `FetchPortrait`, held to `assets.fanart.tv` alone, redirects included); owned books' work ids for the Series cards (workids.go); placing the caller's books on rails, the next rail entry, and where a rail puts a book its title numbers (local.go: `RailPlaces`); a title's "Book <n>" and what it names without its series (seriestitle.go: `BookPosition`, `ReadSeriesTitle`); which of a work's series a book is in (seriesrules.go: the series rules below); a work's positions on this book's chapters (positionscale.go: `OnRecording`); generated content laid beside the community work (generated.go: `Answer`, `Unmatched`, `MetaGenerated`, `MetaGeneratedDescription`); cache-only reads for the Bridge's estimate and book facts (cachedenrich.go: `cachedAnswerOf`, the newer of the cache and the upcoming job's resolution; `Coverages`, `CachedWork`, a `Coverage` per book whose `Description` is the community work's `community_description`); the console's Add from LibriVox reads (librivox.go: `LibrivoxSearch`, `LibrivoxWork`, `LibrivoxRecordingOf`)
internal/chapteralign/ fits a community recording's chapter list onto a book's own audio (pure, no I/O): anchors by title + time, places the rest in proportion, snaps each to its pause (an injected Prober); classifies fill/titles/refine/restructure/same or why not (length_mismatch, structure_mismatch, crosses_files). testdata/mythos is a real 34-vs-174-chapter golden case
internal/chaptercheck/ the community chapter check: a background pass (every 10 min, and on Catalog.OnBookChange) and on request (Start), meta.RecordingChapters (MatchChapters for a book with a recorded match, which names the recording as on /meta) -> chapteralign (ffmpeg silencedetect via media.DetectSilences) -> catalog.SaveCommunityChapters
internal/covercolors/ the background cover colour pass: Runner reads the colour of every book whose cover may have art and holds none for it (catalog.CoverColorsDue), one at a time, once the start or a burst of OnBookChange kicks has been quiet 30 s (<= 10 min), and hourly; the reading is api.colorCover (a cached thumbnail, else an UNCACHED 160 px one), handed in as its Colorer; art with no colour is recorded as such (cover_color = the version alone, and books.cover_color_art = the art read, 0094, which takes the book out of the due index; CoverSource.Colored stays "has a colour", so a thumbnail that decodes still records over it); art files that aren't there (an unmounted share) are covercolors.ErrArtMissing: left due, not a failure
internal/kosync/      KOReader sync (v2.8.0 B1): Service.Push and Pull, a document id's book (PickKosyncBook over BooksByEbookHash, the owner's scope), XPointer <-> CFI through internal/epubpos (Positions, OpenEbook), the echo of KOReader's own place (all a superseded copy is given); the routes are api/handlers_kosync.go, the credential auth/reader.go; see KOReader sync in CONVENTIONS.md
internal/metapeople/  person portraits' job (Runner: daily, and after book changes at most hourly): each work's people (meta.Service.WorkPeople), the books' credited names linked to the one person they match exactly (Link, names.MatchKey), each linked person's portraits and description (meta.Service.Person, weekly); see Person portraits in CONVENTIONS.md
internal/upcoming/    upcoming releases (Track U1): Classify (pure: preorder, released, missing), borrowed.go (pure: what books hold on the series their name is in other libraries), the daily job (Runner: Run/Kick/Wake, silent first-run baseline, book_released once per work via upcoming_announced) and List (GET /me/upcoming); announce.go: Announce, a run's book_released event; ics.go: ICS (Track U3, pure: the list as the calendar feed); see Upcoming releases in CONVENTIONS.md
internal/coverage/    the opt-in daily report of unknown Audible ASINs (LibraForge C3, metadata.report_unknown): Runner (Run/Wake/RunOnce: candidates from catalog.UnknownASINCandidates, meta.Service.KnownASIN lookups (only a 404 is unknown), the POST via meta.Service.ReportUnknownASINs, quiet week on not_offered); see Unknown ASIN report in CONVENTIONS.md
internal/pool/        Each: work over a list a few items at a time (the background jobs that wait on the community service share it); schedule.go: WhileOn (a run cancelled once its switch goes off) and Jittered, the daily jobs' (coverage, upcoming); WaitReady, a job's first run held while the metadata's local copy loads (chaptercheck, upcoming, metapeople); pass.go: PassRunner, a background pass on an interval and on a settled Kick (chaptercheck, covercolors, metapeople), Settle (upcoming's too) and FailureStreak
internal/automatch/   matches newly indexed books after scans settle, refreshing arrivals with their own ASIN or ISBN (never a file tag's) and accepted LibriVox recordings by recording id through the shared match runner (server#649)
internal/matchrun/    bulk community matching (Health > Not matched): a background run matches every unmatched book (or repicks community ASINs for the preferred marketplace, or refreshes the details of matched books by their ASIN/ISBN, else their recorded community work), records each book's best candidate for review, and applies the admin's picks under a scope, recording the match (`book_matches`) with the fields (plan.go is the one statement of what each scope writes; Classify's E6 rule applies a store listing with no ASIN/ISBN unasked on firmer ground)
internal/importer/    listening imports from Audiobookshelf (admin, v1): the read-only ABS client (abs.go: http/https only, same-host redirects, /status identifies ABS before the token is sent, size caps, timeouts; no private-address block - the routes are admin-only), the normalized payload, the path/ASIN/ISBN/title matcher (match.go), the pure planner (plan.go), ABS's ASIN/ISBN carried as match hints for every book it pairs, all-access (identifiers.go, `book_hints`) and the background fetch/review/apply (service.go); abstest/ is a fake ABS serving recorded 2.37.1 responses (tests only)
internal/toolfetch/   on-demand ffmpeg/ffprobe download+cache (<data>/tools) when none is local; Version reads a tool's -version
internal/metamirror/  metadata mirror mode: the runner keeping a local copy of the community metadata database in <data>/meta-mirror/ (audiosilo-meta's pkg/release download, pkg/query handler over it; see "Mirror mode" below)
internal/mirrortest/  mirror-mode test support (tests only): the data releases published on audiosilo-meta's releasetest GitHub fake (querytest's artifact, a schema_version rewrite, a realistic release list), a remote metadata service that counts and answers 500 (Remote)
internal/textclean/   free text the server keeps or shows but did not write (Bridge reports, Audible titles, podcast directory and OPML titles): Clean / Line, cleaned and bounded rather than refused (a path or id is checked, never cleaned); FirstNonEmpty
internal/ttlset/      Set: a bounded set of keys each remembered for a while, guarded by its owner's lock (FileCache's refused files, the community covers' failed URLs)
internal/testwait/    test support (tests only): Scaled, a test's wait for this build (four times as long under -race), Eventually (a condition polled up to a Scaled deadline), and Race; see "Every feature ships with a test" in CONVENTIONS.md
internal/diskspace/   a filesystem's size and free space per OS (statfs / GetDiskFreeSpaceEx): Health > System's roots and the mirror's disk guard
internal/logring/     the admin console's log viewer: an slog handler teeing records into a bounded in-memory ring (secrets redacted)
internal/updates/     the update check: GitHub Releases' latest release, once a day while on (config update_check)
internal/mounts/      the mount a path is on, from the mount table alone (Of; no filesystem call, so a hung share answers at once; PerMount keeps a value per mount, keyed by the filesystem's device so a remount starts fresh and bind mounts of one share count together): the per-mount bounds on the scan's abandoned reads, the folder picker's slots and the setup preview (server#360); ParseLine and Scan read mountinfo
internal/fsaccess/    a folder the server's user can't read or write, worded with the path, the user, the folder's owner and the fix (CheckWrite, CheckRead, Wrap; see Folder permissions)
internal/backup/      database backups: VACUUM INTO the backups folder on a schedule or on request, retention, restore applied at the next start
internal/jsonfile/    the small JSON files beside the database (backup's restore marker/result, the mirror's state.json): Write is owner-only, temp file synced then renamed (all or nothing); Read[T] is nil without a file
internal/bridge/      the Bridge's side on the server (BRIDGE-PLAN.md): its last heartbeat (status.go: validation, the 2-minute online window, features, the lenient `estimates`, Writable, CanContribute: the `setup` block's, else the estimates'; setup.go: the lenient, bounded onboarding checklist and the reply's `accepts`) and the job queue (jobs.go: kinds the server can check (`bridge.verify`, `sidecars.generate`, `sidecars.describe`, `chapters.detect`, Phase 2b's `sidecars.contribute` and `meta.correct`, contribute.go: their strict params, `ModuleFor`, and Phase 3c's `readalong.align`, Phase 4a's `audible.poll`, 4b's `audible.import` and 4c's `audible.sync` in audible.go, LibriVox L6's `librivox.fetch` in librivox.go), dedupe, priority claim with a lease (a queued job whose managed module is off held: `ModuleOn`), long-poll wake, lease expiry, held updates and parks, cooperative cancel, `OnTransition` / `Job.Notable`); estimate.go (EstimateSidecars: a job's cost from the heartbeat's figures); priority.go (the job priority bands every queue uses); pairing and the bridge token are auth's (auth/bridge.go)
internal/podcast/     podcast feed.json v1 reader and URL helpers (pure format in feed/), poll/fetch/retention scheduler, bounded on-demand media waits and scoped one-ahead prefetch; catalog/podcasts.go and podcast_{fetch,retention,move}.go hold the generation index, identity-bound status, follows, durable policies, aggregate checks and the state move of a show folder renamed by hand; library/podcast_media.go opens committed media
internal/podcast/     (2c-3) follow.go: Follower, follow by URL for the single follow and OPML rows; opmlimport.go (rows, the five-new-per-upload wave); export.go (BuildExport); discovery/ (iTunes + Podcast Index search, the artwork proxy, caches/quotas/cooldown, the build-tagged test origin); opml/ (the bounded strict OPML parser and the export writer)
internal/netguard/    the guarded dialer: PublicAddr, Control/Dialer/Transport check the address actually dialled (Transport: no proxy, MaxHeaderBytes of headers), Downgrade refuses an https-to-http redirect (meta covers and portraits, podcast discovery)
internal/quota/       the one token-bucket type: PerSecond (the API's request buckets) and PerMinute (podcast discovery and OPML, a bounded key map), plus Slots
internal/oidc/        Sign in with OpenID Connect (server#235), pure (no DB, no handlers): Provider (go-oidc + x/oauth2: lazy discovery with backoff, asymmetric algs only, PKCE S256, nonce/aud/azp/iat checks, userinfo for missing claims (its failure leaves the ID token's), a reachability probe at /start and the status, one 20 s CallBudget per use), the sealed flow cookie (Sealer, Replay), Claims and Decide (link, create, pending or refuse); oidctest/ is the fake IdP for tests. Storage: auth/identities.go (OIDCSignIn in one durable tx, pending sign-ins, identities); routes: api/handlers_oidc.go
internal/modules/     managed modules (Bridge Phase 2a): Module (id = capability + config key, RequiresBridge, Routes, Start), Registrar, Deps, Validate, BridgeState/Active (the capability rule), Runner (each module's Start while on); modules/builtin is the registry (contributions: no routes of its own, its actions are Bridge jobs gated by `bridge.ModuleFor`; podcasts; audible)
internal/audible/     the audible module's Start (Bridge Phase 4a): RunScheduler queues each due account's `audible.poll` while a Bridge offers it; see Audible accounts in CONVENTIONS.md; imports.go (Phase 4b): Queues, a title's Back up, Back up everything and AfterPoll's policy backups (`audible.import`); see Audible backups; Phase 4c: the scheduler queues each synced account's `audible.sync` every 15 min (`queueSyncs`); see Audible sync
internal/notify/      the event feed (the console's bell) and its deliveries to webhook / ntfy / Discord destinations (incl. the Bridge's `bridge_job_finished` / `bridge_job_failed`, the upcoming job's `book_released` and the podcast kinds `podcast_episodes_new` / `podcast_feed_failing` / `podcast_feed_recovered`, and single sign-on's `oidc_pending`), each delivery kept in the outbox (`notify_outbox`) so one owed at a stop goes out at the next start; Emit records on a bounded queue in the background, in order, drained by Close before the database closes
internal/api/         HTTP transport: routing (api.go), middleware, rate limiting, handlers_*.go
internal/server/      HTTP(S) server, TLS modes (off/selfsigned/autocert), home HTTP on the self-signed port, graceful shutdown
internal/web/         baked-in connect/setup pages (vanilla HTML/CSS/JS, no build step), mounts the
                      admin console at /admin and the web player at /web from web_dir (not vendored here)
internal/web/adminui/ embeds the admin console (admin-ui/ build output in dist/, gitignored)
internal/web/spa/     the one SPA file handler the console and the player share (caching, MIME, deep links)
admin-ui/             the admin console: React 19 + Vite + TS, shadcn/ui on Base UI, Tailwind v4 (own README + STYLEGUIDE.md)
testdata/library/     tiny generated M4B fixtures used by tests
Dockerfile            multi-stage build: builds admin-ui (node stage), bakes a pinned web build into /app/web
scripts/build-admin.sh  build the admin console locally (npm ci + check + build) before go build
scripts/build-web.sh  dev helper: build the frontend export locally for AUDIOSILO_WEB_DIR
```

Dependency direction: `api` → (`auth`, `catalog`, `library`, `media`, `config`);
`library` → (`catalog`, `metadata`, `config`); everything DB-backed → `store`; `catalog` and `auth`
share `relpath` (the segment-boundary path rule of share scopes and cast tokens), so `auth` never
imports `catalog`.
`api` is transport-only - keep business logic out of handlers.

## Identity = the filesystem path

Audiobook metadata is unreliable, so **the path is the identity**. Content is
addressed by `(library_id, rel_path)`; playback, progress, bookmarks, notes and
share membership all key on the path. `books.id` is an internal, rebuildable
index artifact - never put it in the API contract or in durable user state. A
cheap fingerprint (sha256 of size + first/last 64KB, stored in `books.content_hash`)
is used **only** to detect moves; it is not an identity.

## Data model (SQLite, see internal/store/migrations/)

`users`, `tokens` (sessions, API keys, pairing, single sign-on (`oidc`), cast, bridge and calendar feed tokens, hashed; pairing tokens minted from an
auth code carry `auth_code_id` - `0014` migration - so they live and die with
the code), `auth_codes`, `libraries` (no
`layout` column - shape is auto-detected), `books` (+ `content_hash` fingerprint,
+ `codec`), `book_files`, `chapters` (with `file_path`), `books_fts` (standalone
FTS5). Durable user state is **path-keyed** and decoupled from the index (no FK to
books): `progress`/`bookmarks`/`notes`/`listening_history` on `(user_id,
library_id, rel_path)`, plus `folder_overrides` (`library_id, path, mode`) which
pins a folder's book/collection classification, and `book_enrichment`
(`library_id, path, asin, isbn`) which attaches metadata to a book (set when the
Bridge's Audible backfill matches a book to an external source) - both durable,
path-keyed, no FK to the index. The admin console's metadata edits are likewise
durable and path-keyed (`0016`): `book_overrides` (`library_id, path, field, value, source, updated_by`),
`chapter_overrides` (keyed by the chapter's book-relative file + start in ms, not its
index, so a shifted chapter list can't move a rename; the API still sends indexes) and
`book_covers` (custom cover blobs; `0036` adds `source`, `edited` for an upload or `community` for a
match's, backfilled from the audit log and match runs). Phase 3 (`0017`) adds `scan_runs` (the job queue's scan
history, per library, bounded), `issue_ignores` (`library_id, path, kind`: an admin's "ignore this"
on a Health issue; path-keyed, moves with the book), `libraries.scan_schedule` / `ignore_patterns`
(per-library settings, off the player wire) and, on `books`, `scan_error` / `scan_error_file` /
`scan_error_detail` (the last indexing's read problem) and `suspect_parts`; `0022` adds `books.split_parent` (the
folder holding a disc of a book split across disc folders, else `''`); `0023` adds
`books.cover_art` (the cover art identity whose short hash is the wire `cover_version`) and
`books.cover_color` (read from a thumbnail, tagged with the version it was read for; both derived, see below) and `0024`
`meta_cache` (the community metadata cache's persistent level: derived, keyed by identifier,
not user state; see Phase 1.5 below). `0035` adds `community_chapters`, `chapter_choices` and `books.chapters_source` /
`chapters_fit` / `scanned_chapters` / `chapters_hash` (see Community chapters below). `0027` adds `ratings` (a listener's 1-5 stars + note per
book: durable, path-keyed, no FK to the index, purged with its user or library). Phase 4a (`0018`) adds
`listening_sessions` (server-derived listening sessions, path-keyed, no FK to the index, bounded
retention), `listening_daily` (their per-day roll-up), `tokens.client_app` / `client_version` /
`client_platform` / `last_ip` (the app and newest address behind each token) and
`progress.started_at` / `finished_at`. Phase 5b (`0019`) adds `audit_events` (the admin audit log), `notification_targets`
(where notifications go) and `server_events` (the console's bell); backups are files, not rows. Player
redesign Phase 1b `0028` adds `listening_goals` (`user_id` PK → users CASCADE, `books_per_year`
1-1000: a person's yearly goal; names no book, so nothing moves it) and `0029` the index
`listening_sessions(user_id, last_at)` (a person's own stats read their sessions by it). Phase 4
`0030` adds `bookmarks.label` (a machine key, `''` for none: `catalog.checkBookmark` checks only its
shape, `^[a-z][a-z0-9_]{0,31}$`, never the player's set of keys) and `0031` the indexes
`bookmarks(user_id, created_at)`, `notes(user_id, created_at)` and `listening_history(user_id,
ended_at)` behind the `annotations` capability's lists (`catalog/annotations.go`: `GET /me/bookmarks`,
`/me/notes`, `/me/history` newest first, keyset-paged on (timestamp, id) after the access filter, an
opaque `next_cursor`, each row's `book` attached per page; `PATCH /bookmarks/{id}`, `/notes/{id}` are
the owner's edits, one writer transaction, 404 for another user's id or a path outside current access;
an edit checks only the fields it sets). Their `created_at`, a note's `updated_at` and a listening span's
`started_at`/`ended_at` are fixed-width UTC milliseconds (`c.stamp`; a client's span times are
normalised, an unparsable one replaced by the server's; `0031` rewrites the rows stored before it),
since the lists order by them as text. The
per-book `GET /libraries/{id}/bookmarks|notes|history` answer `[]` when empty (`null` before). `0088` adds
`bookmarks.client_id` (NULL for none, unique per user where set: an idempotent bookmark `POST`, capability
`bookmark_client_id`; see Bookmark client ids in CONVENTIONS.md). `0034` adds listening imports
(`internal/importer`, `catalog/imports.go`): `imports` (one per source user and AudioSilo user; status,
cutoff, the gzipped fetched payload, the review's summary and unmatched list; never a credential),
`import_id` on `listening_sessions`, `listening_daily`, `bookmarks` and `listening_history` (0 = recorded
here), `bookmarks.import_note` (the note the import wrote: an undo keeps an edited one) and
`import_progress_prior` (the progress row before an import and the row it wrote, path-keyed, carried by
`carryListeningState`; an undo restores only rows still as the import left them). Sharing:
`shares` (named), `share_paths` (`library_id`, `path`; `""` = whole library),
`user_share_access`.

Player redesign Phase 1b: `up_next` (`0025`: a user's queue) and `collections` /
`collection_items` / `collection_shares` (`0026`: named lists, shared read-only with named
users). Items are path-keyed like favourites (no FK to `books`), ordered by `position`, and
share ONE implementation (`catalog/lists.go` `orderedList`: add-at/move as one range shift plus
the row, remove leaving a gap (positions need not be dense; a remove by a part path or another spelling
takes the book's entry off too), replace with the skip rule (each ref mapped to its book first) writing
only the rows that changed, books attached by `booksAt`); every read passes through the
READER's current access (a viewer never sees or counts an owner's item outside their own
shares; such "hidden" rows are kept). An add works in the list as the CALLER sees it (their
scopes; for a collection, the owner's): `position` is a 0-based index among the visible rows
(lands just before the visible row at it; absent or past the visible end = just after the last
visible row; hidden rows stay put), and the caps (`MaxQueue` 500, `MaxCollectionItems` 1000)
count visible rows: a new book the hidden rows alone would overflow evicts the oldest hidden
rows (`added_at`), 409 only when the visible rows are at the cap (a whole-list PUT replaces
everything, hidden rows included, except podcast entries an old player can't see, which it keeps
(see Podcasts in CONVENTIONS.md), and its length check is unchanged); a move or join carries them
(`carryListeningState`, the destination entry kept on a collision).
Player redesign Phase 8: `household_sharing` (`0042`: `user_id` PK -> users CASCADE,
`share_listening` 0/1; no row = off; names no book) and `cast_grants` (`0043`: a cast token is a
`tokens` row of kind `cast`, expires_at set; its grant is `token_id` PK -> tokens CASCADE,
`library_id` + `rel_path` of the book, `parent_token_id` -> tokens CASCADE (the sender's token that
minted it); path-keyed, no FK to the index, short-lived, not moved with a book).
See "Listening in the house" and "Cast tokens" below.
Player redesign Phase 8b-1 (`0044`): `users.managed_by` (-> users SET NULL), `member_kind`
(`kid`|`grownup`), `member_access` (`all`|`collections`), all three NULL or all set (kept by `auth`,
SQLite can't add that CHECK), `users.can_add_members` (the admin's per-person switch, default 1),
`users.display_name` (the name an owner typed for a member) and `tokens.created_on_token_id` (-> tokens
SET NULL: which of the owner's devices a member's sign-in was made on; information only). See
"Household members" below. `0045` adds `books.series_index_end` and `book_more_series.position_end`
(a range's end, 0 for none; see Series ranges below; the list's key index now covers it). `0046` adds
`books.abs_sig` / `abs_indexed_at` / `abs_file` (an Audiobookshelf `metadata.json` in a folder book's
folder: its signature, the index it was read for, what it says; derived from the file; see Audiobookshelf
metadata.json below). `0047` adds `bridge_jobs` (the Bridge's jobs: path-keyed, no FK to `books`, FK to
`libraries` with cascade, `requested_by` -> users SET NULL, a partial unique index on `dedupe_key` among
open states) and the one-row `bridge_status` (the pairing code's hash and expiry, who paired the Bridge and
when, its last heartbeat); see The Bridge below. `0048` adds `books.attachments_sig` / `attachments_indexed_at`
and `book_attachments` (book_id -> books CASCADE: the Bridge's checked `.audiosilo/` characters, recaps and
provenance; derived from the files like `abs_file`, so rebuildable and never carried by a move). `0049`
adds `books.subtitle` / `publisher` / `language` / `abridged` (NULL unknown) / `genres` / `tags` (effective
values; the lists canonical JSON), `books.genres_checked` (the genre tag's one-time backfill, as 0037's
`released_checked`), `book_labels` (book_id -> books CASCADE, `library_id`, kind = the field,
`genres`|`tags`, `label_key`, the book's spelling: derived, rebuilt by `refreshEffective`), recreates
`books_fts` with `genres, tags` columns (rows copied) and sets `abs_indexed_at` NULL on every book with
a metadata.json (`abs_sig <> ''`), so the next scan reads each again for the new fields; see Labels
below. `0050` adds `book_attachments.description` (the Bridge's checked `description.json`, Phase 1c;
`''` for none; derived like the rest of the row). `0051` adds `book_attachments.chapters` (the Bridge's
checked `chapters.json`, Phase 1d, a chapter source of its own: see Generated chapters; `''` for none).
`0053` inserts `server_state('setup_state')` as finished and dismissed on a server that already has a
library or a second account (not a demo or member), so an upgraded server never shows the first-run flow.
`server_state` also holds `first_admin` (the banner's admin until they sign in: the start-up hint) and
`metadata_region_chosen` (server#192), both written by code, no migration.
`0055` adds `books.file_order` (a folder book's file order key, `catalog.FileOrderKey` bit-cast to a
signed integer) and `file_order_indexed_at` (the index it was recorded with; NULL or another index's,
an older server's re-index, = not recorded, filled by the next scan without a re-index; derived; see
Auto book/folder detection in CONVENTIONS.md). Bridge Phase 3b: `0056` adds `books.ebook_path` /
`ebook_sig` (the book's ebook and the signature of the file the rule names; derived, backfilled by the
scan without a re-index) and `0057` `reading_progress` (a reader's place in a book's ebook: durable,
path-keyed on the book's path, no FK to the index, `device_name` from the saving token, carried by
`carryListeningState`; see Path-addressed API and Progress reconciliation in CONVENTIONS.md). Bridge
Phase 3c: `0058` adds `book_attachments.readalong` (a read-along map's checked head), `books.ebook_size`
(server#228, backfilled from the signature) and `books.ebook_sha256` / `ebook_hashed_sig` (the digest of
the ebook of a book with a map, and the sig it was computed for; all derived; see Bridge attachments and
A book's ebook in CONVENTIONS.md). Track U1: `0059` adds the upcoming releases job's tables
`upcoming_owned`, `upcoming_series`, `meta_series`, `upcoming_items` and `upcoming_announced` (derived,
path-keyed, no FK to `books`, cascaded with the library, user-state writes; see Upcoming releases in
CONVENTIONS.md). Track U3: `0060` adds the partial unique index `tokens(user_id) WHERE kind='feed' AND
revoked=0` (one calendar feed token per user; see Upcoming releases in CONVENTIONS.md). Track W1: `0061` adds
`listening_events` (Sync v2's event log: durable, path-keyed on the progress key, no FK to the index, unique
`(user_id, event_id)`, carried by `carryListeningState`, pruned at 120 days) and the progress columns `device_name`,
`finish_changed_at` and the persisted offer `other_position` / `other_device_id` / `other_device_name` / `other_at` /
`other_version`, and the index `listening_history(user_id, library_id, rel_path, ended_at)` (a span's history join;
see Listening sync in CONVENTIONS.md). `0062` adds `progress.span_at` / `span_version` (server#289: the end of the
span the row's device last applied, at the version then, so its backlog's chain lasts across POSTs; NULL or a
stale version = the old rule; see Listening sync in CONVENTIONS.md). Bridge Phase 4a: `0063` adds
`audible_accounts` and `audible_titles` (the Bridge's Audible accounts and their titles; a title's match is
path-keyed with no FK, nulled with its library and moved with its book; user-state writes; see Audible accounts
in CONVENTIONS.md). Bridge Phase 4b: `0064` adds `audible_accounts.template` / `policy_since` and
`audible_titles.import_pending` (see Audible backups in CONVENTIONS.md). `0065` adds `audible_titles.planned` /
`contest_library_id` / `contest_path` (the poll's, cleared with a match; see Audible unmatched titles in CONVENTIONS.md). Bridge Phase 4c: `0066` turns every account's `sync` off (the console's from now on) and adds
`audible_accounts.sync_queued_at` / `last_sync_at` / `refused_at`; `progress.change_seq` from `progress_change_counter` (the feed's order) and `audible_titles.no_sync` (Don't sync this book; see Audible sync in
CONVENTIONS.md). `0067` adds `books.tag_asin` / `tag_isbn` / `tag_language` /
`hints_checked` (a book's tag ASIN/ISBN/language as match hints only, never `books.asin` and never on the wire,
backfilled once like `released_checked`; see Admin catalog API (Tag identifiers are hints) in CONVENTIONS.md).
LibraForge C3: `0068` adds `unknown_asin_reports` (`asin` PK, `checked_at`, `unknown`, `sent_at`: the
unknown-ASIN report's memory, names no book or path, derived and disposable, user-state writes; the run
status is `server_state('unknown_asin_report')`; see Unknown ASIN report in CONVENTIONS.md). LibraForge E6
(server#320): `0069` adds `book_matches` (a book's recorded community match: work, recording, how
`auto`|`accepted`, run, admin, time; durable, path-keyed, no FK to the index or the runs, written by a
community edit's `BookEdit.Match` and a done `librivox.fetch` (`FoldLibrivoxFetch`), moved and joined with the book, dropped by a clear): a store listing
matched with no ASIN or ISBN is matched by it (`catalog.matchedExpr`; see Admin catalog API (Bulk
matching, Recorded community match) in CONVENTIONS.md). `0070` adds `book_matches.offered_asin` /
`offered_isbn` (server#330: the identifiers the match offered, ticked or not, `''` for none or a match
recorded before it, no backfill; a refresh never fills the offered one back) and
`match_run_items.unchanged` (server#332: the scopes a refresh item had nothing to change under when
recorded; an apply under one leaves it out unread, `''` for an item recorded before it). `0071` recreates the
`audible_titles` re-match trigger so a released preorder offers its book's place again (bridge#60: a
`preorder` title takes no part in the sync) and adds `audible_accounts.refusal_ended_at` (server#303: when a
mapping or complete poll last ended the sync's refusal; see Audible sync in CONVENTIONS.md). `0074` adds `book_hints`
(server#366: identifiers another app gave a book, source `abs` from an applied listening import, as
match hints only, never `books.asin` and never on the wire; durable, path-keyed, no FK to the index,
moved and joined with the book, owned by the import that wrote it (`import_id`, deleted by its undo);
see Listening imports in CONVENTIONS.md). `0077` (server#235) adds `users.email` (optional, not unique,
a NOCASE index), `user_identities` (a single sign-on linked to an account: UNIQUE(issuer, subject) and
UNIQUE(user_id, issuer), cascades with the user) and `oidc_pending` (sign-ins waiting for an admin, one per
issuer+subject); see Single sign-on in CONVENTIONS.md. `0078` (server#240) adds `chapter_edits` (an admin's own
chapter list made in the console's chapter editor: a `metadata.ChapterList` with the files it was made on, the first
chapter source while those are the book's files, dormant otherwise; durable, path-keyed, no FK to the index, moved
with the book, never copied onto a joined one; see Community chapters (Edited chapters) in CONVENTIONS.md) and
`cast_grants.editor` (1 for a token the editor's player streams with, capped apart from the person's cast tokens). `0079` (server#241)
adds `idx_book_matches_work` (a book's community work key is `book_matches.work_id`, else a non-empty
`upcoming_owned.work_id` resolved from the book's current identifiers (`id_key`): `catalog.workIDExpr`, `Book.work_id`; `catalog.OtherRecordings` finds a work's
books by it; see Community metadata lookup (Other recordings) in CONVENTIONS.md). `0080` (row 9c-2) adds
`progress.stay_version` (the version a sync `stay` span wrote: while set, another device's span on a base below it
never moves the place; cleared by every other writer) and `progress.edit_version` (the version of the row's last
explicit write that is not listening: a PATCH, an import's apply or undo, a move or join, a sync finish or unfinish;
a Stay on a base below it is a plain jump); see Listening sync (Stay wins) in CONVENTIONS.md. `0083` (server#210) adds
`books.path_key` (the book's path in NFC, `''` when already NFC, NULL until `catalog.KeyPaths` keys it at the start;
derived, never on the wire) and its two partial indexes; see Path spelling in CONVENTIONS.md. `0084` (server#210) adds
`path_rekeys`, the re-key's log (every row `catalog.RekeyPathState` / `RekeyLibrary` moved to its book, whole, in
`row_json`; cascades with the user and the library, never on the wire); see Move-tracking (the re-key) in CONVENTIONS.md. `0085` (server#303) adds
the triggers `progress_audible_place_insert` / `_update` (the Audible device guard: an insert, or an update moving a
row's position or finish, drops an `audible:<account>` device; only the Audible route names its device again,
`ownAudiblePlace`); see Audible sync in CONVENTIONS.md.

Routes `/me/queue`, `/me/collections/**`, `/me/share-targets` (`handlers_queue.go`,
`handlers_collections.go`; a stranger's collection id is 404, a viewer's write 403
`not_owner`, both settled before the body is checked; a whole-list PUT without its
`items` / `user_ids` array is 400, never "empty it"; a viewer disabled since being shared
stays in `shared_with` and may be sent back; capabilities `queue`, `collections`).

`0099` marks automatic rows in `match_runs`. The `auto_match` row in `server_state` holds their book id watermark, pending identified arrivals, queued LibriVox refreshes and retry time.

`0101` (Bridge Phase 3d) adds `libraries.readalong_from_narration`, the narration EPUB's `books.narration_ebook_path` / `_size` / `_sig` (a real ebook wins at read time) and `bridge_transcripts` (the Bridge's kept transcripts, a hint for the read-along estimate); see A book's ebook in CONVENTIONS.md.

`0102` (KOReader sync) adds `ebook_hashes` (KOReader's partial-MD5 document id of each file that has been a book's ebook, by the book's path, old ones kept; derived, no FK to `books`, cascaded with the library); see A book's ebook (KOReader's document ids) in CONVENTIONS.md.

`0103` (v2.8.0 B1) adds `kosync_places` (an e-reader token's sync cache per book: KOReader's words, `wrote_version`, `seen_version`; deleted with its token, a trigger on its revoke), the partial index of live `reader` tokens per user; see KOReader sync in CONVENTIONS.md.

`0104` (server#678) adds `upcoming_held` (the works a book holds by title or position in a local series, beyond its own work key, as the upcoming job last classified it; derived, path-keyed, no FK to `books`, cascaded with the library, user-state writes); see Upcoming releases in CONVENTIONS.md.

`0107` adds `person_links` (a credited name's `names.MatchKey`, the role it was matched in, `author` or `narrator`, and the one community person it is in that role), `meta_person_portraits` (a linked person's fanart.tv portrait URLs by style and when they were read) and `meta_work_people` (a work's authors and narrators as the job last read them): all derived and rebuilt by `internal/metapeople`; see Person portraits in CONVENTIONS.md.

`0108` adds `meta_person_portraits.description` (a linked person's description, `''` for none) and zeroes the table's `fetched_at`, so the job's next run reads every person again; see Person portraits in CONVENTIONS.md.

`0106` (server#736) adds `tokens.client_accepts` (the gated content kinds the token's app last listed in `X-AudioSilo-Accepts`) and `client_accepts_build` (the app/version that listed them, the only one they hold for); see Old-client gates in CONVENTIONS.md.

Book identity carries `author`/`series`/`title` plus optional `asin`/`isbn` so a
future metadata site can attach enrichment without reshaping the schema. The
`books` metadata columns are the effective values (scan, then an Audiobookshelf
`metadata.json`, then enrichment, then admin overrides; see Metadata overrides below).

## Reference: CONVENTIONS.md (read on demand)

These topics live in [CONVENTIONS.md](CONVENTIONS.md), not here, to keep this file small.
**Before changing code a topic below covers, read its entry** (`grep -n '<topic>'
CONVENTIONS.md`, then Read that range). When you add or change a rule, edit it there and
keep this index in step (one line per topic).

- **Conventions**
  - Every feature ships with a test
  - Wire goldens (`internal/api/wire_golden_test.go`, `testdata/wire/`: the player envelopes' shapes, `-update`, the player's copy; `TestWireGolden/coverage` fails when a wire field or map key appears in no golden)
  - Migrations are append-only
  - Secrets
  - The server's own 401s are marked (`X-AudioSilo-Unauthorized`, capability `unauthorized_mark`; an unchecked token is a 503)
  - Connect / invite / pairing flow
  - Home and away addresses (`addresses` capability)
  - Home HTTP (`tls.home_http`, security-relevant)
  - Invite vs recovery (`auth_codes.kind`)
  - Password ends sessions (server#281: change, reset, Sign out everywhere; sessions, pairing codes, recovery code; the change's `signed_out` answer and the admin's End API keys (keys, e-reader tokens, the calendar link), server#285)
  - Personal API keys (`tokens.kind='api'`)
  - KOReader sync (v2.8.0 B1, capability `kosync`: e-reader tokens `tokens.kind='reader'`, `/kosync` routes, `/me/reader-tokens`, the book from a document id, push and pull, `kosync_places`, `koreader:` device ids)
  - OPDS catalog (v2.8.0 B2, capability `opds`: `/opds` feeds and their paging, the e-reader token as HTTP Basic, `catalog.ebookScope`, the ebook and cover routes, entries, `opds_path`)
  - Old-client gates (security-critical: `X-AudioSilo-Accepts`, `auth.Credential.Sees`, the content kinds `podcasts` and `narration-ebooks`, the version rule for our own players, the list stored per token, a later gate; server#736)
  - Single sign-on, Sign in with OpenID Connect (server#235, `internal/oidc`, `auth/identities.go`, `0077`: config `auth.oidc` and settings `signin`, the secret, public_url, Decide, pending sign-ins, the flow and its cookies, finish, role sync, the admin routes)
  - Web player at `/web`
  - Admin console (`admin-ui/` + `internal/web/adminui`)
  - Community metadata lookup (Phase 1.5, `internal/meta`; audiosilo-meta pinned at a tag in go.mod)
  - Automatic match on add (server#649, `internal/automatch`, `0099`)
  - Upcoming releases (Track U1, `internal/upcoming`: the job, silent baseline, `upcoming_announced`, `book_released`; U3: the `feed` token, `releases.ics`, the Upcoming cover)
  - Person portraits and descriptions (`internal/metapeople`, `0107`, `0108`, capabilities `person_portraits`, `person_descriptions`: the job's name links, `GET /people/portraits`, `GET /people/profile`, `GET /meta/portrait` and its one-host fetch allowlist)
  - Unknown ASIN report (LibraForge C3, `internal/coverage`, `0068`: opt-in `metadata.report_unknown`, candidates, lookups, the POST and what it carries, https only, no redirects, quiet week, demo skip)
  - Native deep-link association
  - SQLite (incl. the readers' mmap on shfs, `database.mmap`)
  - Pagination
  - JSON compression (`api/compress.go`)
  - List cache (`api/listcache.go`)
  - Content generation (`store/userstate.go`: user-state writes, the per-cache audit)
  - Path safety
  - Path-addressed API
  - Path spelling (server#210, `catalog/pathspelling.go`, `0083`: `books.path_key`, `KeyPaths`, `Spelling`, where it is applied, what stays exact; a podcast show's path: `PodcastShowSpelling`)
  - Recognized audio
  - In-process probe (server#261, `metadata/fastprobe*.go`: ffprobe's answer read in Go, ffprobe the fallback)
  - Share faults (server#360, SRV-MEDIA: transient vs lasting vs the server's own limits, `metadata.TransientFault`, what each answers)
  - Transcoding
  - Watch renditions (Track W2, `media/rendition.go`, `api/handlers_renditions.go`: `stream?rendition=watch`, the renditions routes, the cache)
  - Sharing & access (shares)
  - Move-tracking (incl. the re-key, server#210: `catalog/rekey.go`, `0084` `path_rekeys`, at the start and after each scan)
  - Auto book/folder detection
  - Metadata overrides (admin redesign Phase 2a, `catalog/overrides.go`)
  - Series spellings (`catalog/moreseries.go`)
  - Admin catalog API
  - Rate limiting by route class
  - Health issues (`catalog/issues.go`, `api/handlers_health.go`)
  - Server settings, system status, updates, logs (admin redesign Phase 5a)
  - Backups, audit log, notifications (admin redesign Phase 5b)
  - Folder permissions (server#368, `internal/fsaccess`, the Docker entrypoint's checks)
  - Support card
  - Library export
  - Library admin
  - User/account admin
  - Admin stats
  - Progress reconciliation
  - Listening sync (Sync v2, Track W1, `catalog/listening_sync.go`: events, the backstop, other_place, file remap, `put` events, Stay wins)
  - Chapters are normalized
  - Community chapters (incl. Generated chapters, Bridge Phase 1d, and Edited chapters, server#240)
  - Podcasts (Bridge Phases 2c-1, 2c-2a, 2c-2b and 2c-3: discovery, OPML import/export)
  - Managed modules (Bridge Phase 2a, `internal/modules`, `api/modules.go`)
  - Audible accounts (Bridge Phase 4a, module `audible`: `0063`, the Bridge's routes, `audible.poll` and its scheduler, the console's card and titles page, its Remove, `GET` and `DELETE /admin/audible/accounts[/{account}]` outside the toggle)
  - Audible backups (Bridge Phase 4b, `audible.import`: `0064`, the policy and `policy_since`, preorders, the fold onto the title's match, the backup routes, the console's actions)
  - Audible unmatched titles (4b owner fixes, `0065`: `planned` and `contested` on the titles, the poll's `template`, the console's planned line and contested explanation)
  - Audible sync (Bridge Phase 4c, `audible.sync`, `0066`: the console's switch and Don't sync, the scheduler, FurthestOnly, `POST /bridge/audible/accounts/{account}/listening`, `GET /bridge/progress`)
  - Add from LibriVox (LibriVox L6, `librivox.fetch`: the admin routes, the job's params and result, `FoldLibrivoxFetch`, `.audiosilo/librivox.json` not read yet)
  - Unavailable-root guard
  - First-run setup (Phase F1, `catalog/setup.go`, `library/preview.go`, `api/handlers_admin_setup.go`)

## Roadmap

- **Phase A (done)**: auth/QR, admin, 3 views, scanner, FTS search, pagination,
  Range streaming, per-user listening state.
- **Phase A.1 (done)**: baked-in web UI (`internal/web`) - public connect page
  (auth-code box → QR + links) and a vanilla-JS admin console, replaced by the
  `admin-ui` React console at the admin redesign's Phase 1b cutover (see "Admin
  console" above). The connect and setup pages are still vanilla: all styling in
  `assets/style.css`, all behaviour in external JS - no inline `<style>`/`style=`/
  `<script>`, so the strict same-origin CSP holds.
- **Phase A.3 (done)**: **copy-invite** links (fragment-carried auth code →
  auto-redeem connect screen), app-or-web QR (HTTPS `web_url` for Universal/App
  Links + `audiosilo://` custom scheme), and the **web player** served at `/web`
  from `web_dir`. The player is the audiosilo-frontend Expo export, baked into the
  Docker image (pinned, not vendored in this repo); updates ship as a new image.
- **Phase A.2 (done)**: path identity + **filesystem-based shares** (named sets of
  path rules; filtered-tree browse; whole-library sugar), durable state re-keyed to
  the path, and cheap **move-tracking**. The admin console manages shares under
  People > Shares, with a library path picker.
- **Phase B**: `POST /uploads` → parse + placement suggestion; AAX→M4B conversion
  (user-supplied activation bytes, never stored).
- **Phase C**: `?transcode=` on the stream endpoint (ffmpeg pipe to MP3) - **done**
  (see Transcoding above). Remaining: WebSocket `/api/v1/ws` realtime sync reusing
  the last-write-wins merge + offline replay.
- **Phase D (designed)**: server federation - peering, remote shelves, hybrid
  routing (proxy catalog + signed direct stream), reusing shares as the share unit.
  See the plan file.

`GET /api/v1/server` advertises capability flags (`admin_ui`, `web_player`,
`upload`, `transcode`, `websocket`, `api_keys`, `metadata`, `meta_bundle`, `meta_covers`, `other_recordings`,
`export`, `browse_people`, `series_memberships`, `series_books`, `cover_sizes`, `next_book`, `queue`, `collections`,
`user_stats`, `ratings`, `progress_edit`, `my_devices`, `annotations`, `bookmark_client_id`, `addresses`, `household`, `cast`,
`household_members`, `bridge`, `podcast_fetch`, `podcast_discovery`, `podcast_opml`, `podcast_request_dismiss`, `ebooks`, `readalong`, `upcoming`,
`upcoming_calendar`, `upcoming_covers`, `listening_sync`, `listening_stay`, `renditions`, `oidc`, `unauthorized_mark`, `kosync`, `opds`), plus one flag per managed module (`contributions`, `podcasts`, `audible`); flip them on
as phases land. A module's flag is its toggle AND its Bridge requirement met (see Managed modules). `bridge` is true only while a paired Bridge's heartbeat is under two minutes old, with
the `bridge: {version, features}` block beside `capabilities` for a signed-in caller only (see The Bridge above). `series_memberships` is true (books in several series: `memberships=1` on
`/libraries/{id}/books?series=` and `/libraries/{id}/series`, and `series_list` on a player
`Book` in more than one series; see API surface below). `series_books` is true (the first page of several
series' books in one request, `GET /libraries/{id}/series/books`; see API surface below). `addresses` is true (home/away addresses on pairing, exchange and login, and
`GET /addresses`; see Home and away addresses above). `household` (`/me/household`,
`/household/listening`) and `cast` (`POST /cast/token` + cast tokens on a book's cover/stream) are
true (player redesign Phase 8; see Listening in the house and Cast tokens above). `household_members`
is true (`/me/household/members`; player redesign Phase 8b-1, see Household members above).
`browse_people` is true (the player's browse lists and `/books?narrator=`),
`cover_sizes` is true (`GET /libraries/{id}/cover?size=`) and `next_book` is true
(`GET /libraries/{id}/next`). `queue`, `collections`, `user_stats`, `ratings`,
`progress_edit` and `my_devices` are true (player redesign Phase 1b, see the API surface
below and Your listening). `transcode` already reflects whether ffmpeg is configured;
`api_keys` is true (user-minted personal access tokens are supported);
`metadata` reflects whether the Phase 1.5 metadata lookup is live
(`metadataOn()`: a valid `metadata.base_url` at start AND the live
`metadata.enabled`, which the admin can toggle at `PATCH /admin/settings`);
`meta_bundle` (`/meta`'s `include=previous` / `spoilers=hide`), `meta_covers`
(`GET /libraries/{id}/meta/cover`) and `other_recordings` (`/item`'s `other_recordings`, `/meta`'s
`local_others`; `Book.work_id` rides on every book regardless) track `metadata`. `upcoming` (`GET /me/upcoming`) is `metadata`
AND the live `upcoming.enabled`; `upcoming_calendar` (the calendar feed) and `upcoming_covers`
(`GET /me/upcoming/cover`) are exactly `upcoming` (see Upcoming releases in CONVENTIONS.md).
`renditions` is ffmpeg configured AND the rendition cache open (a data dir), with the kinds
served in a top-level `"renditions": ["watch"]` beside `auth` (`[]` while off; see Watch
renditions in CONVENTIONS.md). `oidc` is single sign-on configured (`auth.oidc.enabled`, a
public_url and a valid provider config at start; `false`, not absent, while off), with `"oidc"` in
`auth.methods` and `auth.oidc: {name}` beside it (see Single sign-on in CONVENTIONS.md). `unauthorized_mark`
is true (every 401 the server writes carries `X-AudioSilo-Unauthorized`; see The server's own 401s are marked in CONVENTIONS.md). A
top-level `accepts` lists the gated content kinds a client may name in `X-AudioSilo-Accepts` (`["podcasts", "narration-ebooks"]`; see Old-client gates in CONVENTIONS.md).

## API surface

See `internal/api/api.go` for the full route table. Public: `/server`,
`/auth/redeem`, `/auth/exchange`, `/auth/login`, single sign-on's `GET /auth/oidc/start`,
`GET /auth/oidc/callback` and `POST /auth/oidc/finish` (trades the sign-in its HttpOnly cookie holds,
never a token in a URL, answering as `/auth/exchange`), the well-known association files,
and the static UI (`/`, `/connect`, `/admin`, `/web/...`), and the Bridge's pairing exchange
(`POST /bridge/pair`). Everything else needs a session bearer token (or an API key), except the
Bridge's own routes (`/bridge/*`), which take only a bridge token, and the calendar feed
(`GET /me/upcoming/releases.ics`), which takes only its owner's calendar feed token (as `?token=`
or the header; see Upcoming releases in CONVENTIONS.md); `/admin/*` additionally requires
the admin role. The
metadata lookup is `GET /libraries/{id}/meta?path=` (authed, scope-checked like
the other `?path=` content endpoints; 404 when metadata is disabled), plus
`GET /meta/work?id=<work id>` (authed, no library scope - global community data;
404 when metadata is disabled or the work id is unknown). The player's community
covers come through `GET /libraries/{id}/meta/cover?path=&url=&size=` (`meta_covers`;
see Community covers).
Person portraits (`person_portraits`, Preview): `GET /people/portraits` (the caller's credited names linked,
per role, to a community person with a portrait: one entry per name and `role`, each style's content version) and `GET
/meta/portrait?person=&style=&size=` (media auth; only a stored portrait on `assets.fanart.tv`). `person_descriptions` (Preview): `GET
/people/profile?name=&role=author|narrator` (one such name's person: description and portrait versions, either
omitted; 404 with neither, or when no book the caller can see credits the name in the role); see Person
portraits in CONVENTIONS.md.
The player's browse lists are `GET /libraries/{id}/authors` (`{authors, unknown, total_books}`),
`/narrators` (`{narrators, unknown, total_books}`; `total_books`, v2.7.0, is the scoped book count,
a co-credit once, where the people's counts sum it per person) and `/series` (`{series}`) (authed,
`libraryScope`: 403 no access, 404 unknown library; counts only the caller's
granted books; `api/handlers_browse.go`), and `GET /libraries/{id}/books` filters
by `series=` (any spelling, see Series spellings), and by `author=` / `narrator=` matching the whole credit or exactly
one person it names (`catalog.creditFilter`: an FTS5 phrase narrows the candidates,
the `credit_has` SQL function keeps the exact ones; `/admin/books` filters the same way),
and by `genre=` / `tag=` (one value each, any case, `catalog.labelFilters`; see Labels; an older
server ignores them, so a player filtering a loaded library by the books' own `genres` / `tags`
needs no capability).
Books in several series (capability `series_memberships`): with `memberships=1`,
`/books?series=` also matches a book whose `more_series` names it (`catalog.seriesFilter`,
as `/admin/books`) and `/series` counts a book in every series it is in (`extra_books`);
without it both see main series only, as a client that places books by `series_index`
needs. A player `Book` in more than one series carries `series_list` (every series, the
main one first, with its position in each; omitted otherwise). A position that is a range
(an omnibus) adds `series_index_end` / an entry's `position_end` (omitempty; `series_index` /
`position` stay the start). `series_unnumbered: true` (omitted otherwise) is a number an admin cleared,
so a client reads none from the title.
The first page of several series' books in one request (capability `series_books`, the
player's Series cards) is `GET /libraries/{id}/series/books?name=A&name=B[&limit=N]` ->
`{"series": [{name, books, next_cursor?}]}` (authed, `browseScope` like `/books`; 400 for no
names or over `maxSeriesBatch` = 50 distinct ones). Names come back verbatim (each finds its series in any spelling, by its key), empty ones ignored
(`catalog.ListSeriesBooks` skips them too), duplicates answered once, entries in request
order; each entry is exactly the page `/books?series=<name>&memberships=1&limit=N` returns
(`ListSeriesBooks`: one `ListBooks` per name), so its `next_cursor` continues there, with
`books: []` for a series with no books in scope.
Player redesign Phase 1b (`api/handlers_ratings.go`, `handlers_mydevices.go`): **ratings**
are `GET`/`PUT`/`DELETE /libraries/{id}/rating?path=` (`{"rating": Rating | null}`; `Rating =
{library_id, path, rating 1-5, note, created_at, updated_at}`; PUT `{rating, note?}` resolves a
part path to its book with `bookAt` and stores on the book's path, 400 for a rating that isn't a
whole 1-5 or a note over 500 runes after trimming; GET/DELETE read the book's the same way, from the index
alone (`ratingPath`; DELETE also clears a row at the path given, `removedPaths`; see Path-addressed API, the
book-path rule, in CONVENTIONS.md);
DELETE 204 idempotent) and `GET /me/ratings` (`{"ratings": [Rating + book?]}`, newest first,
scope-filtered like favourites: a revoked share hides a rating, never deletes it; books via
`BooksByPaths`). Table `ratings` (`0027`), path-keyed, carried by `carryListeningState` (a
collision keeps the newer `updated_at`, whole). **My devices** are `GET
/me/devices` (the caller's own live sessions and API keys, `auth.ListDevices(caller)` without
`user_id`/`username`, `current` marks the request's token) and `DELETE /me/devices/{id}` (200
`{"current": bool, "members_signed_out": int}`; `auth.RevokeOwnDeviceAndMembers`, with
`?also_members=1` also signing out the caller's household members' sign-ins made on that device,
with the API keys and the calendar link they made from one;
owner-scoped: anyone else's, unknown, revoked or
pairing id is 404 and untouched; revoking the current device is allowed and its token is dead from
the next request; an API-key caller may revoke).
Listening in the house is `GET`/`PUT /me/household` and `GET /household/listening`; casting is
`POST /cast/token` (see the two Phase 8 bullets above). Household members are
`/me/household/members[/{id}[/session|/pair|/devices[/{device_id}]|/reader-tokens[/{token_id}]]]` (see Household members above).
The reader (Bridge Phase 3b, capability `ebooks`): a player `Book` carries `ebook: {path, size}`
(omitted when none; `source: "transcript"` for the Bridge's narration EPUB, Phase 3d, hidden from
players before 2.8.0), `GET /libraries/{id}/ebook?path=<book>` serves it (header auth only, never
`?token=`), `GET`/`PUT /libraries/{id}/reading-progress?path=` keep the reader's place (Sync v2's
conflict rule, `other_place` on a diverged save), and `GET /web/reader.html` is the player's reader
document under its own CSP (see Web player at `/web` and Path-addressed API in CONVENTIONS.md).
KOReader sync (v2.8.0 B1, capability `kosync`): KOReader's custom sync server at `/kosync`
(`GET /users/auth`, `POST /users/create` 402, `PUT /syncs/progress`, `GET /syncs/progress/{document}`),
authenticated by an e-reader token's `x-auth-user`/`x-auth-key` only; the owner mints, lists and ends
them on `GET`/`POST /me/reader-tokens`, `DELETE /me/reader-tokens/{id}` (session only), and a household
member's are also listed and ended by their owner (`/me/household/members/{id}/reader-tokens`); see KOReader sync
in CONVENTIONS.md. The OPDS catalog (v2.8.0 B2, capability `opds`): an OPDS 1.2 catalog of the books with an
ebook at `/opds` (feeds, search, `/opds/ebook` and `/opds/cover`), authenticated by the same e-reader token as
HTTP Basic only, showing the owner's own scope; see OPDS catalog in CONVENTIONS.md.
What to play after a book is `GET /libraries/{id}/next?path=` (authed, scoped like
`item`: 400 bad id/missing path, 403 outside the grant, 404 no library/book;
`{source: community|series|folder|none, next?, book?, work?}`, see Next book above).
The library export is `GET /admin/libraries/{id}/export` (admin only; returns a
JSON attachment, not the usual envelope - see Library export above).
Server settings are `GET`/`PATCH /admin/settings` (admin only): a section-keyed
envelope (`general`, `network`, `players`, `metadata`, `demo`, `household`, `backups`, `modules`, plus `locked`,
`restart_settings`, `restart_pending`) whose PATCH takes the same shape with only
the settings to change (`{"metadata":{"enabled":false}}` still flips the lookup);
see "Server settings" above.
