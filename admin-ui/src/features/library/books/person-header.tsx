import { useId } from 'react';
import { useTranslation } from 'react-i18next';
import type { CreditedPerson } from '@/api/hooks';
import { Monogram } from '@/components/monogram';
import { MicCircle, PortraitCircle } from '@/components/person-portrait';
import { cn } from '@/lib/utils';
import type { PersonAbout } from './books-model';
import { useIsPhone } from './use-layout';

/**
 * Who the books below are by, or read by: their portrait (else the monogram or
 * mic their tile has), name, role and community description. The description is
 * contributed text, so it is only ever rendered as text; while it is on its way
 * (`pending`) three lines hold its place.
 */
export function PersonHeader({
  person: { name, role },
  about: { portrait, description },
  pending,
  className,
}: {
  person: CreditedPerson;
  about: PersonAbout;
  pending: boolean;
  className?: string;
}) {
  const { t } = useTranslation();
  const id = useId();
  const size = useIsPhone() ? 88 : 148;
  const text = description ? (
    // Descriptions are written in English, whatever the console's language.
    <p lang="en" className="whitespace-pre-line [overflow-wrap:anywhere]">
      {description}
    </p>
  ) : pending ? (
    <div aria-hidden="true" className="flex flex-col gap-2.5 py-1">
      <span className="skel h-3.5 w-full" />
      <span className="skel h-3.5 w-full" />
      <span className="skel h-3.5 w-2/3" />
    </div>
  ) : null;

  return (
    <section
      aria-labelledby={id}
      className={cn(
        'grid grid-cols-[auto_minmax(0,1fr)] items-center gap-x-4 gap-y-3 md:gap-x-7 md:gap-y-2.5',
        className,
      )}
    >
      {/* On a wide screen the portrait stands beside both the name and the text. */}
      <div className={cn(text && 'md:row-span-2')}>
        <PortraitCircle person={portrait} size={size}>
          {role === 'author' ? <Monogram name={name} size={size} /> : <MicCircle size={size} />}
        </PortraitCircle>
      </div>
      <div className={cn('flex min-w-0 flex-col gap-1.5', text && 'md:self-end')}>
        <h2 id={id} className="display [overflow-wrap:anywhere]">
          {name}
        </h2>
        <p className="text-muted-foreground">{t(`books.col.${role}`)}</p>
      </div>
      {text ? (
        <div className="max-w-[68ch] text-[15px] leading-relaxed max-md:col-span-2 md:self-start">
          {text}
        </div>
      ) : null}
    </section>
  );
}
