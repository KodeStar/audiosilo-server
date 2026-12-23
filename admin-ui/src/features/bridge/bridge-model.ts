import type { ComponentProps } from 'react';
import { ApiError } from '@/api/client';
import type { BridgeJob, BridgeJobState, BridgeMapping, BridgeStatus } from '@/api/types';
import type { StatusTone } from '@/components/status-text';
import type { Badge } from '@/components/ui/badge';
import { isLoopbackUrl } from '@/features/setup/setup-model';
import { formatNumber, type Translate } from '@/lib/format';
import { absoluteBaseName } from '@/lib/paths';
import type { Phrase } from '@/lib/phrase';

// Settings > Bridge: the small rules the page shows the Bridge and its jobs by
// (internal/bridge, handlers_bridge.go). Pure: no React, no i18n instance; the
// page passes the keys these return to t(), or passes t in.

/**
 * `value` when it is one of `known`'s own keys (so a later value, or one like
 * `constructor`, is none), else undefined.
 */
export function knownKey<K extends string>(
  known: Readonly<Record<K, string>>,
  value: string | undefined,
): K | undefined {
  return value !== undefined && Object.hasOwn(known, value) ? (value as K) : undefined;
}

/** i18next's t as far as these rules use it. */

/** Every job state, in the order the filter lists them. */
export const BRIDGE_JOB_STATES = [
  'queued',
  'claimed',
  'running',
  'needs_attention',
  'done',
  'failed',
  'cancelled',
] as const satisfies readonly BridgeJobState[];

/** Phase 0's proof job: the Bridge checks a library (or a book) through its mapping. */
export const KIND_VERIFY = 'bridge.verify';

/**
 * Every job kind the jobs list can be narrowed to, in the order the filter
 * lists them (internal/bridge's kinds; each has a `bridge.kind.<kind>` name).
 */
export const BRIDGE_JOB_KINDS = [
  KIND_VERIFY,
  'sidecars.generate',
  'sidecars.describe',
  'chapters.detect',
  'readalong.align',
  'sidecars.contribute',
  'meta.correct',
  'podcast.subscribe',
  'podcast.poll',
  'podcast.fetch',
  'podcast.retain',
  'audible.poll',
  'audible.import',
  'audible.sync',
  'librivox.fetch',
] as const;

/** The longest hold bridge.verify takes (bridge.verifyParams). */
export const MAX_HOLD_SECONDS = 600;

/** A job kind's name (`bridge.kind.<kind>`), or its code when this console has none. */
export function kindName(t: Translate, kind: string): string {
  return t(`bridge.kind.${kind}`, { defaultValue: kind });
}

/** A state the Bridge can still move a job on from (bridge.IsOpen). */
export function isOpen(state: BridgeJobState): boolean {
  return (
    state === 'queued' || state === 'claimed' || state === 'running' || state === 'needs_attention'
  );
}

/** What can be done to a job, and whether a cancel is waiting on the Bridge. */
export function jobActions(job: Pick<BridgeJob, 'state' | 'cancel_requested'>): {
  cancel: boolean;
  cancelling: boolean;
} {
  // A claimed or running job stops at the Bridge's next report; until then it
  // is "cancelling" and asking again would change nothing.
  const cancelling = job.cancel_requested && (job.state === 'claimed' || job.state === 'running');
  return { cancel: isOpen(job.state) && !cancelling, cancelling };
}

type BadgeTone = ComponentProps<typeof Badge>['variant'];

/** A job's state badge: its i18n key and tone ("cancelling" over a running state). */
export function stateLook(job: Pick<BridgeJob, 'state' | 'cancel_requested'>): {
  key: string;
  tone: BadgeTone;
} {
  if (jobActions(job).cancelling) return { key: 'bridge.state.cancelling', tone: 'warning' };
  const tones: Record<BridgeJobState, BadgeTone> = {
    queued: 'secondary',
    claimed: 'info',
    running: 'info',
    needs_attention: 'warning',
    done: 'success',
    failed: 'destructive',
    cancelled: 'outline',
  };
  return { key: `bridge.state.${job.state}`, tone: tones[job.state] ?? 'secondary' };
}

/** How often the job list asks again: every few seconds while any job is open. */
export const JOBS_POLL_OPEN_MS = 3000;
export const JOBS_POLL_IDLE_MS = 30_000;

export function jobsPollMs(jobs: readonly Pick<BridgeJob, 'state'>[]): number {
  return jobs.some((j) => isOpen(j.state)) ? JOBS_POLL_OPEN_MS : JOBS_POLL_IDLE_MS;
}

