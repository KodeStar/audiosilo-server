import { useEffect, useMemo, useRef } from 'react';
import {
  keepPreviousData,
  queryOptions,
  useInfiniteQuery,
  useQueries,
  useQuery,
  useQueryClient,
  type InfiniteData,
  type QueryClient,
  type UseQueryResult,
} from '@tanstack/react-query';
import { refKey, refOf } from '@/lib/book-route';
import { isBookLibrary } from '@/lib/library-kind';
import { scanActive } from '@/lib/library-scan';
import {
  firstPortrait,
  indexPortraits,
  portraitChoices,
  portraitVersions,
  type PortraitIndex,
  type PortraitSet,
} from '@/lib/portrait-model';
import { compact } from '@/lib/utils';
import {
  api,
  ApiError,
  type BookFilter,
  type BookListParams,
  type MatchBy,
  type ThumbSize,
} from './client';
import { loadCommunityCover, loadThumb } from './cover-batch';
import { thumbCache } from './thumb-cache';
import { loadWork, type WorkAnswer } from './work-batch';
import type {
  AdminBook,
  AdminBookDetail,
  AdminBookPage,
  AdminLibrary,
  AdminSettings,
  AuditFilter,
  BookRef,
  Import,
  FolderMode,
  MatchOutcome,
  MatchApplyRequest,
  MatchRun,
  MatchRunList,
  MetaMirrorStatus,
  PersonField,
  PersonProfile,
  SetupEnvelope,
  SetupPatch,
  ServerEventKind,
  SessionCursor,
  SessionFilter,
  SystemStatus,
} from './types';

/** What names a book and its community match: the key of its /meta answer. */
export type BookIdentity = Pick<AdminBook, 'library_id' | 'path' | 'asin' | 'isbn'>;

// Query keys live here so invalidation and the hooks can't drift apart.
export const keys = {
  addresses: ['addresses'] as const,
  server: ['server'] as const,
  stats: ['admin', 'stats'] as const,
  settings: ['admin', 'settings'] as const,
  /** The upcoming check this console asked for and awaits (useUpcomingCheck): never fetched. */
  upcomingCheck: ['admin', 'upcoming-check'] as const,
  system: ['admin', 'system'] as const,
  metaMirror: ['admin', 'meta-mirror'] as const,
  update: ['admin', 'update'] as const,
  support: ['admin', 'support'] as const,
  logs: (level: string, q: string) => ['admin', 'logs', level, q] as const,
  backups: ['admin', 'backups'] as const,
  notifyTargets: ['admin', 'notifications'] as const,
  bridge: ['admin', 'bridge', 'status'] as const,
  /** Settings > Sign-in's single sign-on status (GET /admin/oidc/status). */
  oidcStatus: ['admin', 'oidc', 'status'] as const,
  /** People's waiting sign-ins (GET /admin/oidc/pending). */
  oidcPending: ['admin', 'oidc', 'pending'] as const,
  /** The first-run flow's state (GET /admin/setup). */
  setup: ['admin', 'setup'] as const,
  /** A folder's setup preview (POST /admin/setup/preview), by root. */
  setupPreview: (root: string) => ['admin', 'setup', 'preview', root] as const,
  /** The setup flow's phone pairing token: outside `setup`, so refreshing the state never mints another. */
  setupPair: ['admin', 'setup-pair'] as const,
  /** The Audible accounts (Check now refreshes them: the queued time). */
  audibleAccounts: ['admin', 'audible', 'accounts'] as const,
  /** Every loaded Audible titles list (a prefix: a landed poll refreshes them). */
  audibleTitleLists: ['admin', 'audible', 'titles'] as const,
  audibleTitles: (account: string, state: string, matched: string, q: string) =>
    ['admin', 'audible', 'titles', account, state, matched, q] as const,
  /** Library > LibriVox: a search, and one work's recordings. */
  librivoxSearch: (q: string) => ['admin', 'librivox', 'search', q] as const,
  librivoxWork: (id: string) => ['admin', 'librivox', 'work', id] as const,
  /** One Bridge job by id (under bridgeJobLists, so queueing or cancelling refreshes it). */
  bridgeJob: (id: number) => ['admin', 'bridge', 'jobs', 'one', id] as const,
  /** Settings > Modules (a settings save or a Bridge status change moves it). */
  modules: ['admin', 'modules'] as const,
  /** Every loaded Bridge job list (a prefix: invalidate after queueing or cancelling). */
  bridgeJobLists: ['admin', 'bridge', 'jobs'] as const,
  bridgeJobs: (state: string, kind: string) => ['admin', 'bridge', 'jobs', state, kind] as const,
  /** One book's Bridge jobs (under bridgeJobLists, so queueing or cancelling refreshes it). */
  bookBridgeJobs: (libraryId: number, path: string) =>
    ['admin', 'bridge', 'jobs', 'book', libraryId, path] as const,
  /** Every generate estimate (a prefix: a job that ends changes what a book has). */
  bridgeEstimates: ['admin', 'bridge', 'estimate'] as const,
  /** One book's estimates (a prefix of its brief and its full answer). */
  bridgeEstimate: (libraryId: number, path: string) =>
    ['admin', 'bridge', 'estimate', libraryId, path] as const,
  events: ['admin', 'events'] as const,
  eventList: (kind: ServerEventKind | undefined) =>
    ['admin', 'events', 'list', kind ?? ''] as const,
  audit: (filter: AuditFilter) => ['admin', 'audit', filter] as const,
  /** Every cover thumbnail (a prefix). */
  thumbs: ['thumb'] as const,
  thumb: (libraryId: number, path: string, size: ThumbSize, version = '') =>
    ['thumb', libraryId, path, size, version] as const,
  libraries: ['admin', 'libraries'] as const,
  recentBooks: (libraryId: number) => ['books', 'recent', libraryId] as const,
  /** Every listing of one library's folders (a prefix: a scan changes them). */
  browseLibrary: (libraryId: number) => ['fs', libraryId] as const,
  browse: (libraryId: number, path: string) => ['fs', libraryId, path] as const,
  /** A folder's first page with its own entry (`?detail=1`): the Folders screen's listings. */
  folderDetail: (libraryId: number, path: string) => ['fs', libraryId, path, 'detail'] as const,
  /** The selected folder's pages after its first, from `offset` of `total`, for its totals. */
  folderRest: (libraryId: number, path: string, offset: number, total: number) =>
    ['fs', libraryId, path, 'rest', offset, total] as const,
  /** A later page of a folder's listing, from `offset` (under `browse`, so its refetches reach it). */
  browsePage: (libraryId: number, path: string, offset: number) =>
    ['fs', libraryId, path, offset] as const,
  dirs: (path: string) => ['admin', 'dirs', path] as const,
  users: ['admin', 'users'] as const,
  user: (id: number) => ['admin', 'user', id] as const,
  invites: ['admin', 'invites'] as const,
  shares: ['admin', 'shares'] as const,
  /** Every admin book list and facet count (a prefix: invalidate after any edit). */
  books: ['admin', 'books'] as const,
  /** Every loaded book list (a prefix). */
  bookLists: ['admin', 'books', 'list'] as const,
  bookList: (params: BookListParams) => ['admin', 'books', 'list', params] as const,
  bookFacets: (filter: BookFilter) => ['admin', 'books', 'facets', filter] as const,
  bookCount: (filter: BookFilter) => ['admin', 'books', 'count', filter] as const,
  people: (field: PersonField, libraryId?: number) =>
    ['admin', 'books', 'people', field, libraryId ?? 0] as const,
  series: (libraryId?: number) => ['admin', 'books', 'series', libraryId ?? 0] as const,
  /** GET /people/portraits (under `books`: an edit or a merge changes the names). */
  personPortraits: ['admin', 'books', 'portraits'] as const,
  /** GET /people/profile of a credited name in a role (under `books`, like the portraits). */
  personProfile: (role: PersonField, name: string) =>
    ['admin', 'books', 'profile', role, name] as const,
  /** A person's first loadable portrait from choice `from` on, at a size and their versions. */
  portrait: (person: string, size: ThumbSize, versions: string, from: number) =>
    ['portrait', person, size, versions, from] as const,
  /** Every book page of every library (a prefix). */
  allBookPages: ['admin', 'book'] as const,
  /** Every book page of one library (a prefix: a scan changes them). */
  bookPages: (libraryId: number) => ['admin', 'book', libraryId] as const,
  book: (libraryId: number, path: string) => ['admin', 'book', libraryId, path] as const,
  /** Every match search of one book (a prefix: an edit changes what they find). */
  matches: (libraryId: number, path: string) =>
    ['admin', 'book', libraryId, path, 'match'] as const,
  match: (libraryId: number, path: string, by: MatchBy) =>
    ['admin', 'book', libraryId, path, 'match', by] as const,
  communityCover: (url: string, size: ThumbSize) => ['admin', 'communityCover', size, url] as const,
  /** A book's media token for the chapter editor's player: outside `book`, so a page refresh never mints another. */
  mediaToken: (libraryId: number, path: string) =>
    ['admin', 'media-token', libraryId, path] as const,
  /** A book's /meta answers (a prefix: a finished Bridge job changes them). */
  bookMeta: (libraryId: number, path: string) => ['meta', libraryId, path] as const,
  /** A book's /meta answer, by identifiers: a new ASIN or ISBN (a new match) asks again. */
  bookMetaOf: (b: BookIdentity) => ['meta', b.library_id, b.path, b.asin, b.isbn] as const,
  /** A book's community work, by identity and identifiers: a new ASIN or ISBN asks again. */
  bookWork: (b: AdminBook) => ['meta', 'work', b.library_id, b.path, b.asin, b.isbn] as const,
  /** The Health summary and the duplicate groups (a prefix: a scan or an ignore changes them). */
  issues: ['admin', 'issues'] as const,
  issueSummary: ['admin', 'issues', 'summary'] as const,
  duplicates: (ignored: boolean, across = false) =>
    ['admin', 'issues', 'duplicates', ignored, across] as const,
  seriesSpellings: (ignored: boolean) => ['admin', 'issues', 'series-spellings', ignored] as const,
  jobs: ['admin', 'jobs'] as const,
  /** Bulk match runs and every page of their items (a prefix). */
  matchRuns: ['admin', 'match-runs'] as const,
  matchRunItems: (id: number, outcome: MatchOutcome) =>
    ['admin', 'match-runs', id, 'items', outcome] as const,
  /** Every page of scan history (a prefix). */
  scanRuns: ['admin', 'scan-runs'] as const,
  scanRunList: (libraryId: number) => ['admin', 'scan-runs', 'list', libraryId] as const,
  scanRun: (id: number) => ['admin', 'scan-runs', id] as const,
  /** Every Activity period and listening-days query (a prefix). */
  activityAll: ['admin', 'activity'] as const,
  activity: (range: string) => ['admin', 'activity', range] as const,
  listeningActivity: (range: string) => ['admin', 'activity', 'listening', range] as const,
  /** Every period of one person's listening days (a prefix; 0 is everyone). */
  listeningDaysOf: (userId: number) => ['admin', 'activity', 'days', userId] as const,
  listeningDays: (range: string, userId: number) =>
    ['admin', 'activity', 'days', userId, range] as const,
  /** Live sessions and every session list (a prefix). */
  sessions: ['admin', 'sessions'] as const,
  liveSessions: ['admin', 'sessions', 'live'] as const,
  sessionList: (filter: SessionFilter, limit: number) =>
    ['admin', 'sessions', 'list', filter, limit] as const,
  /** Everyone's devices and each person's (a prefix). */
  devices: ['admin', 'devices'] as const,
  userDevices: (userId: number) => ['admin', 'devices', userId] as const,
  userProgress: (userId: number) => ['admin', 'user', userId, 'progress'] as const,
  /** Every import list: everyone's (0) and each person's (a prefix). */
  importLists: ['admin', 'imports', 'list'] as const,
  importList: (userId: number) => ['admin', 'imports', 'list', userId] as const,
  importDetail: (id: number) => ['admin', 'imports', 'detail', id] as const,
};

