import { useEffect, useId, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { Bot, Hourglass, Sparkles } from 'lucide-react';
import { useServerInfo } from '@/api/hooks';
import type { BridgeEstimate, BridgeEstimateSeries, SeriesBook } from '@/api/types';
import { FactList } from '@/components/fact-list';
import { Notice } from '@/components/notice';
import { QueryError } from '@/components/query-error';
import { Checkbox } from '@/components/ui/checkbox';
import { Dialog, DialogBody, DialogContent, DialogFormFooter } from '@/components/ui/dialog';
import { FormError } from '@/components/ui/field';
import { RadioCards } from '@/components/ui/radio-cards';
import { refKey } from '@/lib/book-route';
import { formatHours, formatNumber, formatUsd } from '@/lib/format';
import { say } from '@/lib/phrase';
import { cn } from '@/lib/utils';
import { toast } from '@/lib/toast';
import {
  contributeOffered,
  defaultSeriesChoice,
  describeCandidates,
  describePlan,
  destinationKey,
  estimateView,
  generatePlan,
  planEstimate,
  replaceWarning,
  seriesChoiceBooks,
  seriesChoices,
  seriesSentence,
  type Contribute,
  type SeriesChoice,
} from './generate-model';
import {
  ClampedName,
  ContributeSwitch,
  ForBooks,
  lengthRow,
  NoEstimate,
  NotWritableNotice,
  OfflineNotice,
} from './generate-parts';
import {
  queueGenerateRun,
  queueReport,
  requestTitle,
  skipNotes,
  useGenerateEstimate,
} from './use-generate';

/**
 * Generate characters and recaps for one book: what it will read (the audio,
 * or the ebook found beside it), the transcription and agent cost the Bridge's
 * history predicts, where the results appear, a contribute choice (offered only
 * while the contributions module is on and the Bridge can contribute, and then
 * on by default: Phase 2b; otherwise this server only), and its series around
 * it (server#638): each book's state, a choice of the missing books up to this
 * one, the whole series or this book alone (queued in reading order), one
 * sentence on what the run builds on, and the missing descriptions to write
 * after. Nothing can be queued while the Bridge can't write to the library. The Bridge going offline
 * while it is open (`offline`) doesn't close it: it says so, and what is queued
 * waits for the Bridge.
 */
export function GenerateDialog({
  open,
  onOpenChange,
  book,
  regenerate,
  offline = false,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  book: { library_id: number; path: string; title: string };
  regenerate: boolean;
  offline?: boolean;
}) {
  const { t } = useTranslation();
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={regenerate ? t('bridge.generate.dialogRegen') : t('bridge.generate.dialog')}
        description={<ClampedName>{book.title || book.path}</ClampedName>}
        icon={Sparkles}
        tone="community"
      >
        {open ? (
          <GenerateForm book={book} offline={offline} onDone={() => onOpenChange(false)} />
        ) : null}
      </DialogContent>
    </Dialog>
  );
}