/** How often the status asks again: every few seconds while a pairing code waits. */
export const STATUS_POLL_PAIRING_MS = 3000;
export const STATUS_POLL_MS = 15_000;

export function statusPollMs(status: Pick<BridgeStatus, 'pairing'> | undefined): number {
  return status?.pairing ? STATUS_POLL_PAIRING_MS : STATUS_POLL_MS;
}

/**
 * Whether a Bridge took the code this page made: paired now, and paired at
 * another moment than when the code was made (an expired code leaves the old
 * pairing as it was; a new Bridge's exchange stamps a new one).
 */
export function codeExchanged(
  pairedAtBefore: string | undefined,
  status: Pick<BridgeStatus, 'paired' | 'paired_at'> | undefined,
): boolean {
  return Boolean(status?.paired && status.paired_at && status.paired_at !== pairedAtBefore);
}

/** Whole seconds left until `expiresAt` (0 once past or unreadable). */
export function secondsLeft(expiresAt: string, now: number): number {
  const at = Date.parse(expiresAt);
  if (Number.isNaN(at)) return 0;
  return Math.max(0, Math.ceil((at - now) / 1000));
}

/** Whether the paired Bridge is heard from now, has gone quiet, or hasn't reported yet. */
type Presence = 'online' | 'offline' | 'waiting';

export function presence(status: Pick<BridgeStatus, 'online' | 'heartbeat_at'>): Presence {
  if (status.online) return 'online';
  return status.heartbeat_at ? 'offline' : 'waiting';
}

export const PRESENCE_TONE: Record<Presence, StatusTone> = {
  online: 'ok',
  offline: 'bad',
  waiting: 'off',
};

/** How a library's mapping reads at a glance. */
type MappingState = 'ready' | 'readOnly' | 'notMapped' | 'unknown';

export function mappingState(m: BridgeMapping | null): MappingState {
  if (!m) return 'unknown';
  if (!m.mapped) return 'notMapped';
  return m.writable ? 'ready' : 'readOnly';
}

export const MAPPING_TONE: Record<MappingState, StatusTone> = {
  ready: 'ok',
  readOnly: 'warn',
  notMapped: 'bad',
  unknown: 'off',
};

/**
 * A link to the Bridge's own page, only for an absolute http(s) URL (the server
 * checks the same; a page link is never a javascript: or data: URL).
 */
export function safeHttpUrl(url: string | undefined): string | undefined {
  if (!url) return undefined;
  try {
    const u = new URL(url);
    return (u.protocol === 'http:' || u.protocol === 'https:') && u.host ? u.href : undefined;
  } catch {
    return undefined;
  }
}

/** A tab of the Bridge's page (`<ui_url>#/<tab>`), only for an http(s) ui_url. */
export function bridgeTabLink(uiUrl: string | undefined, tab: string): string | undefined {
  const base = safeHttpUrl(uiUrl);
  if (!base) return undefined;
  const u = new URL(base);
  u.hash = `/${tab}`;
  return u.href;
}

/** A finite number from an opaque progress or result, else undefined. */
export const num = (v: unknown): number | undefined =>
  typeof v === 'number' && Number.isFinite(v) ? v : undefined;
/** A non-blank string from an opaque progress or result (trimmed), else undefined. */
export const text = (v: unknown): string | undefined =>
  typeof v === 'string' && v.trim() ? v.trim() : undefined;

/**
 * A failed job's known failure code, one rule for every kind that names one
 * (Audible's, LibriVox's): its result's `code`, else a code its error is or
 * starts with ("exists: ..."). Undefined for a code not in `codes`, whose
 * error the console shows as the Bridge wrote it.
 */
export function failureCode<C extends string>(
  job: { result?: Record<string, unknown> | null; error?: string },
  codes: readonly C[],
): C | undefined {
  const own = text(job.result?.code);
  if (own) return codes.find((c) => c === own);
  const err = job.error ?? '';
  return codes.find((c) => err === c || err.startsWith(`${c}:`));
}

/** How often a tracked job (useTrackedJob) is asked again: every few seconds while it is open. */
export function jobPollMs(job: Pick<BridgeJob, 'state'> | undefined): number | false {
  return job && isOpen(job.state) ? JOBS_POLL_OPEN_MS : false;
}

/**
 * Whether a tracked job's read failed because the job is gone (deleted with
 * its library): it is followed no more, and never asked for again.
 */
export function jobGone(err: unknown): boolean {
  return err instanceof ApiError && err.status === 404;
}

