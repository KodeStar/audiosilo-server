import { useId, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Link } from '@tanstack/react-router';
import { useTranslation } from 'react-i18next';
import { ExternalLink, Headphones, LibraryBig, Plus, Share2, Sparkles, Unlink } from 'lucide-react';
import { api } from '@/api/client';
import {
  invalidateIssues,
  settleBookEdit,
  useBookLibraries,
  useBookMeta,
  useLibraries,
  useServerInfo,
} from '@/api/hooks';
import type { AdminBookDetail, BookShare } from '@/api/types';
import { AvatarRing } from '@/components/avatar-ring';
import { ConfirmDialog } from '@/components/confirm-dialog';
import { Button } from '@/components/ui/button';
import { Card, CardHeader } from '@/components/ui/card';
import { formatNumber, formatPercent, formatRelative, progressFraction } from '@/lib/format';
import { toast } from '@/lib/toast';
import { cn } from '@/lib/utils';
import { DescribeSection } from '@/features/bridge/describe-section';
import { GenerateSection } from '@/features/bridge/generate-section';
import { ShareSection } from '@/features/bridge/share-section';
import { ProgressMenu } from '@/features/people/progress-actions';
import { CorrectionsSection } from './corrections-dialog';
import { StoryCard } from './story-card';

/**
 * The right-hand column: who's listening, community metadata (and, with the
 * Bridge, suggesting corrections, generating characters, recaps and a
 * description, and sharing them with the community), the characters and recaps
 * themselves, and who can see the book.
 */
export function BookAside({
  detail,
  matchBlocked,
  onMatch,
  onAddToShare,
}: {
  detail: AdminBookDetail;
  matchBlocked: boolean;
  onMatch: () => void;
  onAddToShare: () => void;
}) {
  return (
    <aside className="flex min-w-0 flex-col gap-4">
      <Listeners detail={detail} />
      <CommunityCard detail={detail} matchBlocked={matchBlocked} onMatch={onMatch} />
      <StoryCard detail={detail} />
      <WhoCanSee detail={detail} onAddToShare={onAddToShare} />
    </aside>
  );
}

/** Everyone with progress on the book, each with the progress actions (mark finished, dates, sessions). */
function Listeners({ detail }: { detail: AdminBookDetail }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const listeners = detail.listeners ?? [];
  const book = detail.book;
  return (
    <Card aria-labelledby="listeners-title">
      <CardHeader
        titleId="listeners-title"
        title={t('book.listeners.title')}
        action={
          <span className="text-muted-foreground tabular-nums">
            {formatNumber(listeners.length, lang)}
          </span>
        }
      />
      {listeners.length === 0 ? (
        <div className="flex flex-col items-center gap-2 px-5 py-7 text-center text-muted-foreground">
          <Headphones className="size-6" aria-hidden="true" />
          <p>{t('book.listeners.none')}</p>
        </div>
      ) : (
        <ul className="divide-y">
          {listeners.map((l) => {
            const progress = l.finished ? 1 : progressFraction(l.position, l.duration);
            const when = formatRelative(l.updated_at, lang);
            return (
              <li key={l.user_id} className="flex items-center gap-3 px-[18px] py-3">
                <AvatarRing name={l.username} size={38} progress={progress} />
                <div className="flex min-w-0 flex-1 flex-col">
                  <Link
                    to="/people/user/$userId"
                    params={{ userId: String(l.user_id) }}
                    className="truncate font-[650] hover:underline"
                  >
                    {l.username}
                  </Link>
                  <span className="text-[12.5px] text-muted-foreground tabular-nums">
                    {l.finished
                      ? t('book.listeners.finished', { time: when })
                      : t('book.listeners.progress', {
                          percent: formatPercent(progress, lang),
                          time: when,
                        })}
                  </span>
                </div>
                <ProgressMenu
                  target={{
                    library_id: book.library_id,
                    path: book.path,
                    userId: l.user_id,
                    username: l.username,
                    title: book.title || book.path,
                    finished: l.finished,
                    position: l.position,
                    started_at: l.started_at,
                    finished_at: l.finished_at,
                  }}
                />
              </li>
            );
          })}
        </ul>
      )}
    </Card>
  );
}

const idValue = 'font-mono font-[550] [overflow-wrap:anywhere]';

/** One identifier row of the Community card's list, left out when empty. */
function IdRow({ label, value }: { label: string; value?: string }) {
  if (!value) return null;
  return (
    <>
      <dt className="text-muted-foreground">{label}</dt>
      <dd className={idValue}>{value}</dd>
    </>
  );
}

/**
 * The "how" line's key. A LibriVox recording says so (it has no store
 * listing); otherwise, with no ASIN or ISBN, it says the store listing is what
 * the book is matched by. Until the book's /meta answer says which, the line
 * stays neutral. A bulk match and a match on add both have how = auto.
 */