function GenerateForm({
  book,
  offline,
  onDone,
}: {
  book: { library_id: number; path: string; title: string };
  offline: boolean;
  onDone: () => void;
}) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const qc = useQueryClient();
  const server = useServerInfo().data;
  // The full estimate: the dialog quotes its source, series and cost.
  const estimate = useGenerateEstimate(book.library_id, book.path, true, { brief: false });
  const [contribute, setContribute] = useState<Contribute>('issue');
  const [choice, setChoice] = useState<SeriesChoice>();
  const [describe, setDescribe] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const e = estimate.data;
  const series = e?.series ?? undefined;
  const seriesChoice = choice ?? defaultSeriesChoice(series?.books ?? []);
  const chosen = seriesChoiceBooks(series?.books ?? [], seriesChoice);
  const candidates = e ? describeCandidates(e) : [];
  const describeBooks = describe ? candidates : [];
  // Contributing only while the module is on and the Bridge can (the server
  // refuses it otherwise).
  const canContribute = contributeOffered(server, Boolean(e?.can_contribute));
  const contributeAs: Contribute = canContribute ? contribute : 'local';
  const plan = generatePlan([...chosen.before, book, ...chosen.after], contributeAs);
  const describeJobs = describePlan(describeBooks);
  const canConfirm = e !== undefined && !estimateView(e).notWritable;

  const submit = async (ev: React.FormEvent) => {
    ev.preventDefault();
    if (!canConfirm || busy) return;
    setBusy(true);
    setError(undefined);
    // A book whose chapters are being found is passed over: its generate job is
    // queued once that has finished, reusing the transcription.
    const out = await queueGenerateRun(qc, plan, describeJobs);
    setBusy(false);
    const failed = queueReport(out, plan.length + describeJobs.length, t, lang);
    if (failed !== undefined) {
      setError(failed);
      return;
    }
    const titles = new Map([...(series?.books ?? []), book].map((b) => [refKey(b), b.title]));
    const notes = skipNotes(out, t, lang, (req) => requestTitle(titles, req)).join(' ');
    toast.add(
      out.queued
        ? {
            title: t('bridge.generate.queued'),
            description:
              notes ||
              (out.queued > 1
                ? t('bridge.generate.queuedMany', {
                    count: out.queued,
                    n: formatNumber(out.queued, lang),
                  })
                : t('bridge.generate.queuedBody')),
            type: 'success',
          }
        : { title: t('bridge.queue.none'), description: notes },
    );
    onDone();
  };

  return (
    <form onSubmit={(ev) => void submit(ev)} className="contents" noValidate>
      <DialogBody className="flex flex-col gap-4">
        {estimate.isError ? (
          <QueryError
            title={t('bridge.generate.estimateError')}
            error={estimate.error}
            onRetry={() => void estimate.refetch()}
          />
        ) : !e ? (
          <div className="skel h-40 rounded-lg" role="status" aria-label={t('common.loading')} />
        ) : (
          <EstimateBody
            estimate={e}
            offline={offline}
            canContribute={canContribute}
            contribute={contributeAs}
            onContribute={setContribute}
            others={[...chosen.before, ...chosen.after]}
            series={
              series ? (
                <SeriesSection
                  series={series}
                  choice={seriesChoice}
                  onChoice={setChoice}
                  carryover={e.can_carryover}
                  skipped={chosen.busy.length}
                />
              ) : null
            }
            describeCount={candidates.length}
            describe={describe}
            onDescribe={setDescribe}
          />
        )}
        <FormError>{error}</FormError>
      </DialogBody>
      <DialogFormFooter
        busy={busy}
        disabled={!canConfirm}
        submitLabel={
          plan.length > 1
            ? t('bridge.generate.submitMany', {
                count: plan.length,
                n: formatNumber(plan.length, lang),
              })
            : t('bridge.generate.submit')
        }
      />
    </form>
  );
}

