import type { AuditEvent } from '@/api/types';
import { moreSeriesText } from '@/features/book/more-series';
import { describeSchedule } from '@/features/settings/backups-model';

// Server > Audit log: an admin action's code and facts (catalog.AuditEvent) as
// the page words them. Pure: the page passes the translator in.

/** The action areas the log can be narrowed to (an action's first part), in menu order. */
export const AUDIT_AREAS = [
  'user',
  'member',
  'invite',
  'device',
  'share',
  'progress',
  'import',
  'library',
  'book',
  'issue',
  'settings',
  'backup',
  'notify',
  'bridge',
] as const;

/** i18next's t as far as these rules use it (options are optional, unlike lib/format's). */
type Translate = (key: string, opts?: Record<string, unknown>) => string;

/**
 * Details whose values are codes with words of their own (`audit.enum.<words>.<value>`),
 * by detail key: most have words under their own key; the admin's member fields
 * share the member routes' words.
 */
const ENUMS: Record<string, string> = {
  password: 'password',
  mode: 'mode',
  kind: 'kind',
  source: 'source',
  role: 'role',
  error: 'error',
  scope: 'scope',
  choice: 'choice',
  access: 'access',
  member_kind: 'kind',
  member_access: 'access',
};

/** Details whose values are seconds of listening, written as a length. */
const DURATIONS = new Set(['listened']);

/** How numbers and times are written in the console's language. */
export interface Formatters {
  number: (n: number) => string;
  /** An ISO time as a date and time. */
  date: (iso: string) => string;
  /** Seconds as a length ("27h 18m"), "" for none. */
  duration: (seconds: number) => string;
  /** A library's name by its id, undefined for one the console doesn't have (deleted since). */
  library?: (id: number) => string | undefined;
}

/** Details whose numbers are ids: written as they are, never grouped ("Job: 5963"). */
const isIdKey = (key: string) => key.endsWith('_id') || key === 'job' || key === 'run';

/** One fact of an event as a label and a value, both already in words. */
export interface DetailLine {
  label: string;
  value: string;
}

/** The action in words: its own key, or a generic one naming the code (a newer server's action). */
export function actionText(e: AuditEvent, t: Translate): string {
  // A bulk edit of one book (a one-book merge, say) is no "several books".
  if (e.action === 'book.bulk_edit' && e.details.books === 1)
    return t('audit.action.book.bulk_editOne');
  return (
    t(`audit.action.${e.action}`, { defaultValue: '' }) ||
    t('audit.action.other', { action: e.action })
  );
}

/** A value as one short string: lists joined, booleans as yes/no, empty as "none". */
export function valueText(v: unknown, t: Translate, fmt: Formatters): string {
  if (v === null || v === undefined || v === '') return t('audit.value.none');
  if (typeof v === 'boolean') return v ? t('audit.value.yes') : t('audit.value.no');
  if (typeof v === 'number') return fmt.number(v);
  if (Array.isArray(v))
    return v.length ? v.map((x) => valueText(x, t, fmt)).join(', ') : t('audit.value.none');
  if (typeof v === 'object') {
    return Object.entries(v as Record<string, unknown>)
      .map(([k, x]) => `${k}: ${valueText(x, t, fmt)}`)
      .join(' · ');
  }
  return String(v);
}

/**
 * An event's details as labelled lines. A settings save lists each setting
 * "from → to" under its own name; a book edit lists each field it set; a share's
 * paths read as their count and the first few; anything else is key: value, with
 * labels from `audit.detail.<key>` (the key itself when the console doesn't know it).
 */
