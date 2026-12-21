import type { ThumbSize } from '@/api/client';
import type {
  PersonField,
  PersonPortraits,
  PersonPortraitsResponse,
  PortraitStyle,
} from '@/api/types';

// Community portraits over the monograms of the Authors and Narrators screens
// (capability person_portraits). The style order is fixed: the player's
// default first (painted), and the console has no setting of its own.

/** The order a person's portrait styles are tried in. */
export const PORTRAIT_ORDER: readonly PortraitStyle[] = ['painted', 'engraved', 'flat'];

/** The thumbnail sizes GET /meta/portrait makes (handlers thumbSizes), smallest first. */
const PORTRAIT_SIZES: readonly ThumbSize[] = [96, 160, 320, 640];

/** GET /people/portraits by name and role (portraitKey). */
export type PortraitIndex = ReadonlyMap<string, PersonPortraits>;

/**
 * The lookup key of a name in a role. The name is the server's exactly (both
 * the people aggregates and /people/portraits split credits with names.Split),
 * and the role matters: a narrator's face never shows on a same-named author.
 */
const portraitKey = (name: string, role: PersonField) => `${role}\0${name}`;

export function indexPortraits(res: PersonPortraitsResponse): PortraitIndex {
  return new Map((res.people ?? []).map((p) => [portraitKey(p.name, p.role), p]));
}

export function findPortraits(
  index: PortraitIndex | undefined,
  name: string,
  role: PersonField,
): PersonPortraits | undefined {
  return index?.get(portraitKey(name, role));
}

/** A style a person has a portrait in, with its content version (the URL's v). */
export interface PortraitChoice {
  style: PortraitStyle;
  v: string;
}

/** The styles a person has a portrait in, in PORTRAIT_ORDER. */
export function portraitChoices(p: PersonPortraits | undefined): PortraitChoice[] {
  if (!p) return [];
  return PORTRAIT_ORDER.flatMap((style) => {
    const v = p.portraits?.[style];
    return v ? [{ style, v }] : [];
  });
}

/** One string of a person's versions in every style: a new portrait is a new key. */
export function portraitVersions(p: PersonPortraits): string {
  return PORTRAIT_ORDER.map((s) => p.portraits?.[s] ?? '').join('/');
}

/**
 * The smallest thumbnail at least `rendered` CSS pixels across on a screen of
 * `dpr` device pixels per CSS pixel (the largest when none is).
 */
export function portraitSize(rendered: number, dpr: number): ThumbSize {
  const want = rendered * (dpr > 0 ? dpr : 1);
  return PORTRAIT_SIZES.find((s) => s >= want) ?? PORTRAIT_SIZES[PORTRAIT_SIZES.length - 1];
}

/** A loaded portrait: its image and which of the choices it is. */
export interface LoadedPortrait {
  src: string;
  at: number;
}

/**
 * The first of `choices` from index `from` that `load` answers, or null when
 * every one fails (the monogram stays). A style that can't be had (the server
 * couldn't fetch it, or it is gone) moves on to the next.
 */
export async function firstPortrait(
  choices: readonly PortraitChoice[],
  from: number,
  load: (c: PortraitChoice) => Promise<string>,
): Promise<LoadedPortrait | null> {
  for (let at = from; at < choices.length; at++) {
    try {
      return { src: await load(choices[at]), at };
    } catch {
      // the next style
    }
  }
  return null;
}