function howKey(
  how: 'auto' | 'accepted',
  hasIdentifier: boolean,
  recording: 'librivox' | 'retail' | 'unknown' = 'retail',
) {
  if (recording === 'librivox') {
    return how === 'auto' ? 'book.community.howAutoLibrivox' : 'book.community.howAcceptedLibrivox';
  }
  if (hasIdentifier || recording === 'unknown') {
    return how === 'auto' ? 'book.community.howAutoMatched' : 'book.community.howAcceptedMatched';
  }
  return how === 'auto' ? 'book.community.howAuto' : 'book.community.howAccepted';
}

function CommunityCard({
  detail,
  matchBlocked,
  onMatch,
}: {
  detail: AdminBookDetail;
  matchBlocked: boolean;
  onMatch: () => void;
}) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const qc = useQueryClient();
  const server = useServerInfo();
  const bookLibrary = useBookLibraries()?.some((l) => l.id === detail.book.library_id);
  const [confirmUnlink, setConfirmUnlink] = useState(false);
  const asin = detail.fields.asin.value;
  const isbn = detail.fields.isbn.value;
  const matched = detail.book.matched;
  // The recorded community work, shown with how and when whenever the book has
  // one, beside its ASIN or ISBN or without (a store listing is matched by it
  // alone), and unlinkable.
  const work = detail.community_match;
  const hasIdentifier = Boolean(asin || isbn);
  // Which recording the match is, from the book's /meta answer (shared with the
  // Story card): a LibriVox one names its project.
  const meta = useBookMeta(detail.book, Boolean(work && server.data?.capabilities.metadata));
  const metaRecording = meta.data?.recording;
  const recordingKind = metaRecording?.librivox
    ? !work?.recording_id || metaRecording.id === work.recording_id
      ? 'librivox'
      : 'retail'
    : meta.isPending
      ? 'unknown'
      : 'retail';
  // An Unlink takes back the community's overrides (locked, source community),
  // leaving what is under one (the Bridge's enrichment, else the files' value);
  // any other value stays (an admin's edit, or an enrichment, which reads as
  // community but isn't an override), so the book still shows as matched when
  // one is an identifier (server#350).
  const keepsIdentifier = [detail.fields.asin, detail.fields.isbn].some((f) =>
    f.locked && f.source === 'community' ? Boolean(f.enrichment || f.scanned) : Boolean(f.value),
  );

  const b = detail.book;
  // Unlink takes back everything the match wrote (the community values and
  // cover, not only the record of it), so it asks first: there is no undo, and
  // the dialog shows a failure itself.
  const unlink = async () => {
    settleBookEdit(qc, await api.editBook(b.library_id, b.path, { match: { work_id: '' } }));
    invalidateIssues(qc);
    toast.add({ title: t('book.community.unlinked'), type: 'success' });
  };

  // Shown whenever a match is recorded, metadata on or off: an Unlink works
  // either way, and is the way out of a match left behind (server#350).
  const unlinkHintId = useId();
  const unlinkButton = work ? (
    <>
      <Button
        variant="ghost"
        size="sm"
        onClick={() => setConfirmUnlink(true)}
        disabled={matchBlocked}
        aria-describedby={matchBlocked ? unlinkHintId : undefined}
      >
        <Unlink aria-hidden="true" />
        {t('book.community.unlink')}
      </Button>
      {matchBlocked && (
        <p id={unlinkHintId} className="basis-full text-[12.5px] text-muted-foreground">
          {t('book.community.unlinkBlocked')}
        </p>
      )}
    </>
  ) : null;
  // Outside any matched branch: the unlink's answer turns the card unmatched
  // while the dialog is still closing.
  const unlinkDialog = (
    <ConfirmDialog
      open={confirmUnlink}
      onOpenChange={setConfirmUnlink}
      icon={Unlink}
      title={t('book.community.unlinkTitle')}
      description={t(
        keepsIdentifier ? 'book.community.unlinkBodyKeeps' : 'book.community.unlinkBody',
      )}
      confirmLabel={t('book.community.unlink')}
      onConfirm={unlink}
    />
  );

  if (server.data && !server.data.capabilities.metadata) {
    return (
      <Card className="flex flex-col gap-2 border-dashed p-5" aria-labelledby="community-title">
        <h3 id="community-title" className="h3">
          {t('book.community.title')}
        </h3>
        <p className="text-[13px] text-muted-foreground">
          {t('book.community.off')}{' '}
          <Link
            to="/server/{-$section}"
            params={{ section: undefined }}
            className="font-semibold text-brand-ink hover:underline"
          >
            {t('book.community.offLink')}
          </Link>
        </p>
        {unlinkButton ? <div>{unlinkButton}</div> : null}
        {unlinkDialog}
      </Card>
    );
  }
  if (!server.data) return null;

  return (
    <Card
      className={cn('flex flex-col gap-3 p-5', !matched && 'border-dashed')}
      aria-labelledby="community-title"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 id="community-title" className="h3">
          {t('book.community.title')}
        </h3>
        <span
          className={cn(
            'inline-flex items-center gap-1.5 text-[12.5px] font-semibold',
            matched ? 'text-success' : 'text-muted-foreground',
          )}
        >
          <span className="dot" data-tone={matched ? undefined : 'off'} aria-hidden="true" />
          {matched ? t('book.community.matched') : t('book.community.notMatched')}
        </span>
      </div>
      {matched ? (
        <>
          <dl className="grid grid-cols-[minmax(80px,auto)_1fr] gap-x-[18px] gap-y-2 text-[13px]">
            <IdRow label={t('book.field.asin')} value={asin} />
            <IdRow label={t('book.field.isbn')} value={isbn} />
            {work ? (
              <>
                <dt className="text-muted-foreground">{t('book.community.work')}</dt>
                <dd className={idValue}>
                  {work.web_url ? (
                    <a
                      href={work.web_url}
                      target="_blank"
                      rel="noreferrer"
                      className="inline-flex items-center gap-1 text-brand-ink hover:underline"
                    >
                      {work.work_id}
                      <ExternalLink className="size-3.5" aria-hidden="true" />
                    </a>
                  ) : (
                    work.work_id
                  )}
                </dd>
              </>
            ) : null}
            <IdRow label={t('book.community.recording')} value={work?.recording_id} />
          </dl>
          {work ? (
            <p className="text-[12.5px] text-muted-foreground">
              {t(howKey(work.how, hasIdentifier, recordingKind), {
                time: formatRelative(work.matched_at, lang),
              })}
            </p>
          ) : null}
          <div className="flex flex-wrap gap-2">
            <Button variant="outline" size="sm" onClick={onMatch} disabled={matchBlocked}>
              {t('book.community.compare')}
            </Button>
            {unlinkButton}
          </div>
        </>
      ) : (
        <>
          <p className="text-[13px] text-muted-foreground">{t('book.community.pitch')}</p>
          <div>
            <Button size="sm" onClick={onMatch} disabled={matchBlocked}>
              <Sparkles aria-hidden="true" />
              {t('book.community.find')}
            </Button>
          </div>
        </>
      )}
      {unlinkDialog}
      {matched ? <CorrectionsSection detail={detail} blocked={matchBlocked} /> : null}
      {bookLibrary ? (
        <>
          <GenerateSection book={detail.book} />
          <ShareSection book={detail.book} />
          <DescribeSection
            book={detail.book}
            description={detail.generated_description}
            ownDescription={Boolean(detail.description?.trim())}
          />
        </>
      ) : null}
    </Card>
  );
}