export function detailLines(e: AuditEvent, t: Translate, fmt: Formatters): DetailLine[] {
  const out: DetailLine[] = [];
  const label = (key: string) => t(`audit.detail.${key}`, { defaultValue: key });
  const audible = e.action.startsWith('bridge.audible.');
  for (const [key, v] of Object.entries(e.details)) {
    if (key === 'changes' && Array.isArray(v)) {
      for (const c of v as { setting?: unknown; from?: unknown; to?: unknown }[]) {
        const id = String(c.setting ?? '');
        // A backup schedule is stored as code ("daily:03:00"): word it.
        const word = (x: unknown) =>
          id === 'backups.schedule' && typeof x === 'string'
            ? scheduleText(x, t)
            : valueText(x, t, fmt);
        out.push({
          label: t(`settings.${id}`, { defaultValue: id }),
          value: t('audit.value.change', { from: word(c.from), to: word(c.to) }),
        });
      }
      continue;
    }
    if (key === 'set' && v && typeof v === 'object' && !Array.isArray(v)) {
      for (const [field, value] of Object.entries(v as Record<string, unknown>)) {
        out.push({
          label: t(`book.field.${field}`, { defaultValue: field }),
          // more_series is stored as JSON: shown as the line it is edited as.
          value:
            field === 'more_series' && typeof value === 'string'
              ? valueText(moreSeriesText(value), t, fmt)
              : valueText(value, t, fmt),
        });
      }
      continue;
    }
    if (key === 'paths' && v && typeof v === 'object' && !Array.isArray(v)) {
      const p = v as { count?: unknown; first?: unknown };
      const first = Array.isArray(p.first) ? p.first.map(String) : [];
      const count = typeof p.count === 'number' ? p.count : first.length;
      const more = count - first.length;
      out.push({
        label: label('paths'),
        value:
          first.join(', ') +
          (more > 0 ? ` ${t('audit.value.more', { count: more, n: fmt.number(more) })}` : ''),
      });
      continue;
    }
    let value: string;
    // An empty placement template or destination is the automatic placement.
    if (audible && (key === 'template' || key === 'dest_path') && v === '')
      value = t('audit.value.automatic');
    else if (key === 'kind' && e.action.startsWith('issue.') && typeof v === 'string')
      value = t(`health.kind.${v}`, { defaultValue: v });
    // A Bridge job's kind ("bridge.verify") by the name the Bridge page gives it.
    else if (key === 'kind' && e.action.startsWith('bridge.') && typeof v === 'string')
      value = t(`bridge.kind.${v}`, { defaultValue: v });
    // An Audible account's backup policy by the words its settings give it.
    else if (key === 'policy' && audible && typeof v === 'string')
      value = t(`audible.policy.${v}`, { defaultValue: v });
    else if (Object.hasOwn(ENUMS, key) && typeof v === 'string')
      value = t(`audit.enum.${ENUMS[key]}.${v}`, { defaultValue: v });
    else if (key === 'events' && Array.isArray(v))
      value = v.length
        ? v.map((k) => t(`notify.event.${String(k)}`, { defaultValue: String(k) })).join(', ')
        : t('audit.value.none');
    else if (key.endsWith('_at') && typeof v === 'string') value = fmt.date(v) || v;
    // A library by its name (a share's detail already is one), else its id.
    else if ((key === 'library' || key === 'library_id') && typeof v === 'number')
      value = fmt.library?.(v) ?? String(v);
    else if (key === 'librivox_id' && typeof v === 'number')
      value = t('audit.value.librivoxProject', { id: String(v) });
    else if (isIdKey(key) && typeof v === 'number') value = String(v);
    else if (DURATIONS.has(key) && typeof v === 'number')
      value = fmt.duration(v) || t('audit.value.none');
    else value = valueText(v, t, fmt);
    const detailKey =
      key === 'mode' && e.action === 'book.match_auto'
        ? 'matchMode'
        : key === 'library_id'
          ? 'library'
          : key;
    out.push({ label: label(detailKey), value });
  }
  return out;
}

/** A schedule in words, without the sentence's full stop (it sits inside "from → to"). */
function scheduleText(s: string, t: Translate): string {
  const d = describeSchedule(s);
  return t(d.key, d.values).replace(/\.\s*$/, '');
}
