import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { ChevronDown, Loader2, Merge } from 'lucide-react';
import type { MergeSuggestion, PersonField } from '@/api/types';
import { Notice } from '@/components/notice';
import { Button, buttonVariants } from '@/components/ui/button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu';
import { counted, formatList } from '@/lib/format';
import { otherSpellings } from './people-model';
import { useMerge } from './use-merge';

/**
 * Spellings that look like one person, one notice each, with the merge that
 * rewrites the other spellings to the suggested one (Authors and Narrators).
 */
export function MergeSuggestions({
  field,
  suggestions,
  libraryId,
}: {
  field: PersonField;
  suggestions: MergeSuggestion[];
  libraryId?: number;
}) {
  const { merging, merge } = useMerge(field, libraryId);
  if (suggestions.length === 0) return null;

  return (
    <div className="mb-6 flex flex-col gap-3">
      {suggestions.map((s) => (
        <SuggestionNotice
          key={s.names.join('\u0000')}
          suggestion={s}
          merging={merging}
          merge={merge}
        />
      ))}
    </div>
  );
}

/**
 * One suggestion: "Merge into <name>" names the result, and "Use another
 * spelling" picks which of the names the others become (server#672).
 */
function SuggestionNotice({
  suggestion: s,
  merging,
  merge,
}: {
  suggestion: MergeSuggestion;
  merging: string | null;
  merge: (target: string, sources: string[]) => Promise<void>;
}) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  // Only the admin's pick is held: until then the target follows the server's
  // suggestion, which a later answer can change for the same names (the key).
  const [picked, setPicked] = useState<string>();
  const target = picked ?? s.suggested;
  const others = otherSpellings(s, target);
  const busy = merging === target;
  return (
    <Notice
      tone="info"
      icon={Merge}
      title={t('people-merge.title', {
        count: others.length,
        names: formatList(
          others.map((name) => t('people-merge.quoted', { name })),
          lang,
        ),
        suggested: target,
      })}
      actions={
        <>
          <Button size="sm" disabled={merging !== null} onClick={() => void merge(target, others)}>
            {busy ? <Loader2 className="animate-spin" aria-hidden="true" /> : null}
            {busy ? t('people-merge.merging') : t('people-merge.into', { name: target })}
          </Button>
          <DropdownMenu>
            <DropdownMenuTrigger
              className={buttonVariants({ variant: 'ghost', size: 'sm' })}
              disabled={merging !== null}
            >
              {t('people-merge.spelling')}
              <ChevronDown aria-hidden="true" />
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              <DropdownMenuRadioGroup value={target} onValueChange={(v: string) => setPicked(v)}>
                {s.names.map((name) => (
                  <DropdownMenuRadioItem key={name} value={name} closeOnClick>
                    {name}
                  </DropdownMenuRadioItem>
                ))}
              </DropdownMenuRadioGroup>
            </DropdownMenuContent>
          </DropdownMenu>
        </>
      }
    >
      {/* The count is the suggested spelling's others; another target's isn't known. */}
      {target === s.suggested
        ? t('people-merge.body', counted(s.other_books, lang))
        : t('people-merge.bodyPicked')}
    </Notice>
  );
}
