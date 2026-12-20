import type { TFunction } from 'i18next';
import { useTranslation } from 'react-i18next';
import { CircleCheck, TriangleAlert } from 'lucide-react';
import type { BridgeJob } from '@/api/types';
import { ProgressBar } from '@/components/progress-bar';
import {
  formatDuration,
  formatList,
  formatNumber,
  formatPercent,
  formatRelative,
  formatUsd,
} from '@/lib/format';
import {
  bridgeJobLink,
  cancelledView,
  coverageDown,
  generateProgress,
  generateResult,
  KIND_CONTRIBUTE,
  KIND_CORRECT,
  KIND_DESCRIBE,
  KIND_DETECT,
  KIND_GENERATE,
  KIND_READALONG,
  parkHint,
  parkKey,
  READALONG_ALIGNING,
  readalongFailure,
  roundEta,
  stageLabel,
  type GenerateResult,
} from './generate-model';
import { ExternalTextLink } from './generate-parts';
import { isOpen, progressCount, progressText } from './bridge-model';

/**
 * Where a `sidecars.generate` (or `sidecars.describe`, `chapters.detect`,
 * `sidecars.contribute`, `meta.correct` or `readalong.align`) job stands, in a few lines: while it
 * works, the stage, the count, the ETA and the cost so far (with a bar when
 * there is a count), or that it waits its turn for speech recognition; parked, why and the hint, with a link into the Bridge's
 * own page; done, what it made (a generate job's description outcome too, the
 * community issues a share filed, a correction's issue and which fields apply
 * by themselves); failed, the error. The book page's Community card and the
 * Bridge page's job rows both show a job this way.
 */