/** The estimate's facts, the choices, and what warns or stops. */
function EstimateBody({
  estimate,
  offline,
  canContribute,
  contribute,
  onContribute,
  others,
  series,
  describeCount,
  describe,
  onDescribe,
}: {
  estimate: BridgeEstimate;
  offline: boolean;
  canContribute: boolean;
  contribute: Contribute;
  onContribute: (value: Contribute) => void;
  /** The other books the run queues with this one (costed with it). */
  others: readonly SeriesBook[];
  series: React.ReactNode;
  describeCount: number;
  describe: boolean;
  onDescribe: (on: boolean) => void;
}) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const id = useId();
  const v = estimateView(estimate);
  // A generate job rewrites both files, one the community masks included (whose
  // book offers Generate, not Regenerate: server#218), and a hand-placed
  // summary-only recaps.json (server#616), so say so whenever it has any.
  const replaces = replaceWarning(estimate);
  // The figures quote every run the button queues: this book and the others
  // it takes with it, naming how many runs that is.
  const plan = planEstimate(estimate, others);
  return (
    <>
      {v.notWritable ? <NotWritableNotice /> : null}
      {offline ? <OfflineNotice /> : null}
      {v.agentNotReady ? (
        <Notice tone="warn" icon={Bot} title={t('bridge.generate.agentNotReady')}>
          {t('bridge.generate.agentNotReadyBody')}
        </Notice>
      ) : v.noFigures ? (
        <Notice tone="info" icon={Hourglass} title={t('bridge.generate.noFigures')}>
          {t('bridge.generate.noFiguresBody')}
        </Notice>
      ) : null}
      <FactList
        rows={[
          [
            t('bridge.generate.source'),
            v.ebook ? (
              <span className="flex flex-col">
                <span>{t('bridge.generate.sourceEbook')}</span>
                <span
                  className="font-mono text-[12px] font-normal text-muted-foreground"
                  title={v.ebook.path}
                >
                  {v.ebook.name}
                </span>
              </span>
            ) : (
              t('bridge.generate.sourceAudio')
            ),
          ],
          ...lengthRow(t, lang, estimate.duration_seconds),
          [
            t('bridge.generate.asr'),
            plan.asrHours === 0 ? (
              t('bridge.generate.asrNone')
            ) : plan.asrHours === null ? (
              <NoEstimate />
            ) : (
              <ForBooks count={plan.books}>
                {t('bridge.generate.about', { what: formatHours(plan.asrHours * 3600, lang) })}
              </ForBooks>
            ),
          ],
          [
            t('bridge.generate.cost'),
            plan.costUsd === null ? (
              <NoEstimate />
            ) : (
              <ForBooks count={plan.books}>
                {v.subscription
                  ? t('bridge.generate.costUsage', { cost: formatUsd(plan.costUsd, lang) })
                  : t('bridge.generate.about', { what: formatUsd(plan.costUsd, lang) })}
              </ForBooks>
            ),
          ],
          [t('bridge.generate.where'), t(destinationKey(contribute))],
        ]}
      />
      {v.subscription ? (
        <p className="text-[12.5px] text-muted-foreground">
          {t('bridge.generate.subscriptionNote')}
        </p>
      ) : null}
      {replaces ? <p className="text-[12.5px] text-muted-foreground">{t(replaces)}</p> : null}
      {canContribute ? <ContributeSwitch value={contribute} onChange={onContribute} /> : null}
      {series}
      {describeCount ? (
        <label
          htmlFor={`${id}-describe`}
          className="flex cursor-pointer items-start gap-2.5 rounded-lg border px-4 py-3"
        >
          <Checkbox
            id={`${id}-describe`}
            className="mt-0.5"
            checked={describe}
            onCheckedChange={(on) => onDescribe(on)}
          />
          <span className="flex min-w-0 flex-col gap-0.5">
            <span className="font-semibold">
              {t('bridge.generate.describeToo', {
                count: describeCount,
                n: formatNumber(describeCount, lang),
              })}
            </span>
            <span className="text-[12.5px] text-muted-foreground">
              {t('bridge.generate.describeTooBody')}
            </span>
          </span>
        </label>
      ) : null}
    </>
  );
}

const SERIES_STATES: ReadonlySet<string> = new Set<SeriesBook['state']>([
  'done',
  'queued',
  'generating',
  'waiting',
  'busy',
  'missing',
  'unknown',
]);

/**
 * Each state's label in the series list (a done book's by where its recaps come
 * from); a state from a newer server reads as one that couldn't be checked.
 */
function stateKey(b: SeriesBook): string {
  if (b.state === 'done' && b.recaps_from === 'community')
    return 'bridge.generate.series.state.doneCommunity';
  const state = SERIES_STATES.has(b.state) ? b.state : 'unknown';
  return `bridge.generate.series.state.${state}`;
}

