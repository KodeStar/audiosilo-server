import type { TFunction } from 'i18next';
import { sortLive } from '@/features/activity/live-model';
import { isHomeHost, isIPHost, isLoopbackHost } from '@/features/setup/setup-model';
import type {
  AdminSettings,
  AuthCode,
  Device,
  EndedKeys,
  Library,
  ListeningRow,
  ListeningSession,
  PathRule,
  ProgressEdit,
  Share,
} from '@/api/types';

// Pure logic behind the People screens, kept out of components so it's tested.

/** A person page's tabs, in order; the first has no ?tab= in the URL. */
export const USER_TABS = [
  'listening',
  'access',
  'devices',
  'invites',
  'sign-in',
  'account',
] as const;
export type UserTab = (typeof USER_TABS)[number];

/**
 * Where an invite stands. An invite stays `active` (still pairs devices) until it
 * expires or its uses run out; `uses` counts devices that actually paired.
 */
export type InviteStatus = 'active' | 'usedUp' | 'expired';

export function inviteStatus(code: AuthCode, now: number): InviteStatus {
  if (code.expires_at && Date.parse(code.expires_at) <= now) return 'expired';
  if (code.max_uses > 0 && code.uses >= code.max_uses) return 'usedUp';
  return 'active';
}

/** Active invites first, then newest first within each group. */
export function sortInvites<T extends AuthCode>(codes: readonly T[], now: number): T[] {
  const rank = (c: T) => (inviteStatus(c, now) === 'active' ? 0 : 1);
  return [...codes].sort(
    (a, b) => rank(a) - rank(b) || Date.parse(b.created_at) - Date.parse(a.created_at),
  );
}

/**
 * Whether the server made this share for a whole-library grant (it marks those):
 * listed with the grants, never offered as a named share, changed only by
 * granting or revoking.
 */
export function isLibraryGrant(share: Pick<Share, 'whole_library_id'>): boolean {
  return share.whole_library_id !== undefined;
}

/**
 * The library a whole-library grant gives: the server's mark, while the share
 * still holds that library's whole-library rule. A marked grant narrowed to
 * folders, or left with no rule, gives no whole library (server#230): it reads
 * as the folders it holds, under its own name.
 */
export function wholeLibraryOf(share: Share): number | undefined {
  const id = share.whole_library_id;
  if (id === undefined) return undefined;
  return (share.paths ?? []).some((r) => r.library_id === id && r.path === '') ? id : undefined;
}

/**
 * Something to give a person, as a radio value: a whole library or a share.
 * One encoding, read back by `parseAccessChoice`.
 */
export type AccessChoice = { kind: 'library' | 'share'; id: number };
export const accessValue = (c: AccessChoice) => `${c.kind}:${c.id}`;
export function parseAccessChoice(value: string): AccessChoice | undefined {
  const [kind, id] = value.split(':');
  return (kind === 'library' || kind === 'share') && Number(id) > 0
    ? { kind, id: Number(id) }
    : undefined;
}

/**
 * What to call a share: a whole-library grant goes by its library's name (the
 * server names it "Library: <name>" internally), anything else by its own name.
 */
export function shareLabel(
  share: Share,
  t: TFunction,
  libraries: readonly Pick<Library, 'id' | 'name'>[] = [],
) {
  const id = wholeLibraryOf(share);
  if (id !== undefined) return libraries.find((l) => l.id === id)?.name || share.name;
  // A former grant can retain the server's generated name and description
  // after its mark is cleared. Only its display label changes.
  if (share.description === 'Whole library' && share.name.startsWith('Library: ')) {
    return t('shares.folderShare', { name: share.name.slice('Library: '.length) });
  }
  return share.name;
}

/** Describe everything an old whole-library grant still gives, including extra rules. */
export function grantSummary(
  share: Share,
  libraries: readonly Pick<Library, 'id' | 'name'>[],
  t: TFunction,
) {
  const extra = (share.paths ?? []).filter(
    (r) => r.library_id !== share.whole_library_id || r.path !== '',
  );
  return [t('shares.wholeLibrary'), ...extra.map((r) => ruleLabel(r, libraries))].join(' · ');
}

/** "Fiction" for a whole-library rule, "Fiction › Kids/Gruffalo" for a folder. */
export function ruleLabel(rule: PathRule, libraries: readonly Pick<Library, 'id' | 'name'>[]) {
  const lib = libraries.find((l) => l.id === rule.library_id)?.name ?? `#${rule.library_id}`;
  return rule.path ? `${lib} › ${rule.path}` : lib;
}

/** A moment as the value of a date input (YYYY-MM-DD, the browser's day); "" for none. */
export function dateInputValue(iso: string | null | undefined): string {
  const t = iso ? Date.parse(iso) : NaN;
  if (Number.isNaN(t)) return '';
  const d = new Date(t);
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}

/** Why a start/finish date pair can't be saved (an i18n key), or undefined when it can. */
export function datesProblem(started: string, finished: string, today: string) {
  if (started > today || finished > today) return 'progress.dates.future';
  if (started && finished && finished < started) return 'progress.dates.order';
  return undefined;
}

/**
 * The edit a dates form makes: only the dates that changed, each a YYYY-MM-DD day
 * (the start of that day, server time) or null to clear it.
 */