export function GenerateStatus({ job, uiUrl }: { job: BridgeJob; uiUrl?: string }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const p = generateProgress(job.progress);

  if (job.state === 'done') {
    const r = generateResult(job.result);
    const made = madeLines(t, lang, job.kind, r);
    const facts = [
      made.length ? formatList(made, lang) : t('bridge.generate.doneNoCounts'),
      r?.costUsd !== undefined
        ? t('bridge.generate.costTotal', { cost: formatUsd(r.costUsd, lang) })
        : undefined,
      job.finished_at
        ? t('bridge.generate.finished', { when: formatRelative(job.finished_at, lang) })
        : undefined,
    ].filter(Boolean);
    return (
      <div className="flex flex-col gap-1">
        <p className="flex items-start gap-1.5 text-[12.5px] text-success">
          <CircleCheck className="mt-px size-[15px] shrink-0" aria-hidden="true" />
          <span className="text-foreground">{facts.join(' · ')}</span>
        </p>
        {job.kind === KIND_GENERATE && r?.description === false ? (
          <p className="text-[12.5px] text-muted-foreground [overflow-wrap:anywhere]">
            {r.descriptionError
              ? t('bridge.generate.noDescription', { reason: r.descriptionError })
              : t('bridge.generate.noDescriptionPlain')}
          </p>
        ) : null}
        {job.kind === KIND_GENERATE && r?.shareSkipped ? (
          <p className="text-[12.5px] text-muted-foreground">
            {t(`bridge.generate.shareSkipped.${r.shareSkipped}`, {
              defaultValue: t('bridge.generate.shareSkippedPlain'),
            })}
          </p>
        ) : null}
        {job.kind === KIND_CONTRIBUTE && r?.covered?.length ? (
          <p className="text-[12.5px] text-muted-foreground">
            {t('bridge.share.covered', {
              what: formatList(
                r.covered.map((w) => t(`bridge.generate.offered.${w}`, { defaultValue: w })),
                lang,
              ),
            })}
          </p>
        ) : null}
        {job.kind === KIND_CORRECT && r ? <CorrectionFields t={t} lang={lang} result={r} /> : null}
        {r?.issue ? (
          <ExternalTextLink href={r.issue.url} className="self-start">
            {r.issue.number
              ? t('bridge.correct.issueNumber', { n: r.issue.number })
              : t('bridge.correct.issue')}
          </ExternalTextLink>
        ) : null}
        {r?.contributed.map((c) => (
          <ExternalTextLink key={c.what} href={c.url}>
            {t('bridge.generate.contributed', {
              what: t(`bridge.generate.offered.${c.what}`, { defaultValue: c.what }),
            })}
          </ExternalTextLink>
        ))}
      </div>
    );
  }

  if (job.state === 'failed') {
    // A read-along refusal in words that say what to do (S265-CARD); any
    // other error as the Bridge wrote it.
    const failure =
      job.kind === KIND_READALONG
        ? readalongFailure(job.error, generateResult(job.result))
        : undefined;
    const refused = failure && 'key' in failure ? failure : undefined;
    const text = refused
      ? t(refused.key, { percent: formatPercent(refused.percent, lang) })
      : failure && 'text' in failure
        ? failure.text
        : job.error;
    if (!text) return null;
    return (
      <div className="flex flex-col gap-1 text-[12.5px] [overflow-wrap:anywhere]">
        <p className="text-destructive">{text}</p>
        {refused?.warning ? <p className="text-muted-foreground">{refused.warning}</p> : null}
      </div>
    );
  }

  if (job.state === 'cancelled') return <CancelledStatus job={job} />;

  if (job.state === 'needs_attention') {
    const link = bridgeJobLink(uiUrl, job.id);
    const park = p.park;
    // The hint says what to do; without one, the park message (the job's error) does.
    const hint = parkHint(park?.code, park?.hint, job.error);
    return (
      <div className="flex flex-col gap-1.5 rounded-lg border border-[color-mix(in_oklab,var(--warning)_30%,var(--border))] bg-warning-soft/40 px-3 py-2.5">
        <p className="flex items-start gap-1.5 text-[12.5px] font-semibold">
          <TriangleAlert className="mt-px size-[15px] shrink-0 text-warning" aria-hidden="true" />
          <span>
            {park ? t(parkKey(park.code), { code: park.code }) : t('bridge.state.needs_attention')}
          </span>
        </p>
        {hint ? (
          <p className="text-[12.5px] text-muted-foreground [overflow-wrap:anywhere]">{hint}</p>
        ) : null}
        {park?.retryAt ? (
          <p className="text-[12.5px] text-muted-foreground">
            {/* Once the time has passed the Bridge is retrying: never "tries again ... ago". */}
            {Date.parse(park.retryAt) > Date.now()
              ? t('bridge.generate.retryAt', { when: formatRelative(park.retryAt, lang) })
              : t('bridge.generate.retrying')}
          </p>
        ) : null}
        {link ? (
          <ExternalTextLink href={link} className="self-start">
            {t('bridge.generate.openInBridge')}
          </ExternalTextLink>
        ) : null}
      </div>
    );
  }

  if (!isOpen(job.state)) return null;

  // Queued: nothing has started; say so rather than a stage.
  const label = p.stage ? stageLabel(p.stage) : undefined;
  // A read-along lining up the text: the message the Bridge sent last is the
  // transcription's ("Transcribing (1 of 2)"), so it isn't shown (S265-CARD).
  const aligning = job.kind === KIND_READALONG && p.stage === READALONG_ALIGNING;
  const stage =
    job.state === 'queued'
      ? t('bridge.generate.waiting')
      : p.wait
        ? t(p.wait.key, p.wait.values)
        : label
          ? t(label.key, { defaultValue: label.fallback })
          : t('bridge.generate.starting');
  const facts = [
    stage,
    progressCount(t, p, undefined, lang),
    p.etaSeconds
      ? t('bridge.generate.eta', { time: formatDuration(roundEta(p.etaSeconds), lang) })
      : undefined,
    p.costUsd !== undefined
      ? t('bridge.generate.costSoFar', { cost: formatUsd(p.costUsd, lang) })
      : undefined,
  ].filter(Boolean);
  return (
    <div className="flex flex-col gap-1.5">
      <p className="text-[12.5px] text-muted-foreground tabular-nums" aria-live="polite">
        <span className="font-semibold text-foreground">{facts[0]}</span>
        {facts.length > 1 ? ` · ${facts.slice(1).join(' · ')}` : null}
      </p>
      {p.message && p.message !== p.stage && !aligning ? (
        <p className="text-[12px] text-subtle-foreground [overflow-wrap:anywhere]">
          {progressText(t, { text: p.message, said: p.said }, lang)}
        </p>
      ) : null}
      {p.total ? <ProgressBar fraction={(p.done ?? 0) / p.total} /> : null}
    </div>
  );
}