/**
 * Refetches everything a change to accounts, access or invites can touch: the
 * people list, every open user page, invites, shares (members) and the overview.
 */
export function invalidatePeople(qc: QueryClient) {
  for (const key of [keys.users, ['admin', 'user'], keys.invites, keys.shares, keys.stats]) {
    void qc.invalidateQueries({ queryKey: key });
  }
}

/**
 * Drops what the console holds for deleted people (their page and progress,
 * devices, imports and listening days), so nothing asks the server for them
 * again: each would only answer 404. Call it once their page is gone, with
 * invalidatePeople for the lists they were on.
 */
export function forgetUsers(qc: QueryClient, ids: readonly number[]) {
  for (const id of ids) {
    for (const key of [
      keys.user(id),
      keys.userDevices(id),
      keys.importList(id),
      keys.listeningDaysOf(id),
    ]) {
      qc.removeQueries({ queryKey: key });
    }
  }
}

/** Refetches what a library change touches: the list, the overview, shares (labels). */
export function invalidateLibraries(qc: QueryClient) {
  for (const key of [keys.libraries, keys.stats, keys.shares]) {
    void qc.invalidateQueries({ queryKey: key });
  }
}

const serverInfoQuery = { queryKey: keys.server, queryFn: api.serverInfo, staleTime: 5 * 60_000 };

export function useAddresses() {
  return useQuery({ queryKey: keys.addresses, queryFn: api.addresses });
}

export function useServerInfo() {
  return useQuery(serverInfoQuery);
}

/**
 * useServerInfo read again on every focus and every 5 minutes: the shell's
 * update notice, so a tab left open across an upgrade learns of it.
 */
export function useServerInfoLive() {
  return useQuery({
    ...serverInfoQuery,
    refetchInterval: 5 * 60_000,
    refetchOnWindowFocus: 'always',
  });
}

/**
 * The single sign-on as the server runs it, and its provider's discovery (tried
 * when due by the request itself, so a minute's staleness is enough).
 */
export function useOIDCStatus() {
  return useQuery({
    queryKey: keys.oidcStatus,
    queryFn: api.oidcStatus,
    staleTime: 60_000,
  });
}

/**
 * The single sign-ons waiting for an admin: People's card and its section's
 * count. Polled gently, as a sign-in can park at any time.
 */
export function useOIDCPending(enabled = true) {
  return useQuery({
    queryKey: keys.oidcPending,
    queryFn: api.oidcPending,
    enabled,
    refetchInterval: 60_000,
  });
}

/** Catalog totals + who's listening. Polled so "listening now" stays live. */
export function useStats() {
  return useQuery({ queryKey: keys.stats, queryFn: api.stats, refetchInterval: 30_000 });
}

/** Report status changes asynchronously after a save; only its mounted topic polls, at most twice a minute. */
export const REPORT_STATUS_POLL_MS = 30_000;

/** How often the settings are read while a Check now is awaited: its run takes seconds. */
export const UPCOMING_CHECK_POLL_MS = 5_000;

/**
 * The settings. poll, the Metadata topic's, says from the settings last read
 * whether to ask again, every everyMs, for a job's status (the report's rule:
 * settings-model's pollsReport; a Check now's: useUpcomingCheck); asked after
 * each read, so polling stops once the status settles (server#335).
 */
export function useSettings(
  poll?: (settings: AdminSettings) => boolean,
  everyMs = REPORT_STATUS_POLL_MS,
) {
  return useQuery({
    queryKey: keys.settings,
    queryFn: api.settings,
    staleTime: 5 * 60_000,
    refetchInterval: (query) =>
      poll && query.state.data && poll(query.state.data) ? everyMs : false,
  });
}

/** How often Settings > Modules asks again: as often as the Bridge's status does. */
export const MODULES_POLL_MS = 15_000;

