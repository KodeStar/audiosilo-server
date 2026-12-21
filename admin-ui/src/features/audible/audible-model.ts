import type { TFunction } from 'i18next';
import type {
  AudibleAccount,
  AudiblePlan,
  AudibleTitle,
  AudibleTitleState,
  BridgeJob,
} from '@/api/types';
import type { StatusTone } from '@/components/status-text';
import { failureCode, num, text } from '@/features/bridge/bridge-model';
import { formatList } from '@/lib/format';
import { relParent } from '@/lib/paths';

// Audible (Bridge Phase 4a): the accounts the Bridge signed in to and the titles
// each owns, read-only in the console (accounts are signed in and mapped on the
// Bridge's own page). The small rules the card and the titles page share.

/** How a title's state reads as a status dot. */
export const TITLE_STATE_TONE: Record<AudibleTitleState, StatusTone> = {
  available: 'ok',
  preorder: 'warn',
  unavailable: 'bad',
  gone: 'off',
};

/**
 * The titles page's "on this server" filter: here, not here, or "Needs a look"
 * (server#372: titles not here whose planned backup warns, preorders first).
 */
export type MatchedFilter = '' | 'matched' | 'missing' | 'look';

/** The titles query's `matched` for a filter ("Needs a look" reads the titles not here). */
export function matchedParam(f: MatchedFilter): 0 | 1 | undefined {
  if (f === 'matched') return 1;
  if (f === 'missing' || f === 'look') return 0;
  return undefined;
}

/**
 * The titles page's account filter: the account chosen while it is still
 * listed, else none, so one removed on the Bridge (its picker gone with it when
 * one account is left) never leaves the list filtered to nothing.
 */
export function chosenAccount(accounts: readonly AudibleAccount[], chosen: string): string {
  return accounts.some((a) => a.id === chosen) ? chosen : '';
}

/**
 * The account Check now polls on the titles page: the one chosen, else the
 * only one there is; undefined when several and none chosen.
 */
export function pollTarget(
  accounts: readonly AudibleAccount[],
  chosen: string,
): AudibleAccount | undefined {
  if (chosen) return accounts.find((a) => a.id === chosen);
  return accounts.length === 1 ? accounts[0] : undefined;
}

/** An account's name: its label, else its store and person. */
export function accountName(t: TFunction, a: AudibleAccount): string {
  return (
    a.label ||
    t('audible.account.unnamed', { name: a.user.display_name, store: a.marketplace.toUpperCase() })
  );
}

/** A title's name: its title, else its ASIN. */
export function titleName(x: Pick<AudibleTitle, 'title' | 'asin'>): string {
  return x.title || x.asin;
}

/** A title's authors and series in one line ("Brandon Sanderson · Mistborn 1"). */
export function titleByline(title: Pick<AudibleTitle, 'authors' | 'series'>): string {
  const parts = [title.authors.join(', ')];
  const s = title.series[0];
  if (s) parts.push(s.position ? `${s.name} ${s.position}` : s.name);
  return parts.filter(Boolean).join(' · ');
}

// Backups (Bridge Phase 4b): "Back up", "Not this book", a destination, the
// account's policy and template, "Back up everything".

/** The codes a failed or parked backup may name, each worded as `audible.code.<code>`. */
export const IMPORT_CODES = [
  'not_released',
  'no_rights',
  'audible_refused',
  'not_writable',
  'exists',
  'disk_full',
  'offline_url_expired',
  'unknown_account',
  'drm_free',
] as const;

/**
 * The codes a failed Check now (audible.poll) or place sync (audible.sync) may
 * name, each worded as `audible.pollCode.<code>`: Audible refused the device
 * (sign in again) or the sign-in for now (the next check tries again).
 */
export const POLL_CODES = ['audible_refused', 'audible_sign_in'] as const;

/**
 * The words for an Audible job's failure code in the Bridge's jobs list (an
 * i18n key), undefined for a job of another kind or a code the console
 * doesn't know (its error is shown as the Bridge wrote it). The code is the
 * result's, else (a backup's, as the server's bridge.AudibleImportCode reads
 * it) one its error starts with ("drm_free: ..."). A backup's `exists` is
 * worded by the result's `conflict`, when the Bridge sends one (the title's
 * row has the server's reading, catalog.importConflict).
 */
export function audibleJobReason(job: {
  kind: string;
  result?: Record<string, unknown> | null;
  error?: string;
}): string | undefined {
  if (job.kind === 'audible.import') {
    const code = failureCode(job, IMPORT_CODES);
    return code ? importCodeKey(code, text(job.result?.conflict)) : undefined;
  }
  if (job.kind === 'audible.poll' || job.kind === 'audible.sync') {
    const code = failureCode(job, POLL_CODES);
    return code ? `audible.pollCode.${code}` : undefined;
  }
  return undefined;
}

