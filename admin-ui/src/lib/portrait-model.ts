import { ApiError, THUMB_SIZES, type ThumbSize } from '@/api/client';
import type {
  PersonField,
  PersonPortraits,
  PersonPortraitsResponse,
  PortraitStyle,
} from '@/api/types';

// Community portraits over the monograms of the Authors and Narrators screens
// and the Books list's person header (capability person_portraits). The style
// order is fixed: the player's default first (painted), and the console has no
// setting of its own.

/** The order a person's portrait styles are tried in. */
const PORTRAIT_ORDER: readonly PortraitStyle[] = ['painted', 'engraved', 'flat'];

/** GET /people/portraits by name and role (portraitKey). */
export type PortraitIndex = ReadonlyMap<string, PersonPortraits>;

/**
 * The lookup key of a name in a role. The name is the server's exactly (both
 * the people aggregates and /people/portraits split credits with names.Split),
 * and the role matters: a narrator's face never shows on a same-named author.
 */
export const portraitKey = (name: string, role: PersonField) => `${role}\0${name}`;

export function indexPortraits(res: PersonPortraitsResponse): PortraitIndex {
  return new Map(res.people.map((p) => [portraitKey(p.name, p.role), p]));
}

export function findPortraits(
  index: PortraitIndex | undefined,
  name: string,
  role: PersonField,
): PersonPortraits | undefined {
  return index?.get(portraitKey(name, role));
}

/** Whose portraits, and in which styles: what loading one needs of a person. */
export type PortraitSet = Pick<PersonPortraits, 'person_id' | 'portraits'>;

/** A style a person has a portrait in, with its content version (the URL's v). */
export interface PortraitChoice {
  style: PortraitStyle;
  v: string;
}

/** The styles a person has a portrait in, in PORTRAIT_ORDER. */
export function portraitChoices(p: PortraitSet): PortraitChoice[] {
  return PORTRAIT_ORDER.flatMap((style) => {
    const v = p.portraits[style];
    return v ? [{ style, v }] : [];
  });
}

/** One string of a person's versions in every style: a new portrait is a new key. */
export function portraitVersions(p: PortraitSet): string {
  return PORTRAIT_ORDER.map((s) => p.portraits[s] ?? '').join('/');
}

/**
 * The smallest thumbnail at least `rendered` CSS pixels across on a screen of
 * `dpr` device pixels per CSS pixel (the largest when none is).
 */
export function portraitSize(rendered: number, dpr: number): ThumbSize {
  const want = rendered * (dpr > 0 ? dpr : 1);
  return THUMB_SIZES.find((s) => s >= want) ?? THUMB_SIZES[THUMB_SIZES.length - 1];
}

/** A loaded portrait: its image and which of the choices it is. */
export interface LoadedPortrait {
  src: string;
  at: number;
}

/**
 * Whether a style's failure says it can't be had (a 4xx: no such portrait, not
 * a usable image) rather than that this attempt failed (offline, rate limited,
 * the server or fanart.tv not answering: a 429 or a 5xx).
 */
const unavailable = (err: unknown) =>
  err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 429;

/**
 * The first of `choices` from index `from` that `load` answers, or null when
 * none can be had (the monogram stays). Any failed style moves on to the next,
 * but when none loads and one failed only for now, the look fails rather than
 * answering null, so it is asked again (the next mount or focus) instead of
 * being kept as "no portrait" for the hour. An aborted `signal` (the circle
 * unmounted) ends it at once.
 */
export async function firstPortrait(
  choices: readonly PortraitChoice[],
  from: number,
  load: (c: PortraitChoice) => Promise<string>,
  signal?: AbortSignal,
): Promise<LoadedPortrait | null> {
  let failed: { err: unknown } | undefined;
  for (let at = from; at < choices.length; at++) {
    try {
      return { src: await load(choices[at]), at };
    } catch (err) {
      if (signal?.aborted) throw err;
      if (!unavailable(err)) failed ??= { err };
    }
  }
  if (failed) throw failed.err;
  return null;
}