export function datesEdit(
  before: { started: string; finished: string },
  after: { started: string; finished: string },
): ProgressEdit {
  const edit: ProgressEdit = {};
  if (after.started !== before.started) edit.started_at = after.started || null;
  if (after.finished !== before.finished) edit.finished_at = after.finished || null;
  return edit;
}

/** A person card's book: what they are listening to now, else their newest unfinished book. */
export interface CurrentBook {
  library_id: number;
  path: string;
  title: string;
  position: number;
  duration: number;
  /** The book's cover_version (its cover's cache key). */
  cover_version?: string;
  /** A live session (playing or paused in the last ten minutes) on some device. */
  live: boolean;
}

export function currentBook(
  rows: readonly ListeningRow[],
  live: readonly ListeningSession[],
  userId: number,
): CurrentBook | undefined {
  const session = sortLive(live.filter((s) => s.user_id === userId))[0];
  if (session) return { ...session, live: true };
  const row = rows
    .filter((r) => r.user_id === userId && !r.finished)
    .sort((a, b) => Date.parse(b.updated_at) - Date.parse(a.updated_at))[0];
  return row ? { ...row, live: false } : undefined;
}

/** The signed-in devices (sessions) among a list, without the API keys. */
export function signedIn(devices: readonly Device[]): Device[] {
  return devices.filter((d) => d.kind === 'session');
}

/**
 * What End API keys would end (server#285; e-reader tokens since v2.8.0): the
 * words of its button, title and body. 'several' is e-reader tokens with API
 * keys or the calendar link.
 */
export type EndKeysWhat = 'keys' | 'link' | 'both' | 'readers' | 'several';

export function endKeysWhat(keys: number, readers: number, link: boolean): EndKeysWhat {
  if (readers) return keys || link ? 'several' : 'readers';
  if (!link) return 'keys';
  return keys ? 'both' : 'link';
}

/** The count End API keys' words for what take: the tokens alone name readers, else the keys. */
export function endKeysCount(what: EndKeysWhat, keys: number, readers: number): number {
  return what === 'readers' ? readers : keys;
}

/**
 * The toast after End API keys: what the server says it ended, in the second
 * person when self (the admin ended their own).
 */
export function endedKeysToast(t: TFunction, ended: EndedKeys, name: string, self = false): string {
  const key = self ? 'user.devices.endedKeysSelf' : 'user.devices.endedKeys';
  const { api_keys: keys, reader_tokens: readers, calendar_link: link } = ended;
  if (!keys && !readers && !link) return t(`${key}.none`, { name });
  const what = endKeysWhat(keys, readers, link);
  return t(`${key}.${what}`, { count: endKeysCount(what, keys, readers), name });
}

/** Each person's paired devices (sessions, not API keys), by user id; undefined while loading. */
export function groupDevices(devices: readonly Device[] | undefined) {
  if (!devices) return undefined;
  const out = new Map<number, Device[]>();
  for (const d of signedIn(devices)) {
    const list = out.get(d.user_id);
    if (list) list.push(d);
    else out.set(d.user_id, [d]);
  }
  return out;
}

/**
 * What an invite link's address means for who can open it, so the invite card
 * can warn before it is sent: `loopback` (localhost: only this computer),
 * `home` (a home-network address: only on the same network), and
 * `certificate` (https the browser warns about first), by its reason so the
 * card can say which: `selfsigned` while the server uses its self-signed
 * certificate (at an IP address or a name like nas.local alike), else
 * `address` for https at an IP address, which rarely has a certificate
 * browsers trust (a proxy's own self-signed one in front of a server with TLS
 * off), else false. `selfSigned` is whether the server runs in self-signed
 * TLS mode (unknown while settings load or a TLS mode change waits for a
 * restart: runsSelfSigned). An external HTTPS invite uses the certificate at
 * its public address or proxy, so the self-signed reason gives way; one at an
 * IP address still warns.
 * None for a public name, or a link that isn't one.
 */
export type InviteReach = {
  loopback: boolean;
  home: boolean;
  certificate: false | 'selfsigned' | 'address';
};

/**
 * Whether the running server uses its self-signed certificate, as the saved
 * settings say it; undefined while they can't (not loaded yet, or a TLS mode
 * change that waits for a restart: the saved mode isn't the running one).
 */
export function runsSelfSigned(
  settings: Pick<AdminSettings, 'network' | 'restart_pending'> | undefined,
): boolean | undefined {
  if (!settings || settings.restart_pending.includes('network.tls_mode')) return undefined;
  return settings.network.tls_mode === 'selfsigned';
}

export function inviteReach(
  link: string,
  selfSigned?: boolean,
  externalHTTPS = false,
): InviteReach {
  let url: URL;
  try {
    url = new URL(link);
  } catch {
    return { loopback: false, home: false, certificate: false };
  }
  const loopback = isLoopbackHost(url.host);
  const https = !loopback && url.protocol === 'https:';
  return {
    loopback,
    home: !loopback && isHomeHost(url.host),
    // An external HTTPS front speaks for the server's own self-signed
    // certificate, not for one at an IP address (a proxy's own, usually).
    certificate:
      https && selfSigned === true && !externalHTTPS
        ? 'selfsigned'
        : https && isIPHost(url.host)
          ? 'address'
          : false,
  };
}