/**
 * Settings > Modules' list: each module's toggle, capability and Bridge state,
 * asked again as often as the Bridge's status (a heartbeat can make a module
 * ready) and after every settings save (useSaveSettings).
 */
export function useModules() {
  return useQuery({
    queryKey: keys.modules,
    queryFn: api.modules,
    refetchInterval: MODULES_POLL_MS,
  });
}

/**
 * What the server depends on (Health > System; Settings and About read parts).
 * Health > System polls it every 30 seconds (`poll`); elsewhere it's fresh for a minute.
 */
export function useSystem({ poll = false } = {}) {
  return useQuery({
    queryKey: keys.system,
    queryFn: api.system,
    staleTime: 60_000,
    refetchInterval: poll ? 30_000 : false,
  });
}

/**
 * How far the browser's clock may lag the server's and still see a check the
 * server made due "now" (Check now answers with next_check_at = the server's now)
 * as due: without it, a browser a second behind would never follow the check.
 */
export const MIRROR_CLOCK_SKEW_MS = 60_000;

/**
 * The local metadata copy is busy: downloading, being opened (at the server's start
 * or after a download), its check running (no next check yet), or a check due now
 * (Check now was pressed). Its progress is worth following.
 */
export function mirrorBusy(m: MetaMirrorStatus | undefined, now: number = Date.now()): boolean {
  if (!m) return false;
  return (
    m.state === 'downloading' ||
    m.state === 'opening' ||
    !m.next_check_at ||
    Date.parse(m.next_check_at) <= now + MIRROR_CLOCK_SKEW_MS
  );
}

/** Puts the local copy's status into the cached system status. */
function mergeMirror(qc: QueryClient, mirror: MetaMirrorStatus) {
  qc.setQueryData<SystemStatus>(keys.system, (s) =>
    s ? { ...s, metadata: { ...s.metadata, mirror } } : s,
  );
}

/**
 * The mirror's route refused for good (metadata turned off elsewhere, or no copy kept:
 * restarted into remote mode): drops the copy from the cached system status, so the
 * page stops following it at once, and says whether it did.
 */
function dropGoneMirror(qc: QueryClient, err: unknown): boolean {
  if (!(err instanceof ApiError)) return false;
  const off = err.code === 'metadata_off';
  if (!off && err.code !== 'not_mirror_mode') return false;
  qc.setQueryData<SystemStatus>(keys.system, (s) =>
    s
      ? {
          ...s,
          metadata: { ...s.metadata, enabled: off ? false : s.metadata.enabled, mirror: undefined },
        }
      : s,
  );
  return true;
}

/**
 * Follows the local metadata copy while it is busy (Health > System, Settings' status
 * line): polls only its status (GET /admin/meta/mirror) every 2 seconds, merges each
 * answer into the system status, and fetches the whole system status once when the
 * copy is no longer busy. A refusal that won't change by asking again (metadata turned
 * off elsewhere, no copy kept) stops the poll (null) and fetches the whole system
 * status once, which shows the state it left. `mirror` is the copy in use (activeMirror), undefined when
 * there is none.
 */
export function useMirrorPoll(mirror: MetaMirrorStatus | undefined) {
  const qc = useQueryClient();
  useQuery<MetaMirrorStatus | null>({
    queryKey: keys.metaMirror,
    queryFn: async () => {
      let m: MetaMirrorStatus;
      try {
        m = await api.metaMirror();
      } catch (err) {
        if (!dropGoneMirror(qc, err)) throw err;
        void qc.invalidateQueries({ queryKey: keys.system });
        return null;
      }
      mergeMirror(qc, m);
      if (!mirrorBusy(m)) void qc.invalidateQueries({ queryKey: keys.system });
      return m;
    },
    enabled: mirrorBusy(mirror),
    refetchInterval: (q) => (q.state.data === null ? false : 2000),
  });
}

/**
 * Asks the server to check for a newer copy of the metadata now. Its answer (the next
 * check due now) goes into the system status, which makes useMirrorPoll follow the
 * check. Throws the ApiError (metadata_off, not_mirror_mode) for the caller to show.
 */
export async function checkMetaMirror(qc: QueryClient): Promise<MetaMirrorStatus> {
  const mirror = await api.checkMetaMirror();
  mergeMirror(qc, mirror);
  return mirror;
}

/**
 * The backups, their state and any restore waiting; polled each second while one
 * is made. When a new outcome shows (a run ended, or one refused at once was
 * over before the answer that started it), the bell reads the feed again, so a
 * failure shows there at once (the server records it before the run ends).
 */
export function useBackups() {
  const qc = useQueryClient();
  const query = useQuery({
    queryKey: keys.backups,
    queryFn: api.backups,
    refetchInterval: (q) => (q.state.data?.status.running ? 1000 : false),
  });
  // When the newest attempt ended ('' for none yet); undefined until loaded.
  const lastAt = query.data ? (query.data.status.last?.at ?? '') : undefined;
  const seenLastAt = useRef<string | undefined>(undefined);
  useEffect(() => {
    if (lastAt === undefined) return;
    if (seenLastAt.current !== undefined && seenLastAt.current !== lastAt) {
      void qc.invalidateQueries({ queryKey: keys.events });
    }
    seenLastAt.current = lastAt;
  }, [lastAt, qc]);
  return query;
}

/** The notification destinations, with the event and destination kinds the server knows. */
export function useNotifyTargets() {
  return useQuery({ queryKey: keys.notifyTargets, queryFn: api.notifyTargets });
}

/**
 * The bell's feed: the newest events, checked each minute, and every few seconds
 * while the bell is open (server#383: a failure waited up to a minute there).
 */
export function useServerEvents(open = false) {
  return useQuery({
    queryKey: keys.events,
    queryFn: () => api.serverEvents({ limit: 20 }),
    staleTime: 30_000,
    refetchInterval: open ? 5_000 : 60_000,
  });
}

/**
 * Server > Events: the whole feed (90 days), newest first, a page at a time,
 * maybe one kind. No polling (it would refetch every page loaded); it refreshes
 * on focus, and the bell keeps checking for new events.
 */
export function useServerEventList(kind: ServerEventKind | undefined) {
  return useInfiniteQuery({
    queryKey: keys.eventList(kind),
    queryFn: ({ pageParam }) => api.serverEvents({ kind, before: pageParam, limit: 50 }),
    initialPageParam: undefined as number | undefined,
    getNextPageParam: (last) => last.next_before || undefined,
    placeholderData: keepPreviousData,
  });
}

/** The audit log, newest first, a page at a time (`fetchNextPage` for older ones). */
export function useAudit(filter: AuditFilter) {
  return useInfiniteQuery({
    queryKey: keys.audit(filter),
    queryFn: ({ pageParam }) => api.audit({ ...filter, before: pageParam, limit: 50 }),
    initialPageParam: undefined as number | undefined,
    getNextPageParam: (last) => last.next_before || undefined,
    placeholderData: keepPreviousData,
  });
}

/** The first-run settings and progress. saveSetup updates the state for this session. */
export function useSetup() {
  return useQuery({
    queryKey: keys.setup,
    queryFn: api.setup,
    staleTime: Infinity,
  });
}

/** Saves a change to the setup state (PUT /admin/setup) and puts the answer in the cache. */
export async function saveSetup(qc: QueryClient, patch: SetupPatch) {
  const state = await api.updateSetup(patch);
  // A setup read begun before the save may still hold the old
  // state: discard that reply before publishing the PUT's answer (exact: the
  // folder previews share the key's prefix).
  await qc.cancelQueries({ queryKey: keys.setup, exact: true });
  qc.setQueryData<SetupEnvelope>(keys.setup, (env) => (env ? { ...env, state } : env));
  return state;
}

/**
 * The signed-in admin chose their own password (the flow's account step, or
 * People's dialog on their own account): the setup envelope, which the flow
 * never reads again, stops saying they still have the one the server printed, and the
 * invites list loses the auth code printed beside it (the server ends it with
 * the printed password).
 */