/** What an ended place sync did (syncSummary). */
export type SyncSummary =
  | { kind: 'waiting'; until?: string }
  | { kind: 'off' }
  | {
      kind: 'counts';
      titles: number;
      heard: number;
      applied: number;
      partial: boolean;
      /** Places the server refused because the book's length differs (another edition matched). */
      mismatched: number;
      /** Places the server refused for another reason. */
      refused: number;
    };

/**
 * What an ended place sync (audible.sync) did, from its result (the Bridge's
 * audiblesync.Result): nothing because Audible asked the Bridge to wait (until
 * `until`, when it said) or the account's sync was off by then, else how many
 * of the titles had a place on Audible and how many of those moved the place
 * here, and the places the server refused (server#670): those on a book whose
 * length differs from the title's, and the rest (0 from a Bridge that sends
 * neither). A failed sync's counts are what it did before it stopped
 * (`partial`; a Bridge that sends them, bridge#80); undefined for another
 * kind, a job still open, or a result without them.
 */
export function syncSummary(
  job: Pick<BridgeJob, 'kind' | 'state'> & { result?: Record<string, unknown> | null },
): SyncSummary | undefined {
  const r = job.result;
  if (job.kind !== 'audible.sync' || !r || (job.state !== 'done' && job.state !== 'failed'))
    return undefined;
  if (job.state === 'done' && r.waiting === true) {
    // A time the console can't read is none (it would format as nothing).
    const until = text(r.wait_until);
    return {
      kind: 'waiting',
      until: until && !Number.isNaN(Date.parse(until)) ? until : undefined,
    };
  }
  if (job.state === 'done' && r.sync_off === true) return { kind: 'off' };
  const titles = num(r.titles);
  const heard = num(r.heard);
  if (titles === undefined || heard === undefined) return undefined;
  const mismatched = num(r.mismatched) ?? 0;
  return {
    kind: 'counts',
    titles,
    heard,
    applied: num(r.applied) ?? 0,
    partial: job.state === 'failed',
    mismatched,
    refused: Math.max(0, (num(r.rejected) ?? 0) - mismatched),
  };
}

/**
 * Whether a title's backup job is queued or running (not a pending request,
 * not parked): its state, and then its match, change with the job, so the
 * loaded titles are asked again meanwhile.
 */
export function backupRunning(x: Pick<AudibleTitle, 'import'>): boolean {
  const s = x.import?.state;
  return s === 'queued' || s === 'claimed' || s === 'running';
}

/**
 * Whether "Not this book" is offered for a title: not on one whose match is its
 * own backup (a done backup placed the title's own book), always to undo it.
 */
export function canReject(x: Pick<AudibleTitle, 'match' | 'rejected'>): boolean {
  return x.rejected || x.match?.how !== 'import';
}

/** Whether a title is on this server: a match not marked "Not this book". */
export function onServer<T extends Pick<AudibleTitle, 'match' | 'rejected'>>(
  x: T,
): x is T & { match: NonNullable<T['match']> } {
  return x.match !== null && !x.rejected;
}

/**
 * Whether a title's place can sync with Audible (Phase 4c): it is on this
 * server (a match not marked "Not this book"), still the account's and
 * released (not a preorder: the server's syncTitleSQL, bridge#60), not
 * ignored, and not marked "Don't sync this book". The account's own sync
 * switch is separate.
 */
export function canSync(x: AudibleTitle): boolean {
  return onServer(x) && x.state !== 'gone' && x.state !== 'preorder' && !x.ignored && !x.no_sync;
}

/** How a title's backup reads: its i18n key, the status dot, and its code's words. */
export function importStatus(
  x: AudibleTitle,
): { key: string; tone: StatusTone; code?: string } | null {
  if (x.needs_attention) return { key: 'audible.import.attention', tone: 'warn' };
  const imp = x.import;
  if (!imp) return null;
  const code = (IMPORT_CODES as readonly string[]).includes(imp.code)
    ? importCodeKey(imp.code, imp.conflict)
    : undefined;
  switch (imp.state) {
    case 'pending':
      return { key: 'audible.import.pending', tone: 'off' };
    case 'queued':
    case 'claimed':
      return { key: 'audible.import.queued', tone: 'off' };
    case 'running':
      return { key: 'audible.import.running', tone: 'ok' };
    case 'needs_attention':
      return { key: 'audible.import.parked', tone: 'warn', code };
    case 'done':
      // A stored refusal is always this job's: queueing a backup clears it.
      return x.fold_refusal_reason ? null : { key: 'audible.import.done', tone: 'ok' };
    case 'failed':
      return { key: 'audible.import.failed', tone: 'bad', code };
    case 'cancelled':
      return { key: 'audible.import.cancelled', tone: 'off' };
  }
}