/** A filed correction's fields, by who applies them (the server's field names, worded). */
function CorrectionFields({
  t,
  lang,
  result: r,
}: {
  t: TFunction;
  lang: string;
  result: GenerateResult;
}) {
  const names = (fields: string[]) =>
    formatList(
      fields.map((f) => t(`book.field.${f}`, { defaultValue: f })),
      lang,
    );
  return (
    <>
      {r.auto?.length ? (
        <p className="text-[12.5px] text-muted-foreground">
          {t('bridge.correct.autoFields', { fields: names(r.auto) })}
        </p>
      ) : null}
      {r.maintainer?.length ? (
        <p className="text-[12.5px] text-muted-foreground">
          {t('bridge.correct.maintainerFields', { fields: names(r.maintainer) })}
        </p>
      ) : null}
    </>
  );
}

/** What a done job made, a line each, by its kind. */
function madeLines(t: TFunction, lang: string, kind: string, r: GenerateResult | null): string[] {
  switch (kind) {
    case KIND_CONTRIBUTE:
      return [r?.contributed.length ? t('bridge.share.done') : t('bridge.share.nothing')];
    case KIND_CORRECT:
      return [
        r?.changes !== undefined
          ? t('bridge.correct.done', { count: r.changes, n: formatNumber(r.changes, lang) })
          : t('bridge.correct.donePlain'),
      ];
    case KIND_DESCRIBE:
      return [t('bridge.describe.done')];
    case KIND_READALONG:
      return [
        r?.coverage !== undefined
          ? t('bridge.readalong.done', {
              percent: formatPercent(coverageDown(r.coverage), lang),
            })
          : t('bridge.readalong.donePlain'),
        r?.transcribed === false ? t('bridge.readalong.reused') : undefined,
      ].filter((s): s is string => Boolean(s));
    case KIND_DETECT:
      return [
        r?.chapters !== undefined
          ? t('bridge.detect.chapters', { count: r.chapters, n: formatNumber(r.chapters, lang) })
          : t('bridge.detect.done'),
      ];
    default:
      return [
        r?.characters !== undefined
          ? t('bridge.generate.characters', {
              count: r.characters,
              n: formatNumber(r.characters, lang),
            })
          : undefined,
        r?.recaps !== undefined
          ? t('bridge.generate.recaps', { count: r.recaps, n: formatNumber(r.recaps, lang) })
          : undefined,
        r?.description ? t('bridge.generate.descriptionMade') : undefined,
      ].filter((s): s is string => Boolean(s));
  }
}

/**
 * A cancelled job (any kind): the server's reason when it cancelled the job
 * itself (a book moved onto another job of its kind, say); an admin's cancel
 * says so and any other reads a plain "Cancelled", each with the park it was
 * waiting in, in the words the parked row used. The job's raw error (a
 * supervisor's text) is never shown (BRIDGE-02).
 */
export function CancelledStatus({ job }: { job: BridgeJob }) {
  const { t } = useTranslation();
  const v = cancelledView(job);
  if (v.reason) {
    return (
      <p className="text-[12.5px] text-muted-foreground [overflow-wrap:anywhere]">{v.reason}</p>
    );
  }
  return (
    <div className="flex flex-col gap-0.5 text-[12.5px] text-muted-foreground">
      <p>{t(v.byAdmin ? 'bridge.jobs.cancelledByAdmin' : 'bridge.jobs.cancelledOther')}</p>
      {v.park ? (
        <p className="[overflow-wrap:anywhere]">
          {t('bridge.jobs.cancelledPark', {
            reason: t(parkKey(v.park.code), { code: v.park.code }),
          })}
        </p>
      ) : null}
      {v.park?.hint ? <p className="[overflow-wrap:anywhere]">{v.park.hint}</p> : null}
    </div>
  );
}