export function notePasswordChosen(qc: QueryClient) {
  qc.setQueryData<SetupEnvelope>(keys.setup, (env) =>
    env ? { ...env, printed_password: false } : env,
  );
  void qc.invalidateQueries({ queryKey: keys.invites });
}

/** Whether the Overview's support card shows (it changes only by days, or an answer). */
export function useSupportStatus() {
  return useQuery({ queryKey: keys.support, queryFn: api.support, staleTime: 60 * 60_000 });
}

/** The update check's state (Overview's server card, About). */
export function useUpdateStatus() {
  return useQuery({ queryKey: keys.update, queryFn: api.updateStatus, staleTime: 10 * 60_000 });
}

/**
 * A cover thumbnail as a data: URL (null = the book has no art), batched with
 * every other cover asked for in the same moment (cover-batch.ts). With the
 * row's `version` (its cover_version) it is also kept across reloads in the
 * thumbnail cache (thumb-cache.ts), and a new version is a new query. Covers
 * rarely change: fresh for an hour (invalidateCover after an upload), but
 * dropped from memory five minutes after the last cover using it unmounts, so
 * scrolling a long grid doesn't hold every data: URL in memory.
 */
export function useCover(
  libraryId: number,
  path: string,
  size: ThumbSize = 320,
  enabled = true,
  version?: string,
) {
  return useQuery({
    queryKey: keys.thumb(libraryId, path, size, version),
    queryFn: ({ signal }) => loadThumb({ library_id: libraryId, path }, size, signal, version),
    enabled,
    staleTime: 60 * 60_000,
    gcTime: 5 * 60_000,
    retry: false,
  });
}

/** Refetches a book's cover everywhere it shows (every thumbnail size), kept ones too. */
export function invalidateCover(qc: QueryClient, libraryId: number, path: string) {
  void thumbCache()
    .forget(libraryId, path)
    .finally(() => qc.invalidateQueries({ queryKey: ['thumb', libraryId, path] }));
}

/**
 * Refetches what a new or removed custom cover touches: the art, the book page and
 * the book lists and counts (has_cover, custom_cover, the no_cover issue).
 */
export function invalidateBookCover(qc: QueryClient, ref: BookRef) {
  invalidateCover(qc, ref.library_id, ref.path);
  void qc.invalidateQueries({ queryKey: keys.book(ref.library_id, ref.path), exact: true });
  invalidateBooks(qc);
}

/**
 * Refetches what reads a library's books differently after they were re-read or
 * re-resolved (a scan, a new metadata source): the lists, pages, counts and
 * browse views.
 */
export function invalidateLibraryBooks(qc: QueryClient, libraryId: number) {
  for (const key of [
    keys.stats,
    keys.recentBooks(libraryId),
    keys.books,
    keys.browseLibrary(libraryId),
    keys.bookPages(libraryId),
  ]) {
    void qc.invalidateQueries({ queryKey: key });
  }
}

/**
 * After a library's metadata source changed: the server re-resolved every book,
 * and with their titles and authors the Health issues (duplicates are grouped by
 * them).
 */
export function invalidateAfterSourceChange(qc: QueryClient, libraryId: number) {
  invalidateLibraryBooks(qc, libraryId);
  void qc.invalidateQueries({ queryKey: keys.issues });
}

/** Whether a query key is one of these books' pages (or a match search on one). */
function bookPageOf(refs: BookRef[]) {
  const wanted = new Set(refs.map(refKey));
  return ([scope, kind, libraryId, path]: readonly unknown[]) =>
    scope === 'admin' &&
    kind === 'book' &&
    wanted.has(refKey({ library_id: libraryId as number, path: path as string }));
}

/** Refetches the pages of these books (what shares include them, say). */
export function invalidateBookPages(qc: QueryClient, refs: BookRef[]) {
  const isPage = bookPageOf(refs);
  void qc.invalidateQueries({ predicate: (q) => isPage(q.queryKey) });
}

/**
 * Refetches what a metadata edit touches: every book list, facet count and
 * aggregate, the edited books' pages, and the overview (titles in "listening").
 */
export function invalidateBooks(qc: QueryClient, edited: BookRef[] = []) {
  const isPage = bookPageOf(edited);
  void qc.invalidateQueries({
    predicate: ({ queryKey }) => {
      const [scope, kind] = queryKey;
      return (scope === 'admin' && (kind === 'books' || kind === 'stats')) || isPage(queryKey);
    },
  });
}

/**
 * Writes an edit's answer (the updated book page) into the cache: the book page,
 * and the edited row in place in every loaded list (so a long scrolled list
 * doesn't refetch page by page), then refetches what counts books (facets, the
 * people and series aggregates, the overview). The book's match searches are
 * marked stale.
 */
export function settleBookEdit(qc: QueryClient, detail: AdminBookDetail) {
  const book = detail.book;
  qc.setQueryData(keys.book(book.library_id, book.path), detail);
  // The book's match searches answered for the book as it was: its facts, and
  // the recorded match the default search lists as the current one (an Unlink
  // or another match accepted takes that back). Stale, so the dialog asks again
  // when it next opens, never while it closes on the edit.
  void qc.invalidateQueries({
    queryKey: keys.matches(book.library_id, book.path),
    refetchType: 'none',
  });
  const key = refKey(book);
  const patch = (page: AdminBookPage): AdminBookPage =>
    page.books?.some((b) => refKey(b) === key)
      ? { ...page, books: page.books.map((b): AdminBook => (refKey(b) === key ? book : b)) }
      : page;
  qc.setQueriesData<AdminBookPage | InfiniteData<AdminBookPage>>(
    { queryKey: keys.bookLists },
    (data) =>
      data && 'pages' in data ? { ...data, pages: data.pages.map(patch) } : data && patch(data),
  );
  void qc.invalidateQueries({
    predicate: ({ queryKey: [scope, kind, sub] }) =>
      scope === 'admin' && (kind === 'stats' || (kind === 'books' && sub !== 'list')),
  });
}

/**
 * Libraries with book counts, root availability and scan progress. Polled every
 * second while any library scans (wherever the scan was started: this page, the
 * palette, another admin) and every minute otherwise, so a share that drops or
 * comes back shows up without a reload.
 */
const librariesQuery = {
  queryKey: keys.libraries,
  queryFn: () => api.libraries().then((r) => r.libraries),
};

export function useLibraries() {
  return useQuery({
    ...librariesQuery,
    staleTime: 30_000,
    refetchInterval: (q) => (q.state.data?.some(scanActive) ? 1000 : 60_000),
  });
}

/** The book libraries, in their order (undefined until the libraries load). */
export function useBookLibraries(): AdminLibrary[] | undefined {
  const data = useLibraries().data;
  return useMemo(() => data?.filter(isBookLibrary), [data]);
}

/** The libraries whose folder can't be read right now. */
export function useOfflineLibraries() {
  return (useLibraries().data ?? []).filter((l) => !l.available);
}

/** Scans this console started, by library id, with when (see noteScanStarted). */
const startedScans = new Map<number, number>();

/** How long a started scan is still reported as finished (after that it's old news). */
const STARTED_SCAN_TTL_MS = 2 * 60_000;

/**
 * Records that this console started a scan of a library, then refetches the
 * list. The server reports the scan running before answering, but a small
 * library can finish before the list is fetched again, so the scan watcher
 * reports a started scan even if no poll ever saw it running.
 */
export function noteScanStarted(qc: QueryClient, libraryId: number) {
  startedScans.set(libraryId, Date.now());
  // A poll already in flight carries the state from before the scan: drop it.
  void qc.cancelQueries({ queryKey: keys.libraries });
  void qc.invalidateQueries({ queryKey: keys.libraries });
  void qc.invalidateQueries({ queryKey: keys.jobs });
}

/**
 * Saves how a folder of a library reads (`null`: automatic), which rescans the
 * library: notes that scan (noteScanStarted) and refetches the library's folder
 * listings, so the override shows on every screen at once; the books it makes
 * follow when the rescan ends (the scan watcher).
 */