/**
 * The progress sentences this console words itself (server#224): the
 * Bridge's phrase codes (its internal/jobs/phrases.go), each with the
 * message_params its locale key bridge.progress.<code> fills in. A code not
 * here (a newer Bridge's) shows the Bridge's English message instead.
 */
export const PROGRESS_CODES = {
  starting: [],
  finished: [],
  engine_starting: [],
  library_folder_wait: [],
  book_folder_wait: [],
  folder_wait: [],
  book_lookup: [],
  book_files_lookup: [],
  mapping_wait: [],
  earlier_job_wait: [],
  engine_release_wait: [],
  chapters_job_wait: [],
  download_wait: [],
  saving_sidecars: [],
  saving_chapters: [],
  saving_readalong: [],
  saving_description: [],
  rescan_them: [],
  rescan_it: [],
  describing: [],
  describing_parked: [],
  sharing: [],
  sharing_parked: [],
  shared: [],
  finding_library: [],
  comparing_files: [],
  compared_files: [],
  checking_writable: [],
  holding: [],
  reading_community_record: [],
  filing_corrections: [],
  filed: [],
  reading_audible_places: [],
  sending_places: [],
  listing_audible_library: [],
  listing_audible_preorders: [],
  reading_library_books: [],
  matching_titles: [],
  reporting_titles: [],
  adding_asins: [],
  adding_asin: [],
  server_slow_down: [],
  copying_book: [],
  reading_audible_title: [],
  downloading_audible: [],
  removing_drm: [],
  indexing_book: [],
  account_backup_wait: [],
  renewing_license: [],
  library_not_writable: ['library'],
  checking_retained: [],
  fetching_feed: [],
  reading_feed: [],
  checking_feed: [],
  saving_show: [],
  saving_show_changes: [],
  indexing_show: [],
  resolving_episode: [],
  checking_episode_audio: [],
  fetching_episode: [],
  saving_episode: [],
  indexing_episode: [],
  downloading_section: ['section', 'sections'],
  downloaded_archive: [],
  downloading_cover: [],
  earlier_fetch_wait: [],
  reading_recording: [],
  metadata_retrying: [],
  placing_book: [],
  asr_turn_wait: [],
} as const satisfies Record<string, readonly string[]>;

type ProgressCode = keyof typeof PROGRESS_CODES;

/**
 * The sentence a progress names by code, when this console knows the code and
 * the progress carries every value it fills in (each a string or a finite
 * number); undefined otherwise, and from an older Bridge, which sends none.
 */
function saidOf(p: Record<string, unknown>): Phrase | undefined {
  const code = text(p.message_code);
  if (!code || !Object.hasOwn(PROGRESS_CODES, code)) return undefined;
  const sent =
    p.message_params && typeof p.message_params === 'object'
      ? (p.message_params as Record<string, unknown>)
      : {};
  const values: Record<string, string | number> = {};
  for (const name of PROGRESS_CODES[code as ProgressCode]) {
    const v = typeof sent[name] === 'string' ? text(sent[name]) : num(sent[name]);
    if (v === undefined) return undefined;
    values[name] = v;
  }
  return { key: `bridge.progress.${code}`, values };
}

/**
 * What a job's progress says, leniently: its message (else its step), the
 * sentence it names by code (`said`, which the console words in the admin's
 * language: progressText), and a done/total count when both are numbers. Any
 * kind's progress reads this way.
 */
export function progressOf(progress: unknown): {
  text?: string;
  said?: Phrase;
  done?: number;
  total?: number;
} {
  if (!progress || typeof progress !== 'object') return {};
  const p = progress as Record<string, unknown>;
  const done = num(p.done);
  const total = num(p.total);
  const said = saidOf(p);
  return {
    text: text(p.message) ?? text(p.step),
    ...(said ? { said } : {}),
    ...(done !== undefined && total !== undefined && total > 0 ? { done, total } : {}),
  };
}

/**
 * A progress's sentence as the console shows it: the coded sentence in the
 * admin's language (its numbers with the language's separators, as the count
 * beside it), else the Bridge's own text (an older Bridge's, or a code this
 * console doesn't know).
 */
export function progressText(
  t: Translate,
  p: { text?: string; said?: Phrase },
  lang: string,
): string | undefined {
  if (!p.said) return p.text;
  const values = Object.fromEntries(
    Object.entries(p.said.values ?? {}).map(([k, v]) => [
      k,
      typeof v === 'number' ? formatNumber(v, lang) : v,
    ]),
  );
  return t(p.said.key, values);
}

/**
 * "7 of 61" for a job's progress, else undefined: none without a total, nor
 * when the step it shows already counts to it ("Downloading section 8 of 61",
 * server#671: the total and the item done or the one under way), so the line
 * says the count once. A step naming the total alone ("Checking 61 files")
 * keeps it.
 */