function WhoCanSee({
  detail,
  onAddToShare,
}: {
  detail: AdminBookDetail;
  onAddToShare: () => void;
}) {
  const { t } = useTranslation();
  const libraries = useLibraries().data ?? [];
  const shares = detail.shares ?? [];
  // A grant gives the whole library only by its whole-library rule: a marked
  // grant narrowed to folders reads as those (server#230).
  const whole = (s: BookShare) => s.whole_library_id === detail.book.library_id && s.path === '';
  const label = (s: BookShare) => {
    if (whole(s)) {
      const name = libraries.find((l) => l.id === s.whole_library_id)?.name ?? s.name;
      return {
        title: t('book.access.library', { library: name }),
        sub: t('book.access.wholeLibrary'),
      };
    }
    return {
      title: s.name,
      sub: s.path ? t('book.access.via', { path: s.path }) : t('book.access.viaLibrary'),
    };
  };
  return (
    <Card aria-labelledby="access-title">
      <CardHeader titleId="access-title" title={t('book.access.title')} />
      {shares.length === 0 ? (
        <p className="px-5 py-5 text-[13px] text-muted-foreground">{t('book.access.none')}</p>
      ) : (
        <ul className="divide-y">
          {shares.map((s) => {
            const { title, sub } = label(s);
            const Icon = whole(s) ? LibraryBig : Share2;
            return (
              <li key={`${s.share_id}:${s.path}`}>
                <Link
                  to="/people/{-$section}"
                  params={{ section: 'shares' }}
                  search={{ share: s.share_id }}
                  className="flex items-center gap-3 px-[18px] py-[11px] hover:bg-muted/70"
                >
                  <span
                    className="grid size-[30px] shrink-0 place-items-center rounded-[9px] bg-muted text-muted-foreground"
                    aria-hidden="true"
                  >
                    <Icon className="size-[15px]" />
                  </span>
                  <span className="flex min-w-0 flex-col">
                    <b className="truncate font-semibold">{title}</b>
                    <span className="truncate text-[12px] text-muted-foreground">{sub}</span>
                  </span>
                </Link>
              </li>
            );
          })}
        </ul>
      )}
      <div className="border-t px-3 py-2">
        <Button variant="ghost" size="sm" onClick={onAddToShare}>
          <Plus aria-hidden="true" />
          {t('book.access.add')}
        </Button>
      </div>
    </Card>
  );
}