export async function setFolderMode(
  qc: QueryClient,
  libraryId: number,
  path: string,
  mode: FolderMode | null,
) {
  await api.setFolderOverride(libraryId, path, mode);
  noteScanStarted(qc, libraryId);
  await qc.invalidateQueries({ queryKey: keys.browseLibrary(libraryId) });
}

type ScanListener = (library: AdminLibrary) => void;
const scanListeners = new Set<ScanListener>();

/**
 * Watches every library's scan, mounted once (the shell): when one ends (seen
 * running or queued, or started here, and now neither) it refetches what a scan
 * changes (the overview's counts, that library's newest books, folder
 * listings and book pages, every admin book list and aggregate, the scan
 * history, and the Health issues once nothing scans), then tells the screens
 * that asked (useScanFinished).
 */
export function useScanWatcher() {
  const qc = useQueryClient();
  // dataUpdatedAt, not just data: a refetch that changed nothing keeps the same
  // data object, and a scan started here may have been over by then.
  const { data: libraries, dataUpdatedAt } = useLibraries();
  const running = useRef(new Set<number>());
  useEffect(() => {
    if (!libraries) return;
    let ended = false;
    for (const l of libraries) {
      if (scanActive(l)) continue;
      const started = startedScans.get(l.id);
      const startedHere = started !== undefined && Date.now() - started < STARTED_SCAN_TTL_MS;
      if (started !== undefined) startedScans.delete(l.id);
      if (!running.current.has(l.id) && !startedHere) continue;
      invalidateLibraryBooks(qc, l.id);
      void qc.invalidateQueries({ queryKey: keys.scanRuns });
      ended = true;
      for (const fn of scanListeners) fn(l);
    }
    running.current = new Set(libraries.filter(scanActive).map((l) => l.id));
    // The issues are a whole-index computation: refresh them once the queue is
    // idle, not after each scan of a "rescan every library".
    if (ended && running.current.size === 0) void qc.invalidateQueries({ queryKey: keys.issues });
  }, [libraries, dataUpdatedAt, qc]);
}

/** Calls `onFinish` when a library's scan ends, while mounted (the scan watcher has refetched by then). */
export function useScanFinished(onFinish: ScanListener) {
  const latest = useRef(onFinish);
  useEffect(() => {
    latest.current = onFinish;
  });
  useEffect(() => {
    const fn: ScanListener = (l) => latest.current(l);
    scanListeners.add(fn);
    return () => {
      scanListeners.delete(fn);
    };
  }, []);
}

export function useRecentBooks(libraryId: number, limit: number) {
  return useQuery({
    queryKey: keys.recentBooks(libraryId),
    queryFn: () => api.recentBooks(libraryId, limit).then((r) => r.books ?? []),
    staleTime: 5 * 60_000,
  });
}

/** One folder of a library (the share and detection pickers). */
export function useBrowse(libraryId: number | undefined, path: string) {
  return useQuery({
    queryKey: keys.browse(libraryId ?? 0, path),
    queryFn: () => api.browse(libraryId!, path),
    enabled: libraryId !== undefined,
  });
}

/** One folder of the server's filesystem (the library-root picker). */
export function useDirs(path: string) {
  // No retries: a folder that didn't answer (a dead network mount) won't the
  // second time either, and each retry would leave another stuck read behind.
  return useQuery({ queryKey: keys.dirs(path), queryFn: () => api.dirs(path), retry: false });
}

/** How long the palette's aggregates stay fresh: it reopens often, and a search needn't refetch them. */
export const PALETTE_STALE_MS = 5 * 60_000;

/** Every account (the people list); `fetchQuery(usersQuery)` reads it fresh outside a component. */
export const usersQuery = queryOptions({
  queryKey: keys.users,
  queryFn: () => api.users().then((r) => r.users ?? []),
});

export function useUsers(enabled = true, staleTime?: number) {
  return useQuery({
    ...usersQuery,
    enabled,
    staleTime,
  });
}

export function useUser(id: number) {
  return useQuery({ queryKey: keys.user(id), queryFn: () => api.user(id) });
}

export function useInvites() {
  return useQuery({
    queryKey: keys.invites,
    queryFn: () => api.invites().then((r) => r.invites ?? []),
  });
}

export function useShares(enabled = true, staleTime?: number) {
  return useQuery({
    queryKey: keys.shares,
    queryFn: () => api.shares().then((r) => r.shares ?? []),
    enabled,
    staleTime,
  });
}

/**
 * The admin book list, a keyset page at a time (`fetchNextPage` for more). The
 * previous result stays on screen while a new filter loads, so the grid doesn't
 * flash empty on every keystroke.
 */
export function useAdminBooks(
  params: Omit<BookListParams, 'cursor'>,
  enabled = true,
  /** How soon the loaded pages are read again, from their books (false: not at all). */
  pollMs?: (books: AdminBook[]) => number | false,
) {
  return useInfiniteQuery({
    queryKey: keys.bookList(params),
    queryFn: ({ pageParam }) => api.adminBooks({ ...params, cursor: pageParam }),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next_cursor || undefined,
    placeholderData: keepPreviousData,
    enabled,
    refetchInterval: pollMs
      ? (q) => pollMs(q.state.data?.pages.flatMap((p) => p.books ?? []) ?? [])
      : false,
  });
}

/** One page of the admin book list (a shelf, a palette search): no paging. */
export function useAdminBookPage(params: BookListParams, enabled = true) {
  return useQuery({
    queryKey: keys.bookList(params),
    queryFn: () => api.adminBooks(params),
    enabled,
  });
}

export function useBookFacets(filter: BookFilter) {
  return useQuery({
    queryKey: keys.bookFacets(filter),
    queryFn: () => api.bookFacets(filter),
    placeholderData: keepPreviousData,
  });
}

/**
 * How many books match a filter, when only the number shows (no facet is
 * counted). It shows the last filter's count while a new one loads
 * (`isPlaceholderData`).
 */
export function useBookCount(filter: BookFilter, enabled = true) {
  return useQuery({
    queryKey: keys.bookCount(filter),
    queryFn: () => api.bookCount(filter),
    placeholderData: keepPreviousData,
    enabled,
  });
}

/** A deleted library can still be selected from a cached library list. Refresh
 * that list before surfacing the error, so its screens can switch to All. */
async function libraryAggregate<T>(qc: QueryClient, id: number | undefined, read: Promise<T>) {
  try {
    return await read;
  } catch (error) {
    if (id !== undefined && error instanceof ApiError && error.status === 404) {
      await qc.invalidateQueries({ queryKey: keys.libraries });
    }
    throw error;
  }
}

/** The authors or narrators of one library (or all), with merge suggestions. */
export function usePeople(
  field: PersonField,
  libraryId?: number,
  enabled = true,
  staleTime?: number,
) {
  return useQuery({
    queryKey: keys.people(field, libraryId),
    queryFn: ({ client }) => libraryAggregate(client, libraryId, api.people(field, libraryId)),
    enabled,
    staleTime,
  });
}

/**
 * The community portraits of the people in the admin's books, indexed by name
 * and role, while the server offers them (capability person_portraits); no
 * request at all while it doesn't. Fresh for an hour, and revalidated (an ETag)
 * after a book edit or merge. An index already held is not used once the
 * capability goes false (metadata switched off): no portrait shows then, and
 * none is asked for. With `ask` false it only reads an index another screen
 * has loaded.
 */
export function usePortraitIndex(ask = true): PortraitIndex | undefined {
  const on = useServerInfo().data?.capabilities.person_portraits === true;
  const index = useQuery({
    queryKey: keys.personPortraits,
    queryFn: async () => indexPortraits(await api.personPortraits()),
    enabled: on && ask,
    staleTime: 60 * 60_000,
  }).data;
  return on ? index : undefined;
}