/**
 * A backup's code worded: `exists` by what was in the way (a folder that is
 * already a book, or holds audio, is no file at the destination); a conflict
 * this console doesn't know reads as the file.
 */
function importCodeKey(code: string, conflict = ''): string {
  if (code === 'exists' && (conflict === 'book' || conflict === 'audio'))
    return `audible.code.exists.${conflict}`;
  return `audible.code.${code}`;
}

/** A destination as typed: trimmed, without enclosing slashes ("" = the account's placement). */
export function cleanDest(dest: string): string {
  return dest.trim().replace(/^\/+|\/+$/g, '');
}

// What the console says of a title the Bridge left unmatched (4b owner fixes):
// where its backup would go, and why it isn't shown as here.

/** How a title's planned destination reads: its i18n key and values, and whether it warns. */
export interface PlannedLine {
  key: string;
  values: Record<string, string | number>;
  warn: boolean;
  /** The plan used another template than the account has now: it changes at the next check. */
  stale: boolean;
  /** The book already at the destination, which may be this title (maybeHere). */
  book?: { library_id: number; path: string };
  /**
   * The series folders already holding its series (series_elsewhere), each
   * with the destination "Put it there" sets: the plan's book folder and file
   * inside it (elsewhereDest). Absent when the plan's path doesn't show them.
   */
  elsewhere?: { folder: string; dest: string }[];
}

/**
 * The destination that puts a planned backup in folder, another series folder
 * holding its series: the plan's own book folder and file name inside it
 * ("Pen Name/Series" + "Real Name/Series/RS02 - Title/Title.m4b" ->
 * "Pen Name/Series/RS02 - Title/Title.m4b"). Only for the automatic placement,
 * whose path is author/series/book folder/file: a template's path may not
 * show where its series folder ends, so null (the admin sets one with
 * Destination...). Null too for a plan with no such path.
 */
export function elsewhereDest(
  folder: string,
  p: Pick<AudiblePlan, 'path' | 'template'>,
): string | null {
  if (p.template) return null;
  const segs = p.path.split('/');
  if (segs.length < 4 || segs.some((s) => !s)) return null;
  return [folder, ...segs.slice(-2)].join('/');
}

/**
 * The book a title's planned backup runs into (server#670): the plan found a
 * file or a book already at its destination, which may well be this title,
 * not matched yet. Undefined otherwise, once the admin set a destination of
 * their own, or when that book is the match they marked Not this book.
 */
export function maybeHere(
  x: Pick<AudibleTitle, 'planned' | 'dest_path'> &
    Partial<Pick<AudibleTitle, 'match' | 'rejected'>>,
): { library_id: number; path: string } | undefined {
  const p = x.planned;
  if (!p || x.dest_path || p.state !== 'exists') return undefined;
  if (p.conflict !== 'file' && p.conflict !== 'book') return undefined;
  // The book is the folder the file is in, as the scan reads one (a folder
  // holding audio is one book, whether a template names the folder or the
  // file), but a file at the library's root is a book of its own. (A folder
  // marked `collection` makes each file a book: the console can't tell.)
  const path = p.path.includes('/') ? relParent(p.path) : p.path;
  if (!path) return undefined;
  if (x.rejected && x.match?.library_id === p.library_id && x.match.path === path) return undefined;
  return { library_id: p.library_id, path };
}

/**
 * A title's planned destination as one line, null when there is none or the
 * admin set a destination of their own (checked when the backup starts).
 * template is the account's current one (undefined when unknown); lang lists
 * the series folders elsewhere.
 */
