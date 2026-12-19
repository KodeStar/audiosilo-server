import type { TFunction } from 'i18next';
import type {
  AdminSettings,
  MetadataMode,
  OIDCStatus,
  SettingsPatch,
  SettingsSection,
  SystemStatus,
} from '@/api/types';
import type { StatusTone } from '@/components/status-text';
import { formatList } from '@/lib/format';

// Server > Settings: which sections exist, what each setting id is called, and
// the small rules the forms share (locked, restart, list editing, diffs). Each
// setting lives in exactly one section (STYLEGUIDE.md section 2).

export const SETTINGS_PAGES = [
  'general',
  'network',
  'signin',
  'players',
  'metadata',
  'transcoding',
  'household',
  'demo',
  'backups',
  'notifications',
  'import',
  'bridge',
  'modules',
  'audible',
] as const;
export type SettingsPage = (typeof SETTINGS_PAGES)[number];

/**
 * The settings pages a managed module brings, by page: the module id whose
 * toggle shows it (Settings > Modules). Audible's titles (Bridge Phase 4a).
 */
export const MODULE_PAGES: Partial<Record<SettingsPage, string>> = { audible: 'audible' };

/**
 * The pages the nav lists: every page, less those whose module is off (or
 * unknown to the server, so absent from settings.modules).
 */
export function visiblePages(
  pages: readonly SettingsPage[],
  settings: Pick<AdminSettings, 'modules'> | undefined,
  modulePages: Partial<Record<SettingsPage, string>> = MODULE_PAGES,
): SettingsPage[] {
  return pages.filter((p) => {
    const id = modulePages[p];
    return id === undefined || settings?.modules?.[id] === true;
  });
}

/** Settings > Community metadata's source choices, the default (the service) first. */
export const METADATA_MODES = ['remote', 'mirror'] as const satisfies readonly MetadataMode[];

/** A setting's id: "<section>.<name>", as the server names it. */
export type SettingId = {
  [S in SettingsSection]: `${S}.${Exclude<Extract<keyof AdminSettings[S], string>, ReadOnlyFact>}`;
}[SettingsSection];

/** Facts the envelope carries beside the settings; not settings themselves. */
type ReadOnlyFact =
  | 'available'
  | 'web_player'
  | 'max_users_default'
  | 'max_members_default'
  | 'max_members_min'
  | 'max_members_max'
  | 'upcoming_status'
  | 'upcoming_window_days'
  | 'report_status'
  | 'client_secret_set'
  | 'scopes_default'
  | 'username_claim_default'
  | 'groups_claim_default';

/** Why the console can't change a setting, if it can't: the AUDIOSILO_* variable that sets it. */
export function lockOf(s: AdminSettings, id: SettingId): string | undefined {
  return s.locked[id];
}

/** What a lock says: "Set by AUDIOSILO_X". */
export function lockLabel(t: TFunction, lock: string): string {
  return t('settings.locked.env', { name: lock });
}

/** The setting is read only when the server starts. */
export function needsRestart(s: AdminSettings, id: SettingId): boolean {
  return s.restart_settings.includes(id);
}

/** One entry per line (commas also split), trimmed, blanks dropped. */
export function textToList(text: string): string[] {
  return text
    .split(/[\n,]/)
    .map((l) => l.trim())
    .filter(Boolean);
}

export function listToText(list: readonly string[]): string {
  return list.join('\n');
}

/**
 * The ranges the server holds number settings to (internal/config: MinSessionDays
 * and MaxSessionDays, MaxBackupKeep), checked before a save so the field says so in
 * a sentence rather than sending a PATCH the server refuses.
 */
export const SESSION_DAYS_RANGE = { min: 30, max: 3650 } as const;
export const BACKUP_KEEP_RANGE = { min: 1, max: 365 } as const;

/**
 * Whether a number field's text is outside its whole-number range, checked
 * before saving (the server refuses the same). Blank is too: a ranged setting
 * always holds a number (the server refuses null for it, "enter a value").
 */
export function outOfRange(text: string, min: number, max: number): boolean {
  const s = text.trim();
  if (s === '') return true;
  const n = Number(s);
  return !Number.isInteger(n) || n < min || n > max;
}

function same(a: unknown, b: unknown): boolean {
  if (Array.isArray(a) && Array.isArray(b)) {
    return a.length === b.length && a.every((v, i) => v === b[i]);
  }
  return a === b;
}

/**
 * The fields of `draft` that differ from `saved`, as one section's PATCH body
 * (undefined when nothing changed).
 */