/** A credited name in one role: who a profile or a portrait is looked up for. */
export interface CreditedPerson {
  name: string;
  role: PersonField;
}

/**
 * A credited person's description and portraits, while the server offers them
 * (capability person_descriptions): `profile` is null when the community has
 * neither, undefined while not known (`pending`, or the look failed). `pending`
 * is the wait for the first answer alone: a look that failed is asked again on a
 * focus or after a book edit, and what already shows doesn't wait for that. Fresh
 * for an hour and asked again after a book edit, like the portraits; a failure is
 * not retried in place, as nothing on the page depends on it. A profile already
 * held is not used once the capability goes false.
 */
export function usePersonProfile(person: CreditedPerson | undefined): {
  on: boolean;
  profile: PersonProfile | null | undefined;
  pending: boolean;
} {
  const server = useServerInfo();
  const on = server.data?.capabilities.person_descriptions === true;
  const { name, role } = person ?? { name: '', role: 'author' };
  const q = useQuery({
    queryKey: keys.personProfile(role, name),
    queryFn: () =>
      api.personProfile(name, role).catch((err: unknown) => {
        if (err instanceof ApiError && err.status === 404) return null;
        throw err;
      }),
    enabled: on && !!person,
    retry: false,
    staleTime: 60 * 60_000,
  });
  return {
    on,
    profile: on && person ? q.data : undefined,
    // Not isPending: a failed look asked again is pending a second time.
    pending: !!person && !(on ? q.isFetched : server.isFetched),
  };
}

/**
 * A person's portrait as a data: URL at `size`: the first of their styles
 * (painted, engraved, flat) from choice `from` on that loads, or null when none
 * can be had (firstPortrait: a look that failed only for now is an error, asked
 * again on the next mount or focus). Only while `enabled` (the circle is near
 * the viewport). Like covers, fresh for an hour, given up when the last circle
 * asking unmounts, and out of memory five minutes after; the browser's cache
 * keeps the image itself.
 */
export function usePortrait(p: PortraitSet, size: ThumbSize, from: number, enabled: boolean) {
  return useQuery({
    queryKey: keys.portrait(p.person_id, size, portraitVersions(p), from),
    queryFn: ({ signal }) =>
      firstPortrait(
        portraitChoices(p),
        from,
        (c) => api.portrait(p.person_id, c.style, size, c.v, signal),
        signal,
      ),
    enabled,
    staleTime: 60 * 60_000,
    gcTime: 5 * 60_000,
    retry: false,
  });
}

export function useSeries(libraryId?: number, enabled = true, staleTime?: number) {
  return useQuery({
    queryKey: keys.series(libraryId),
    queryFn: ({ client }) =>
      libraryAggregate(client, libraryId, api.series(libraryId)).then((r) => r.series ?? []),
    enabled,
    staleTime,
  });
}

/** The Health page's categories, offline libraries and last check. */
export function useIssues() {
  return useQuery({ queryKey: keys.issueSummary, queryFn: api.issues, staleTime: 30_000 });
}

/** How many duplicate groups a page of the Health list loads. */
export const DUPLICATES_PAGE = 50;

/**
 * Groups of copies of one book, a page at a time (`fetchNextPage` for more): the
 * open ones, or with `ignored` the ignored ones.
 */
export function useDuplicates(ignored: boolean, across = false, enabled = true) {
  return useInfiniteQuery({
    queryKey: keys.duplicates(ignored, across),
    enabled,
    queryFn: ({ pageParam }) =>
      api.duplicates({
        ignored: ignored || undefined,
        across,
        limit: DUPLICATES_PAGE,
        cursor: pageParam,
      }),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next_cursor || undefined,
  });
}

/** Series spelled several ways: the open ones, or with `ignored` those with an ignored book. */
export function useSeriesSpellings(ignored: boolean) {
  return useQuery({
    queryKey: keys.seriesSpellings(ignored),
    queryFn: () =>
      api.seriesSpellings({ ignored: ignored || undefined }).then((r) => r.groups ?? []),
  });
}

/**
 * Refetches what an ignore, an un-ignore or a re-read changes: the Health summary
 * and duplicates, and the issue-filtered book lists (nothing else lists by issue).
 */
export function invalidateIssues(qc: QueryClient) {
  void qc.invalidateQueries({ queryKey: keys.issues });
  void qc.invalidateQueries({
    queryKey: keys.bookLists,
    predicate: ({ queryKey }) => !!(queryKey[3] as BookListParams | undefined)?.issue,
  });
}

/**
 * Refetches what writing or clearing community matches changes, across many books
 * at once: every book list and page, the Health issues ("Not matched"), and the
 * covers.
 */
export function invalidateMatches(qc: QueryClient) {
  invalidateBooks(qc);
  invalidateIssues(qc);
  void qc.invalidateQueries({ queryKey: keys.allBookPages });
  void qc.invalidateQueries({ queryKey: keys.thumbs });
}

/**
 * Reads a book's files again now (POST .../book/rescan) and writes the fresh page
 * everywhere it shows and its cover, then refetches the Health issues (a book the
 * re-read fixed leaves its issue lists) unless `refreshIssues` is false (a batch
 * refreshes once at the end). Returns the page, or null when the server was still
 * reading at its answer (the read goes on and is saved: the book's next look shows it).
 */
export async function rescanBook(
  qc: QueryClient,
  ref: BookRef,
  refreshIssues = true,
): Promise<AdminBookDetail | null> {
  try {
    const fresh = await api.rescanBook(ref.library_id, ref.path);
    if (fresh) {
      settleBookEdit(qc, fresh);
      invalidateCover(qc, ref.library_id, ref.path);
    }
    return fresh;
  } finally {
    // A failed re-read can record a read problem in Health.
    if (refreshIssues) invalidateIssues(qc);
  }
}

/**
 * Each library's root folder by id, stable while the roots don't change (the
 * library list itself changes every second during a scan).
 */
export function useLibraryRoots(): Record<number, string> {
  return (
    useQuery({
      ...librariesQuery,
      staleTime: 30_000,
      select: (libs) => Object.fromEntries(libs.map((l) => [l.id, l.root])),
    }).data ?? NONE_BY_ID
  );
}
const NONE_BY_ID: Record<number, string> = {};

/** Each library's name by id, stable while the names don't change (as useLibraryRoots). */
export function useLibraryNames(): Record<number, string> {
  return (
    useQuery({
      ...librariesQuery,
      staleTime: 30_000,
      select: (libs) => Object.fromEntries(libs.map((l) => [l.id, l.name])),
    }).data ?? NONE_BY_ID
  );
}

/**
 * The running scan, the queue and the schedules: polled every second while
 * anything runs or waits, every 15 seconds otherwise.
 */
export function useJobs() {
  return useQuery({
    queryKey: keys.jobs,
    queryFn: api.jobs,
    refetchInterval: (q) =>
      q.state.data && (q.state.data.running || q.state.data.queued.length) ? 1000 : 15_000,
  });
}

/** Whether a bulk match run is still working. */
export function matchRunActive(r: MatchRun | undefined): boolean {
  return r?.status === 'matching' || r?.status === 'applying';
}

/** How often an idle Health page asks for the runs (a run started elsewhere, through the API, shows). */
export const MATCH_RUNS_IDLE_MS = 15_000;

/**
 * Bulk match runs, newest first. While one works (the server runs one at a
 * time) it alone is asked for each second (GET /admin/match-runs/{id}) and
 * patched into the list; the whole list is read again once it stops (or is
 * gone), and every 15 s while none works, so a run started through the API
 * shows on an open card. A server that reports automatic matching status is
 * also asked for the list every 15 s during a manual run, since new books
 * can start waiting while that run works.
 */
