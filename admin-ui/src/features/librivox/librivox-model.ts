import type { BridgeJob, BridgeStatus } from '@/api/types';
import { failureCode, text } from '@/features/bridge/bridge-model';

// Library > LibriVox (LibriVox L6): what the page decides, kept out of the
// components so the rules are tested on their own.

/** The Bridge's job that adds a LibriVox project to a library. */
export const LIBRIVOX_KIND = 'librivox.fetch';
/** The Bridge feature that offers it (the kind's family, GET /admin/bridge features). */
export const LIBRIVOX_FEATURE = 'librivox';

/**
 * Why the Bridge can't take an Add now, else undefined: the status is still
 * loading or couldn't be read, no Bridge is paired, or the paired one doesn't
 * run librivox.fetch (an older Bridge, or one that hasn't reported yet). An
 * offline Bridge is no block: the job waits for it.
 */
export type AddBlock = 'loading' | 'error' | 'unpaired' | 'unsupported';

export function addBlock(
  status: Pick<BridgeStatus, 'paired' | 'features'> | undefined,
  isError: boolean,
): AddBlock | undefined {
  if (!status) return isError ? 'error' : 'loading';
  if (!status.paired) return 'unpaired';
  if (!status.features.includes(LIBRIVOX_FEATURE)) return 'unsupported';
  return undefined;
}

/** The Bridge note under the search: a block, or that an offline Bridge's jobs wait. */
export function bridgeNote(
  status: Pick<BridgeStatus, 'paired' | 'features' | 'online'> | undefined,
  isError: boolean,
): AddBlock | 'offline' | undefined {
  const block = addBlock(status, isError);
  if (block) return block;
  return status?.online ? undefined : 'offline';
}

/** The failure codes a librivox.fetch may name (the Bridge's). */
export const FETCH_CODES = [
  'not_writable',
  'exists',
  'disk_full',
  'not_found',
  'archive_unavailable',
  'metadata_off',
] as const;

/**
 * The i18n key of a librivox.fetch's known failure code, else undefined: a
 * park's code, else the result's code, else an error that starts with one
 * ("exists: ...").
 */
export function fetchReason(
  job: Pick<BridgeJob, 'kind' | 'state' | 'progress' | 'result' | 'error'>,
): string | undefined {
  if (job.kind !== LIBRIVOX_KIND) return undefined;
  let code: string | undefined;
  if (job.state === 'needs_attention') {
    const park = job.progress?.park;
    const parked =
      park && typeof park === 'object' ? text((park as { code?: unknown }).code) : undefined;
    code = FETCH_CODES.find((c) => c === parked);
  } else if (job.state === 'failed' || job.state === 'cancelled') {
    code = failureCode(job, FETCH_CODES);
  }
  return code ? `librivox.code.${code}` : undefined;
}

/** The LibriVox project a librivox.fetch adds (its params), for the job list. */
export function librivoxProject(job: Pick<BridgeJob, 'kind' | 'params'>): number | undefined {
  if (job.kind !== LIBRIVOX_KIND) return undefined;
  const id = job.params?.librivox_id;
  return typeof id === 'number' && Number.isInteger(id) && id > 0 ? id : undefined;
}

/**
 * The title of the work a librivox.fetch adds (its params' title, sent by
 * servers since server#380), for the job list; undefined for none.
 */
export function librivoxTitle(job: Pick<BridgeJob, 'kind' | 'params'>): string | undefined {
  if (job.kind !== LIBRIVOX_KIND) return undefined;
  return text(job.params?.title);
}

/**
 * How long after a fetch reads done its work is asked once more: the server
 * records the placed book as the recording just after the job ends, so the
 * first answer can still miss it.
 */
export const DONE_RECHECK_MS = 2000;

/** The i18n key of a known park code of a librivox.fetch, else undefined (the bell's wording). */
export function fetchParkKey(kind: string, code: string): string | undefined {
  return kind === LIBRIVOX_KIND && (FETCH_CODES as readonly string[]).includes(code)
    ? `librivox.code.${code}`
    : undefined;
}

/** A language tag's primary subtag, lower case ("pt-BR" is "pt"). */
function primary(tag: string): string {
  return tag.split(/[-_]/)[0].toLowerCase();
}

/**
 * The search's hits with the console's language first (server#676), each group
 * in the order the metadata gave it: the search filters no language, so a
 * German admin sees the German recordings at the top, the rest after.
 */
export function rankByLanguage<T extends { language: string }>(hits: T[], lang: string): T[] {
  const mine = primary(lang);
  return [
    ...hits.filter((h) => primary(h.language) === mine),
    ...hits.filter((h) => primary(h.language) !== mine),
  ];
}

const languageNames = new Map<string, Intl.DisplayNames>();

/** A language tag in the console's language ("en" in English is "English"); the tag itself if unknown. */
export function languageName(tag: string, lang: string): string {
  if (!tag) return '';
  try {
    let f = languageNames.get(lang);
    if (!f) languageNames.set(lang, (f = new Intl.DisplayNames([lang], { type: 'language' })));
    return f.of(tag) ?? tag;
  } catch {
    return tag;
  }
}