export function sectionPatch<S extends SettingsSection>(
  section: S,
  saved: AdminSettings[S],
  draft: Partial<AdminSettings[S]>,
): SettingsPatch | undefined {
  const changed: Partial<AdminSettings[S]> = {};
  let any = false;
  for (const key of Object.keys(draft) as (keyof AdminSettings[S])[]) {
    if (!same(draft[key], saved[key])) {
      changed[key] = draft[key];
      any = true;
    }
  }
  return any ? ({ [section]: changed } as SettingsPatch) : undefined;
}

/** The setting ids a PATCH body names. */
export function patchIds(patch: SettingsPatch): SettingId[] {
  return Object.entries(patch).flatMap(([section, fields]) =>
    Object.keys(fields ?? {}).map((name) => `${section}.${name}` as SettingId),
  );
}

/** How many days until `iso` (negative once past), whole days rounded down. */
function daysUntil(iso: string, now: number): number {
  return Math.floor((Date.parse(iso) - now) / 86_400_000);
}

/** What the served certificate's state means: fine, worth a look, a problem, or not issued yet. */
export type CertStatus = 'ok' | 'warn' | 'bad' | 'waiting';

/**
 * How the served certificate reads (null with plain HTTP): its i18n key, what
 * that means, and the days it has left. Settings shows it as a badge, Health as a row.
 */
export function certificateLook(
  tls: SystemStatus['tls'],
  now: number,
): { key: string; status: CertStatus; days?: number } | null {
  if (tls.mode === 'off') return null;
  if (tls.error) return { key: 'settings.network.cert.unreadable', status: 'warn' };
  const issued = tls.certificates.filter((c) => c.issued);
  if (issued.length === 0) return { key: 'settings.network.cert.pending', status: 'waiting' };
  const days = Math.min(...issued.map((c) => daysUntil(c.not_after, now)));
  if (days < 0) return { key: 'settings.network.cert.expired', status: 'bad' };
  if (days < 14) return { key: 'settings.network.cert.expiring', status: 'warn', days };
  return { key: 'settings.network.cert.valid', status: 'ok', days };
}

/** The saved settings the running server doesn't use yet, by name ("Metadata source and HTTPS"). */
export function restartList(t: TFunction, settings: AdminSettings, lang: string): string {
  return formatList(
    settings.restart_pending.map((id) => t(`settings.${id}`)),
    lang,
  );
}

/** What the single sign-on's status row says: its i18n key and tone. */
export function signinLook(s: OIDCStatus): { key: string; tone: StatusTone } {
  if (!s.enabled) return { key: 'settings.signin.state.off', tone: 'off' };
  if (!s.configured) return { key: 'settings.signin.state.problem', tone: 'bad' };
  switch (s.discovery?.state) {
    case 'ok':
      return { key: 'settings.signin.state.ok', tone: 'ok' };
    case 'error':
      return { key: 'settings.signin.state.error', tone: 'bad' };
    default:
      return { key: 'settings.signin.state.pending', tone: 'warn' };
  }
}

/**
 * A run the Metadata topic watches for: a switch-on of the unknown-ASIN report's
 * (server#335), or an upcoming releases Check now's (useUpcomingCheck). When it
 * was asked for, and the last run's time then.
 */
export interface ReportWatch {
  at: number;
  lastRun: string | undefined;
}

/**
 * How long a run is watched for: a switch-on's starts at once unless one ran
 * within the day, a Check now's at once.
 */
export const REPORT_WATCH_MS = 10 * 60_000;

/** Whether a watched run is still awaited: no run recorded since, within REPORT_WATCH_MS. */
function awaitingRun(watch: ReportWatch | null, lastRun: string | undefined, now: number): boolean {
  return watch !== null && now - watch.at < REPORT_WATCH_MS && lastRun === watch.lastRun;
}

/**
 * Whether the Metadata topic asks again for the report's status: only while
 * it is on and a run is near. One that never ran (its first run is due about
 * an hour after the start, or at once once switched on), or a switch-on saved
 * here (watch) less than REPORT_WATCH_MS ago with no run recorded since. A
 * settled status changes once a day, so it isn't polled.
 */
export function pollsReport(
  m: AdminSettings['metadata'],
  watch: ReportWatch | null,
  now: number,
): boolean {
  if (!m.enabled || !m.report_unknown) return false;
  if ((m.report_status?.state ?? 'never') === 'never') return true;
  return awaitingRun(watch, m.report_status?.last_run_at, now);
}