export function progressCount(
  t: Translate,
  p: { done?: number; total?: number },
  step: string | undefined,
  lang: string,
): string | undefined {
  if (!p.total) return undefined;
  const done = p.done ?? 0;
  // The step's numbers, grouping marks dropped ("1,234" and "1.234" are 1234).
  const nums = (step?.match(/\d[\d.,'\u00a0\u202f]*/g) ?? []).map((n) =>
    Number(n.replace(/\D/g, '')),
  );
  const at = nums.indexOf(p.total);
  const counted = at >= 0 && nums.some((n, i) => i !== at && (n === done || n === done + 1));
  if (counted) return undefined;
  return t('bridge.jobs.count', {
    done: formatNumber(p.done ?? 0, lang),
    total: formatNumber(p.total, lang),
  });
}

/**
 * A job's progress only while it is open: a finished job's last step ("Asking
 * the server to index the book") is no longer what it is doing.
 */
export function openProgress(
  job: Pick<BridgeJob, 'state' | 'progress'>,
): ReturnType<typeof progressOf> {
  return isOpen(job.state) ? progressOf(job.progress) : {};
}

/**
 * A job's progress as the jobs list shows it (server#386): what an open job is
 * doing, and the last step a failed or cancelled one reported (`last`: the
 * clue to where it stopped, which the server keeps); nothing for a done job,
 * whose last step is no longer what it is doing.
 */
export function listedProgress(
  job: Pick<BridgeJob, 'state' | 'progress'>,
): ReturnType<typeof progressOf> & { last?: true } {
  if (isOpen(job.state)) return progressOf(job.progress);
  if (job.state !== 'failed' && job.state !== 'cancelled') return {};
  const p = progressOf(job.progress);
  return p.text || p.said || p.total ? { ...p, last: true } : p;
}

/** A result's facts the page words (bridge.verify's), each only when present. */
interface ResultSummary {
  /** Files checked, and how many matched the size the server recorded. */
  files?: { checked: number; ok: number };
  writable?: boolean;
  elapsedMs?: number;
  /** Where the Bridge looked. */
  mountPath?: string;
}

/**
 * A compact summary of a job's result, or null when it holds none of the facts
 * this page words (a later kind's result is still in the details).
 */
export function resultSummary(result: unknown): ResultSummary | null {
  if (!result || typeof result !== 'object') return null;
  const r = result as Record<string, unknown>;
  const out: ResultSummary = {};
  // bridge.verify's files each say whether they matched; another kind's (an
  // audible.import's placed file) are no check.
  const files = Array.isArray(r.files) ? (r.files as unknown[]) : undefined;
  const okOf = (f: unknown) =>
    f && typeof f === 'object' ? (f as { ok?: unknown }).ok : undefined;
  if (files?.every((f) => typeof okOf(f) === 'boolean')) {
    out.files = { checked: files.length, ok: files.filter((f) => okOf(f) === true).length };
  }
  if (typeof r.writable === 'boolean') out.writable = r.writable;
  const ms = num(r.elapsed_ms);
  if (ms !== undefined) out.elapsedMs = ms;
  const mount = text(r.mount_path);
  if (mount) out.mountPath = mount;
  return Object.keys(out).length ? out : null;
}

/**
 * The title an audible.import backs up (its ASIN): the job has a library but
 * no path, and is no library-wide job. Undefined for any other kind.
 */
export function backupAsin(job: Pick<BridgeJob, 'kind' | 'params'>): string | undefined {
  return job.kind === 'audible.import' ? text(job.params?.asin) : undefined;
}

/**
 * The show a podcast.subscribe is about, as its params name it (the job has a
 * library but no path): the show it repairs, else the one its result placed,
 * else the feed's host ("feeds.example.com"). Undefined for any other kind.
 */
export function podcastSubject(
  job: Pick<BridgeJob, 'kind' | 'params' | 'result'>,
): string | undefined {
  if (job.kind !== 'podcast.subscribe') return undefined;
  return text(job.params?.show_path) ?? text(job.result?.show_path) ?? text(job.params?.feed_host);
}

/** Whether an object carries anything (a job's result or progress is `{}` when empty). */
export function hasContent(v: unknown): boolean {
  return Boolean(v && typeof v === 'object' && Object.keys(v).length);
}

/**
 * The hold the verify dialog's field asks for, as bridge.verify's params: a
 * whole number of seconds 0-600, or null when the text isn't one. 0 sends no
 * params at all.
 */
export function holdParams(textValue: string): { hold_seconds: number } | undefined | null {
  const s = textValue.trim();
  if (s === '') return undefined;
  const n = Number(s);
  if (!Number.isInteger(n) || n < 0 || n > MAX_HOLD_SECONDS) return null;
  return n === 0 ? undefined : { hold_seconds: n };
}

// --- Adding a Bridge ------------------------------------------------------------

/** "Running a Bridge" in the User Guide: the compose file, the agent container and the checklist. */
export const RUNNING_A_BRIDGE_DOCS_URL =
  'https://docs.audiosilo.app/users/getting-started/running-a-bridge';

/**
 * The server as a Bridge in the same compose file reaches it: its service name
 * (audiosilo-bridge's compose.example.yaml, and the docs' compose file).
 */
export const COMPOSE_SERVER_URL = 'http://audiosilo:8080';

/**
 * The server address to give a Bridge: the server's own suggestion (its home
 * address, else the address this page uses), unless that is a loopback one.
 * From inside a Bridge's container 127.0.0.1 is the Bridge itself, so the
 * compose service name is offered then (`loopback`), the one the compose
 * snippet uses.
 */
export function bridgeServerUrl(suggested: string): { url: string; loopback: boolean } {
  return isLoopbackUrl(suggested)
    ? { url: COMPOSE_SERVER_URL, loopback: true }
    : { url: suggested, loopback: false };
}

/**
 * The Bridge's service for the server's compose file, from audiosilo-bridge's
 * compose.example.yaml. It mounts every library folder read-write at the
 * server's own path (`roots`, one volume each), so the Bridge finds each
 * library with no mapping; with no library yet, an example volume says so.
 * The agent container (characters and recaps) is in Running a Bridge.
 */
export function bridgeCompose(roots: readonly string[]): string {
  const at = [...new Set(roots.map((r) => r.trim()).filter(Boolean))];
  const volumes = (at.length ? at : ['/audiobooks']).map(
    (root) => `      - /path/to/${hostFolder(root)}:${root}:rw`,
  );
  // With no library yet there's no server path to give: say the line is an example.
  const volumesNote = at.length
    ? '# Each library folder, at the same path the server uses:'
    : "# Your books folder, at the path the server will use (no library yet, so this one's an example):";
  return `  bridge:
    image: ghcr.io/kodestar/audiosilo-bridge:latest
    restart: unless-stopped
    depends_on: [audiosilo]
    environment:
      PUID: "1000"
      PGID: "1000"
      # The server as the Bridge reaches it on this network (its service name).
      AUDIOSILO_BRIDGE_SERVER_URL: ${COMPOSE_SERVER_URL}
      # The Bridge's page as your LAN reaches it (the console links to it).
      AUDIOSILO_BRIDGE_PUBLIC_URL: http://192.168.1.10:8091
      AUDIOSILO_BRIDGE_AGENT_STAGING_DIR: /staging
    ports:
      - "8091:8091"
    volumes:
      - ./bridge-data:/bridge-data
      ${volumesNote}
${volumes.join('\n')}
      - staging:/staging

# And under the file's top-level volumes:
#   staging: {}`;
}

/** A placeholder host folder for a library root: its last segment ("/mnt/kids" -> "kids"). */
function hostFolder(root: string): string {
  return absoluteBaseName(root).replace(/[^A-Za-z0-9._-]/g, '-') || 'audiobooks';
}

/** bridge.PriorityScheduled: the band the server's schedulers queue at. */
const SCHEDULED_PRIORITY = -10;

/**
 * Whether a job is one the server queues itself (a podcast's feed checks,
 * episode fetches and retention, an Audible account's scheduled poll, backup
 * and sync), so one with no requester reads "Scheduled by the server" rather
 * than a deleted account's (BRIDGE-03). A follow (podcast.subscribe) always
 * has a listener behind it. A feed check is also a follower's Check now, so it
 * is read by its origin: the scheduler's mark (`params.scheduled`,
 * bridge.PollParams.Scheduled), else the scheduler's priority (a check queued
 * before the mark existed).
 */
export function serverScheduled(job: Pick<BridgeJob, 'kind' | 'params' | 'priority'>): boolean {
  const { kind } = job;
  if (kind === 'podcast.poll')
    return job.params?.scheduled === true || job.priority === SCHEDULED_PRIORITY;
  return (
    (kind.startsWith('podcast.') && kind !== 'podcast.subscribe') ||
    kind === 'audible.poll' ||
    kind === 'audible.import' ||
    kind === 'audible.sync'
  );
}
