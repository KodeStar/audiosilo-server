import { useState, type ReactNode } from 'react';
import { usePortrait, usePortraitIndex } from '@/api/hooks';
import type { PersonField, PersonPortraits } from '@/api/types';
import { findPortraits, portraitSize, portraitVersions } from '@/lib/portrait-model';
import { cn } from '@/lib/utils';

export interface PersonPortraitProps {
  /** The name exactly as the people aggregate spells it. */
  name: string;
  role: PersonField;
  /** The circle's rendered width in CSS pixels: the thumbnail size is picked from it. */
  size: number;
  className?: string;
  /** The round monogram or icon: under the portrait until it loads, and alone without one. */
  children: ReactNode;
}

/**
 * An author's or narrator's circle: their community portrait (painted, else
 * engraved, else flat) over `children` when the server has one, else just
 * `children`. The portrait is decorative (alt=""): the name is shown as text.
 */
export function PersonPortrait({ name, role, size, className, children }: PersonPortraitProps) {
  const person = findPortraits(usePortraitIndex().data, name, role);
  return (
    <span className={cn('relative block shrink-0 rounded-full', className)}>
      {children}
      {person ? (
        <PortraitImage
          key={`${person.person_id}/${portraitVersions(person)}`}
          person={person}
          size={size}
        />
      ) : null}
    </span>
  );
}

function PortraitImage({ person, size }: { person: PersonPortraits; size: number }) {
  // Which style to start from: an image that fails to decode moves past its own.
  const [from, setFrom] = useState(0);
  const px = portraitSize(size, window.devicePixelRatio);
  const hit = usePortrait(person, px, from).data;
  if (!hit) return null;
  return (
    <img
      src={hit.src}
      alt=""
      decoding="async"
      className="absolute inset-0 size-full rounded-full object-cover"
      onError={() => setFrom(hit.at + 1)}
    />
  );
}
