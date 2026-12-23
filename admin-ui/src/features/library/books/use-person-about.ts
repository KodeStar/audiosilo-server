import { useEffect, useState } from 'react';
import { usePersonProfile, usePortraitIndex, type CreditedPerson } from '@/api/hooks';
import { findPortraits, portraitKey } from '@/lib/portrait-model';
import { personAbout, type PersonAbout } from './books-model';

/** How long the books wait for the header over them: past it they show, and it comes when it comes. */
export const HOLD_LIST_MS = 1000;

/**
 * What the header over one person's books shows (personAbout), `pending` while
 * their profile is still asked for. `holdList` asks the page to keep the books
 * back meanwhile, for at most HOLD_LIST_MS, so that a header doesn't push them
 * down after they show. Nothing shows while the server doesn't offer
 * descriptions, a portrait included.
 */
export function usePersonAbout(person: CreditedPerson | undefined): {
  about: PersonAbout | undefined;
  pending: boolean;
  holdList: boolean;
} {
  const { on, profile, pending } = usePersonProfile(person);
  // Only what the Authors or Narrators screen loaded: the profile has them too.
  const index = usePortraitIndex(false);
  const known = person && findPortraits(index, person.name, person.role);

  // Whose profile took too long, so the next person's gets its own wait.
  const who = person && portraitKey(person.name, person.role);
  const [late, setLate] = useState<string>();
  useEffect(() => {
    if (!pending) return;
    const timer = window.setTimeout(() => setLate(who), HOLD_LIST_MS);
    return () => window.clearTimeout(timer);
  }, [pending, who]);

  return {
    about: on ? personAbout(profile, known) : undefined,
    pending,
    holdList: pending && late !== who,
  };
}