export function plannedLine(
  x: Pick<AudibleTitle, 'planned' | 'dest_path'> &
    Partial<Pick<AudibleTitle, 'match' | 'rejected'>>,
  template: string | undefined,
  lang = 'en',
): PlannedLine | null {
  const p = x.planned;
  if (!p || x.dest_path) return null;
  const stale = template !== undefined && p.template !== template;
  const line = (key: string, values: Record<string, string | number> = {}, warn = false) => ({
    key,
    values: { path: p.path, ...values },
    warn,
    stale,
  });
  if (p.state === 'error')
    return p.conflict
      ? line('audible.planned.error', { message: p.conflict }, true)
      : line('audible.planned.errorBare', {}, true);
  if (p.state === 'exists') {
    const book = maybeHere(x);
    if (book) return { ...line('audible.planned.maybeHere', { path: book.path }, true), book };
    // A book (the one marked Not this book), audio in the way, else a file (a
    // conflict this console doesn't know reads as one).
    const conflict = p.conflict === 'book' || p.conflict === 'audio' ? p.conflict : 'file';
    return line(`audible.planned.exists.${conflict}`, {}, true);
  }
  // The series is already in other author folders, which the Bridge didn't
  // place it beside (bridge#67: a pen name, or another author's series of the
  // same name): say where, and offer each as the destination.
  const folders = p.series_elsewhere ?? [];
  if (folders.length > 0) {
    const warning = line(
      'audible.planned.seriesElsewhere',
      { folder: formatList(folders, lang) },
      true,
    );
    const elsewhere = folders.flatMap((folder) => {
      const dest = elsewhereDest(folder, p);
      return dest ? [{ folder, dest }] : [];
    });
    return elsewhere.length > 0 ? { ...warning, elsewhere } : warning;
  }
  if (p.kind === 'series_existing' && p.siblings > 0)
    return line('audible.planned.seriesExisting', { count: p.siblings });
  // A new top folder (with the automatic placement, the author's) or a new
  // series is where the Bridge most likely missed the author or series the
  // library already has under another spelling (server#372): a warning.
  if (p.state === 'new')
    return line(p.template ? 'audible.planned.newFolder' : 'audible.planned.newAuthor', {}, true);
  if (p.kind === 'series_new') return line('audible.planned.seriesNew', {}, true);
  // A state this console doesn't know (a newer Bridge) only names the path.
  if (p.state !== 'joins') return line('audible.planned.standalone');
  // With a template, joins only means the destination's top folder exists;
  // the default placement puts a standalone title in the author's folder.
  return line(p.template ? 'audible.planned.joinsFolder' : 'audible.planned.joinsAuthor');
}

/**
 * Whether a title is one "Needs a look" lists: not on this server, one a backup
 * can still come of (not unavailable or gone from the account), whose planned
 * destination warns (plannedLine) or whose own destination is no longer valid.
 */
export function needsLook(x: AudibleTitle, template: string | undefined): boolean {
  if (onServer(x) || x.state === 'unavailable' || x.state === 'gone') return false;
  if (x.dest_invalid) return true;
  return plannedLine(x, template)?.warn ?? false;
}

/**
 * "Needs a look"'s titles: those needsLook keeps, preorders first (a preorder
 * backs up on release day without anyone looking), else in the list's order.
 */
export function lookList(
  titles: readonly AudibleTitle[],
  templates: ReadonlyMap<string, string>,
): AudibleTitle[] {
  const look = titles.filter((x) => needsLook(x, templates.get(x.account)));
  return [
    ...look.filter((x) => x.state === 'preorder'),
    ...look.filter((x) => x.state !== 'preorder'),
  ];
}

/** The reason the Bridge sends for a title it left unmatched because another claimed the same book. */
export const REASON_CONTESTED = 'contested';

/**
 * The i18n key a title's reason reads as, null to show it as sent: a machine
 * code the console has no words for reads as a plain sentence, and Audible's
 * own words stay. Contested is null too: the row explains it with its book.
 */
export function reasonKey(reason: string): string | null {
  if (!reason || reason === REASON_CONTESTED) return null;
  return /^[a-z][a-z0-9_]*$/.test(reason) ? 'audible.reason.other' : null;
}

/**
 * The reasons the server stores on a title whose completed backup it could not
 * match (`fold_refusal_reason`), each worded as `audible.fold.<reason>`.
 */
export const FOLD_REASONS = [
  'invalid_result',
  'not_indexed',
  'not_own_book',
  'rejected_match',
] as const;

/** The i18n key a title's stored backup refusal reads as, null for none; a newer code reads as `other`. */
export function foldReasonKey(x: Pick<AudibleTitle, 'fold_refusal_reason'>): string | null {
  const reason = x.fold_refusal_reason;
  if (!reason) return null;
  return (FOLD_REASONS as readonly string[]).includes(reason)
    ? `audible.fold.${reason}`
    : 'audible.fold.other';
}

/**
 * The destination field's placeholder: where the Bridge planned the backup at
 * its last check, else an example. Never the field's value: a saved value
 * would freeze a destination of the admin's own.
 */
export function plannedPlaceholder(x: Pick<AudibleTitle, 'planned'>): string {
  return x.planned?.path || 'Author/Series/Title.m4b';
}
