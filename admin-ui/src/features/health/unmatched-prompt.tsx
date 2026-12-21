import { Link } from '@tanstack/react-router';
import { useTranslation } from 'react-i18next';
import { ExternalLink, Sparkles } from 'lucide-react';
import { useIssues, useMatchRuns } from '@/api/hooks';
import { Notice } from '@/components/notice';
import { buttonVariants } from '@/components/ui/button';
import { counted } from '@/lib/format';
import { matchingNewBooks } from './bulk-match-model';

/**
 * "N books not matched - Match automatically" (server#370), for the pages an
 * admin looks at first (Overview, Library > Books). It counts what Health's
 * Not matched category counts (the same summary: ignored books are left out)
 * and opens that category, where the card says what a run sends before it
 * starts. A waiting or working automatic batch shows its status here instead.
 * The server omits the category while metadata is off. `newTab` opens Health
 * in a new tab, for a page that must stay open (the setup flow's abs step), and
 * says so (an ExternalLink icon, "opens in a new tab" in its name).
 */
export function UnmatchedPrompt({ className, newTab }: { className?: string; newTab?: boolean }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const issues = useIssues();
  const unmatched = issues.data?.categories.find((c) => c.kind === 'unmatched');
  const runs = useMatchRuns(Boolean(unmatched));
  if (!unmatched || runs.isPending) return null;
  if (matchingNewBooks(runs.data?.auto_match)) {
    return (
      <Notice
        tone="info"
        icon={Sparkles}
        className={className}
        role="status"
        title={t('health.bulkMatch.matchingNew')}
      />
    );
  }
  if (!unmatched.count) return null;
  return (
    <Notice
      tone="info"
      icon={Sparkles}
      className={className}
      title={t('health.unmatchedPrompt.title', counted(unmatched.count, lang))}
      actions={
        <Link
          to="/health/{-$section}"
          params={{ section: undefined }}
          search={{ issue: 'unmatched' }}
          {...(newTab
            ? {
                target: '_blank',
                rel: 'noreferrer',
                'aria-label': `${t('health.bulkMatch.title')} ${t('common.newTab')}`,
              }
            : {})}
          className={buttonVariants({ variant: 'outline', size: 'sm' })}
        >
          <Sparkles aria-hidden="true" />
          {t('health.bulkMatch.title')}
          {newTab ? <ExternalLink aria-hidden="true" /> : null}
        </Link>
      }
    >
      {t('health.unmatchedPrompt.body')}
    </Notice>
  );
}