export function useMatchRuns(enabled = true) {
  const qc = useQueryClient();
  const lastListAt = useRef(0);
  return useQuery({
    queryKey: keys.matchRuns,
    enabled,
    queryFn: async () => {
      const list = qc.getQueryData<MatchRunList>(keys.matchRuns);
      const working = list?.runs.find(matchRunActive);
      const checkQueue =
        list?.auto_match && !working?.auto && Date.now() - lastListAt.current >= MATCH_RUNS_IDLE_MS;
      if (list && working && !checkQueue) {
        const run = await api.matchRun(working.id).catch(() => undefined);
        if (run && matchRunActive(run)) {
          return { ...list, runs: list.runs.map((r) => (r.id === run.id ? run : r)) };
        }
      }
      const next = await api.matchRuns();
      lastListAt.current = Date.now();
      // A small apply can finish between polls, including one on an older review.
      // Refresh the books and issue count even when a different run is on the card.
      if (
        list &&
        next.runs.some((r) => {
          if (!r.apply_done || matchRunActive(r)) return false;
          const previous = list.runs.find((p) => p.id === r.id);
          return (
            r.status !== previous?.status ||
            r.apply_done !== previous.apply_done ||
            r.applied_at !== previous.applied_at
          );
        })
      )
        invalidateMatches(qc);
      return next;
    },
    refetchInterval: (q) => (q.state.data?.runs.some(matchRunActive) ? 1000 : MATCH_RUNS_IDLE_MS),
  });
}

/**
 * How many books an apply of these picks takes (POST /admin/match-runs/{id}/preview).
 * A new pick keeps the last count on show while it is asked again (the review's
 * Apply waits for the answer: isFetching). Refused while another run is working
 * (409 match_run_busy, as the apply would be): asked again every few seconds
 * until it counts.
 */
export function useMatchRunPreview(id: number, picks: MatchApplyRequest, enabled: boolean) {
  return useQuery({
    queryKey: [...keys.matchRuns, id, 'preview', picks],
    queryFn: () => api.previewMatchRun(id, picks),
    enabled,
    retry: false,
    placeholderData: keepPreviousData,
    refetchInterval: (q) => (matchRunBusy(q.state.error) ? MATCH_RUN_BUSY_POLL_MS : false),
  });
}

/** How often a review's count refused as busy is asked again. */
const MATCH_RUN_BUSY_POLL_MS = 3000;

/** Whether err is the server's refusal while a match run is working (409 match_run_busy). */
export function matchRunBusy(err: unknown): boolean {
  return err instanceof ApiError && err.code === 'match_run_busy';
}

/** One outcome's books of a match run, a page at a time (the review). */
export function useMatchRunItems(id: number, outcome: MatchOutcome) {
  return useInfiniteQuery({
    queryKey: keys.matchRunItems(id, outcome),
    queryFn: ({ pageParam }) => api.matchRunItems(id, { outcome, after: pageParam, limit: 50 }),
    initialPageParam: undefined as number | undefined,
    getNextPageParam: (last) => last.next_after || undefined,
  });
}

/**
 * Every page of one outcome's books, read in the background at the server's
 * largest page (a refresh review's check of which books would change). Its own
 * query, under the shown list's key (a match by hand reads both again), so the
 * shown list keeps its pages and a window focus doesn't read every page again.
 */
export function useAllMatchRunItems(id: number, outcome: MatchOutcome, enabled: boolean) {
  return useInfiniteQuery({
    queryKey: [...keys.matchRunItems(id, outcome), 'all'],
    enabled,
    queryFn: ({ pageParam }) => api.matchRunItems(id, { outcome, after: pageParam, limit: 200 }),
    initialPageParam: undefined as number | undefined,
    getNextPageParam: (last) => last.next_after || undefined,
    refetchOnWindowFocus: false,
  });
}

/** Scan history, newest first, a page at a time (`fetchNextPage` for older runs). */
export function useScanRuns(libraryId = 0) {
  return useInfiniteQuery({
    queryKey: keys.scanRunList(libraryId),
    queryFn: ({ pageParam }) =>
      api.scanRuns({ library_id: libraryId || undefined, before: pageParam, limit: 30 }),
    initialPageParam: undefined as number | undefined,
    getNextPageParam: (last) => last.next_before,
  });
}

/** One recorded scan with its log (mounted when its log is opened). */
export function useScanRun(id: number) {
  return useQuery({ queryKey: keys.scanRun(id), queryFn: () => api.scanRun(id) });
}

/** The book page: fields with provenance, chapters, files, listeners, shares. */
export function useAdminBook(libraryId: number, path: string) {
  return useQuery({
    queryKey: keys.book(libraryId, path),
    queryFn: () => api.adminBook(libraryId, path),
    // A community chapter check runs in the background: follow it to the end.
    refetchInterval: (q) => (q.state.data?.community_checking ? CHECK_POLL_MS : false),
  });
}

/** How often a book page asks again while its community chapters are being checked. */
const CHECK_POLL_MS = 3000;

/** How old the editor's media token may be before a newly opened editor asks for another (it works for four hours). */
const MEDIA_TOKEN_FRESH_MS = 2 * 60 * 60 * 1000;

/**
 * A token the chapter editor's <audio> streams the book's files with. It works for
 * four hours and is kept while the editor is open (a new one would reload the audio
 * mid-scrub, so neither the window's focus nor a reconnect asks again), then
 * dropped five minutes after; an editor opened on one two hours old asks for
 * another. A failed mint isn't retried (the player says so); audio that fails to
 * load mints again once (the token may have run out or been capped away).
 */
export function useBookMediaToken(libraryId: number, path: string) {
  return useQuery({
    queryKey: keys.mediaToken(libraryId, path),
    queryFn: () => api.bookMediaToken(libraryId, path).then((r) => r.token),
    staleTime: MEDIA_TOKEN_FRESH_MS,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    retry: false,
  });
}

/**
 * Community works a book might be. Searched only when asked (the match dialog is
 * open); a failed search is not retried (metaserve down answers 502).
 */
export function useMatchCandidates(libraryId: number, path: string, by: MatchBy, enabled: boolean) {
  // The key and the request share one cleaning, so equal searches share a cache entry.
  const clean = compact(by);
  return useQuery({
    queryKey: keys.match(libraryId, path, clean),
    queryFn: () => api.matchBook(libraryId, path, clean).then((r) => r.candidates ?? []),
    enabled,
    retry: false,
    staleTime: 5 * 60_000,
  });
}

/**
 * The server's plan for matching the book to a work and recording (GET
 * /admin/books/match-proposal): what each field would become, what is ticked to
 * begin with, and the series laid out for either choice of main series. Planned
 * against the book as it is now, so a closed dialog's answer is never kept
 * (gcTime 0) and no answer stays fresh (no staleTime): a dialog opened again, or
 * its window focused again after an edit in another tab, asks afresh rather than
 * showing a plan for the book as it was. Its `basis` goes back with Accept, which
 * the server refuses for a book changed since (server#607).
 */
export function useMatchProposal(
  libraryId: number,
  path: string,
  by: MatchBy,
  work = '',
  recording = '',
) {
  const clean = compact(by);
  return useQuery({
    queryKey: [...keys.match(libraryId, path, clean), 'proposal', work, recording],
    queryFn: () => api.matchProposal(libraryId, path, work, recording, clean),
    enabled: !!work,
    retry: false,
    gcTime: 0,
  });
}

/**
 * A community cover image (a match candidate's cover_url) as a thumbnail data:
 * URL the server fetched (null = it couldn't), batched with every other cover
 * asked for in the same moment (cover-batch.ts). Keyed by URL, so the candidate
 * list and the compare step share one answer. Not retried: the dialog shows a
 * generated cover instead.
 */
export function useCommunityCover(url: string, size: ThumbSize = 160) {
  return useQuery({
    queryKey: keys.communityCover(url, size),
    queryFn: ({ signal }) => loadCommunityCover(url, size, signal),
    enabled: !!url,
    retry: false,
    staleTime: 60 * 60_000,
  });
}

/**
 * What useCommunityCover already holds for a URL: its thumbnail, null when the
 * server couldn't fetch it, undefined before it has answered.
 */