/**
 * The book's series around it (server#638): each book with its state, the
 * choice of what to queue when there is one, how many busy books the choice
 * passes over, and the sentence on what the run builds on (`carryover`: the
 * Bridge builds on community recaps).
 */
function SeriesSection({
  series,
  choice,
  onChoice,
  carryover,
  skipped,
}: {
  series: BridgeEstimateSeries;
  choice: SeriesChoice;
  onChoice: (c: SeriesChoice) => void;
  carryover: boolean;
  /** The busy books the choice passes over (seriesChoiceBooks), counted apart. */
  skipped: number;
}) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const choices = seriesChoices(series.books);
  const count = (c: SeriesChoice) => {
    const { before, after } = seriesChoiceBooks(series.books, c);
    return before.length + after.length;
  };
  const listRef = useRef<HTMLOListElement>(null);
  useEffect(() => {
    // Only the list scrolls, by the least that shows the row (the books
    // before it stay in view): scrollIntoView would scroll the dialog's body
    // too, opening it past the cost when the series sits below the fold.
    const list = listRef.current;
    const row = list?.querySelector('[aria-current]');
    if (!list || !row) return;
    const r = row.getBoundingClientRect();
    const l = list.getBoundingClientRect();
    // The dialog opens with a zoom, so the rects are scaled: turn on-screen
    // pixels back into the list's own (scrollTop) pixels.
    const scale = l.height > 0 ? list.offsetHeight / l.height : 1;
    if (r.top < l.top) list.scrollTop += (r.top - l.top) * scale;
    else if (r.bottom > l.bottom) list.scrollTop += (r.bottom - l.bottom) * scale;
  }, []);
  const more = (key: string) => <li className="ml-10 text-muted-foreground">{t(key)}</li>;
  return (
    <section
      className="flex flex-col gap-2.5 rounded-lg border px-4 py-3"
      aria-label={t('bridge.generate.series.title', { name: series.name })}
    >
      <span className="font-semibold">
        {t('bridge.generate.series.title', { name: series.name })}
      </span>
      {/* A long series scrolls, this book brought into view. */}
      <ol ref={listRef} className="flex max-h-60 flex-col gap-0.5 overflow-y-auto text-[12.5px]">
        {series.more_before ? more('bridge.generate.series.moreBefore') : null}
        {series.books.map((b) => (
          <li
            key={b.path}
            className={cn('flex min-w-0 gap-2', b.current && 'font-semibold')}
            aria-current={b.current ? 'true' : undefined}
          >
            <span className="w-8 shrink-0 text-right text-muted-foreground tabular-nums">
              {b.series_index}
            </span>
            <span className="min-w-0 flex-1 [overflow-wrap:anywhere]">
              {b.title || b.path}
              {b.current ? (
                <span className="text-muted-foreground">
                  {' '}
                  · {t('bridge.generate.series.current')}
                </span>
              ) : null}
            </span>
            <span className="shrink-0 text-muted-foreground">{t(stateKey(b))}</span>
          </li>
        ))}
        {series.more_after ? more('bridge.generate.series.moreAfter') : null}
      </ol>
      {choices.length ? (
        <RadioCards
          label={t('bridge.generate.series.choice')}
          value={choice}
          onValueChange={onChoice}
          options={choices.map((c) => {
            const n = count(c);
            return {
              value: c,
              title: t(`bridge.generate.series.${c}`),
              description: t(`bridge.generate.series.${c}Body`, {
                count: n,
                n: formatNumber(n, lang),
              }),
            };
          })}
        />
      ) : null}
      {skipped ? (
        <p className="text-[12.5px] text-muted-foreground">
          {t('bridge.generate.series.skipped', {
            count: skipped,
            n: formatNumber(skipped, lang),
          })}
        </p>
      ) : null}
      <p className="text-[12.5px]">
        {say(t, seriesSentence(series.books, choice, carryover), lang)}
      </p>
    </section>
  );
}
