import { useState, type ReactNode } from 'react';
import { Mic } from 'lucide-react';
import { usePortrait, usePortraitIndex, type CreditedPerson } from '@/api/hooks';
import {
  findPortraits,
  portraitSize,
  portraitVersions,
  type PortraitSet,
} from '@/lib/portrait-model';
import { useInView } from '@/lib/use-in-view';

interface CircleProps {
  /** The circle's rendered width in CSS pixels: the thumbnail size is picked from it. */
  size: number;
  /** The round monogram or icon: under the portrait until it loads, and alone without one. */
  children: ReactNode;
}

/** An author's or narrator's circle, their portrait looked up by the name the people aggregate spells. */
export function PersonPortrait({ name, role, ...circle }: CreditedPerson & CircleProps) {
  return <PortraitCircle person={findPortraits(usePortraitIndex(), name, role)} {...circle} />;
}

/**
 * A person's circle: their community portrait (painted, else engraved, else
 * flat) over `children` when there is one, else just `children`. The portrait
 * is asked for once the circle nears the viewport, and is decorative (alt=""):
 * the name is shown as text.
 */
export function PortraitCircle({
  person,
  size,
  children,
}: CircleProps & { person: PortraitSet | undefined }) {
  const [ref, seen] = useInView<HTMLSpanElement>();
  return (
    <span ref={person ? ref : undefined} className="relative block shrink-0 rounded-full">
      {children}
      {person ? (
        <PortraitImage
          key={`${person.person_id}/${portraitVersions(person)}`}
          person={person}
          size={size}
          seen={seen}
        />
      ) : null}
    </span>
  );
}

/** A narrator's circle without a portrait: the mic. */
export function MicCircle({ size }: { size: number }) {
  return (
    <span
      className="grid shrink-0 place-items-center rounded-full bg-muted text-muted-foreground"
      style={{ width: size, height: size }}
      aria-hidden="true"
    >
      <Mic className="size-[43%]" />
    </span>
  );
}

function PortraitImage({
  person,
  size,
  seen,
}: {
  person: PortraitSet;
  size: number;
  seen: boolean;
}) {
  // Which style to start from: an image that fails to decode moves past its own.
  const [from, setFrom] = useState(0);
  const px = portraitSize(size, window.devicePixelRatio);
  const hit = usePortrait(person, px, from, seen).data;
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