export function cachedCommunityCover(
  qc: QueryClient,
  url: string,
  size: ThumbSize = 160,
): string | null | undefined {
  return qc.getQueryData<string | null>(keys.communityCover(url, size));
}

/**
 * A book's community metadata (its series rails, characters and recaps). The
 * server caches it for a day; here it is kept for an hour, and asked again
 * when the book's ASIN or ISBN changes (a new match is a new work).
 */
export function useBookMeta(book: BookIdentity | undefined, enabled: boolean) {
  const b = book ?? { library_id: 0, path: '', asin: '', isbn: '' };
  return useQuery({
    queryKey: keys.bookMetaOf(b),
    queryFn: () => api.bookMeta(b.library_id, b.path),
    enabled: enabled && book !== undefined,
    retry: false,
    staleTime: 60 * 60_000,
  });
}

/**
 * How soon a book whose work may have failed to resolve is asked about again:
 * the server holds a failed lookup this long anyway (meta errorTTL).
 */
export const WORKS_RETRY_MS = 2 * 60_000;

/**
 * One book's community work (POST /admin/books/works, batched with every book
 * asked about in the same moment: work-batch.ts). A final answer is kept for the
 * session, so a resolved book is never sent again; one that may have failed is
 * asked again no sooner than WORKS_RETRY_MS (a remount or a window focus).
 */
export const bookWorkQuery = (b: AdminBook) =>
  queryOptions({
    queryKey: keys.bookWork(b),
    // The book's refKey rides along so the card's combine can key the answers.
    queryFn: async ({ signal }) => ({ key: refKey(b), ...(await loadWork(refOf(b), signal)) }),
    staleTime: (q) => (q.state.data?.final === false ? WORKS_RETRY_MS : Infinity),
    gcTime: Infinity,
    retry: false,
  });

/** The resolved work ids by refKey, and whether any book is still being asked about. */
function combineWorks(results: UseQueryResult<WorkAnswer & { key: string }>[]) {
  const ids = new Map<string, string>();
  for (const r of results) {
    if (r.data?.id) ids.set(r.data.key, r.data.id);
  }
  return { ids, pending: results.some((r) => r.isPending) };
}

/**
 * Which community work each book is, as work ids by refKey: the Series cards
 * place owned books on a rail by them. Books that didn't resolve are absent.
 */
export function useBookWorks(books: AdminBook[]) {
  return useQueries({ queries: books.map(bookWorkQuery), combine: combineWorks });
}

/**
 * Who is listening now, polled (players save every few seconds while they play):
 * every 10 seconds where the live list is the point, less often where it's a badge.
 */
export function useLiveSessions(interval = 10_000) {
  return useQuery({
    queryKey: keys.liveSessions,
    queryFn: () => api.liveSessions().then((r) => r.sessions),
    refetchInterval: interval,
  });
}

/**
 * The Activity page for a period: computed by the server on request, so a period
 * already seen stays fresh for a minute. With `keepPrevious`, the previous period
 * stays on screen while the next loads (the period picker).
 */
export function useActivity(range: string, keepPrevious = false) {
  return useQuery({
    queryKey: keys.activity(range),
    queryFn: () => api.activity(range),
    staleTime: 60_000,
    placeholderData: keepPrevious ? keepPreviousData : undefined,
  });
}

/** A period's listening alone (Year in listening): Activity without its library and progress steps. */
export function useListeningActivity(range: string) {
  return useQuery({
    queryKey: keys.listeningActivity(range),
    queryFn: () => api.listeningActivity(range),
    staleTime: 60_000,
  });
}

/** Listening per day over a period, of everyone (no id) or one person: no other stats. */
export function useListeningDays(range: string, userId = 0, enabled = true) {
  return useQuery({
    queryKey: keys.listeningDays(range, userId),
    queryFn: () => api.listeningDays(range, userId || undefined),
    staleTime: 60_000,
    enabled,
  });
}

/** Sessions newest first, `limit` at a time (`fetchNextPage` for older ones). */
export function useSessions(filter: SessionFilter, limit = 50) {
  return useInfiniteQuery({
    queryKey: keys.sessionList(filter, limit),
    queryFn: ({ pageParam }) => api.sessions({ ...filter, ...pageParam, limit }),
    initialPageParam: undefined as SessionCursor | undefined,
    // The last session's start rides along (before_at), so the next page continues
    // in place even if that session is gone by then (an undone import, a roll-up).
    getNextPageParam: (last): SessionCursor | undefined =>
      last.next_before == null
        ? undefined
        : { before: last.next_before, before_at: last.sessions.at(-1)?.started_at },
  });
}

/** Signed-in devices and API keys: one person's, or everyone's (no id). */
export function useDevices(userId?: number) {
  return useQuery({
    queryKey: userId ? keys.userDevices(userId) : keys.devices,
    queryFn: () => api.devices(userId).then((r) => r.devices),
  });
}

/** Every book a person has progress on, with start and finish dates. */
export function useUserProgress(userId: number) {
  return useQuery({
    queryKey: keys.userProgress(userId),
    queryFn: () => api.userProgress(userId).then((r) => r.progress),
  });
}

/**
 * Refetches what a progress edit changes: the person's progress and page, the
 * book's page (its listeners), the overview's listening feed and the Activity
 * stats (finished counts, the funnel).
 */
export function invalidateProgress(qc: QueryClient, userId: number, ref: BookRef) {
  for (const key of [
    keys.userProgress(userId),
    keys.book(ref.library_id, ref.path),
    keys.stats,
    keys.activityAll,
  ]) {
    void qc.invalidateQueries({ queryKey: key });
  }
}

/** Refetches what signing a device out changes: the device lists and who is live. */
export function invalidateDevices(qc: QueryClient) {
  void qc.invalidateQueries({ queryKey: keys.devices });
  void qc.invalidateQueries({ queryKey: keys.sessions });
}

/** The import statuses with work under way: polled until they settle. */
export function importBusy(imp: Pick<Import, 'status'> | undefined): boolean {
  return imp?.status === 'fetching' || imp?.status === 'applying';
}

/** How often a list with an import being fetched or applied is asked about. */
export const IMPORT_POLL_MS = 1500;

/**
 * Every import, or one person's (`userId`), newest first. Polled while any of
 * them is being fetched or applied: one request however many there are.
 */
export function useImports(userId = 0) {
  return useQuery({
    queryKey: keys.importList(userId),
    queryFn: () => api.imports(userId || undefined).then((r) => r.imports ?? []),
    refetchInterval: (q) => (q.state.data?.some(importBusy) ? IMPORT_POLL_MS : false),
  });
}

/** One import with its unmatched books (asked for only while `enabled`). */
export function useImportDetail(id: number, enabled = true) {
  return useQuery({
    queryKey: keys.importDetail(id),
    queryFn: () => api.importDetail(id),
    enabled,
  });
}

/**
 * Shows an import's new state (an apply's or a cutoff change's answer) in every
 * list holding it at once, until the lists are refetched.
 */
export function setImportRow(qc: QueryClient, imp: Import) {
  qc.setQueriesData<Import[]>({ queryKey: keys.importLists }, (old) =>
    old?.map((o) =>
      o.id === imp.id
        ? {
            ...o,
            status: imp.status,
            cutoff: imp.cutoff,
            cutoff_utc_offset: imp.cutoff_utc_offset,
            applied_at: imp.applied_at,
            summary: imp.summary,
          }
        : o,
    ),
  );
}

/**
 * Refetches what applying or undoing an import changes: the import lists and
 * that import, the person's progress and page, every book page (listeners),
 * sessions, the overview and the Activity stats.
 */
export function invalidateImported(qc: QueryClient, imp: Pick<Import, 'id' | 'user_id'>) {
  for (const key of [
    keys.importLists,
    keys.importDetail(imp.id),
    keys.user(imp.user_id),
    keys.allBookPages,
    keys.sessions,
    keys.stats,
    keys.activityAll,
  ]) {
    void qc.invalidateQueries({ queryKey: key });
  }
}
