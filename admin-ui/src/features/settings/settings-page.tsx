import { Link, useLocation, useNavigate, useSearch } from '@tanstack/react-router';
import { useQueryClient } from '@tanstack/react-query';
import { useEffect, useMemo, useState, type ReactNode } from 'react';
import type { TFunction } from 'i18next';
import { useTranslation } from 'react-i18next';
import {
  Archive,
  ArrowRight,
  BellRing,
  Globe,
  Headphones,
  House,
  Import,
  Info,
  LogIn,
  MonitorSmartphone,
  Puzzle,
  Repeat2,
  Settings2,
  ShieldCheck,
  Ticket,
  TriangleAlert,
  Waypoints,
  type LucideIcon,
} from 'lucide-react';
import { api } from '@/api/client';
import {
  keys,
  matchRunActive,
  useLibraries,
  useMatchRuns,
  useMirrorPoll,
  useSettings,
  useSystem,
} from '@/api/hooks';
import type { AdminSettings, ReportStatus, UpcomingStatus } from '@/api/types';
import { Notice } from '@/components/notice';
import { Page } from '@/components/page';
import { PageHead } from '@/components/page-head';
import { QueryError } from '@/components/query-error';
import { SettingRow } from '@/components/setting-row';
import { StatusText } from '@/components/status-text';
import { Badge } from '@/components/ui/badge';
import { Button, buttonVariants } from '@/components/ui/button';
import { Card, CardHeader } from '@/components/ui/card';
import { counted, formatDate, formatNumber, formatRecent } from '@/lib/format';
import { toastError } from '@/lib/errors';
import { regionOptions } from '@/lib/regions';
import { DEFAULT_SERVER_NAME } from '@/lib/server-label';
import { toast } from '@/lib/toast';
import { useOverflowEdges } from '@/lib/use-overflow-edges';
import { cn } from '@/lib/utils';
import { activeMirror, mirrorLook } from '@/features/health/system-model';
import {
  autoCardRun,
  autoRetryText,
  heldForReview,
  stoppedRunText,
} from '@/features/health/bulk-match-model';
import { AudibleTopic } from '@/features/audible/audible-topic';
import { BridgeTopic } from '@/features/bridge/bridge-topic';
import { ImportTopic } from '@/features/imports/import-topic';
import { RegionSuggestion } from '@/features/setup/region-suggestion';
import { SettingsDrafts } from './settings-drafts';
import { BackupsTopic } from './backups-topic';
import { ClearMatchesZone } from './clear-matches';
import { ModulesTopic } from './modules-topic';
import { RestartNotice } from './restart-notice';
import { SigninTopic } from './signin-topic';
import { NotificationsTopic } from './notifications-topic';
import { InstantSwitch, SettingBadges, SettingsForm } from './settings-form';
import {
  certificateLook,
  lockOf,
  METADATA_MODES,
  awaitingRun,
  pollsReport,
  SESSION_DAYS_RANGE,
  SETTINGS_PAGES,
  visiblePages,
  type CertStatus,
  type ReportWatch,
  type SettingsPage,
} from './settings-model';

const PAGE_ICONS: Record<SettingsPage, LucideIcon> = {
  general: Settings2,
  network: ShieldCheck,
  signin: LogIn,
  players: MonitorSmartphone,
  metadata: Globe,
  transcoding: Repeat2,
  household: House,
  demo: Ticket,
  backups: Archive,
  notifications: BellRing,
  import: Import,
  bridge: Waypoints,
  modules: Puzzle,
  audible: Headphones,
};

/**
 * Server > Settings: config.yaml as a page, one topic at a time (`?topic=`),
 * each setting in exactly one place. A setting the environment sets is shown
 * locked, one read only at start says so, and a saved one
 * still waiting for a restart is listed at the top.
 */
export function SettingsPage() {
  return (
    <SettingsDrafts>
      <SettingsContent />
    </SettingsDrafts>
  );
}

function SettingsContent() {
  const { t } = useTranslation();
  // On a phone the topics scroll sideways: an edge with more fades out.
  const topicsRef = useOverflowEdges();
  const { topic: asked = 'general' } = useSearch({ strict: false }) as { topic?: SettingsPage };
  const settings = useSettings();
  const navigate = useNavigate();
  const rawTopic = useLocation({
    select: (location) => new URLSearchParams(location.searchStr).get('topic'),
  });
  // A module's page shows only while its module is on; asked for while it is
  // off (an old link), General opens instead.
  const pages = useMemo(() => visiblePages(SETTINGS_PAGES, settings.data), [settings.data]);
  const topic = !settings.data || pages.includes(asked) ? asked : 'general';
  useEffect(() => {
    if (
      !settings.data ||
      settings.isError ||
      rawTopic === null ||
      (rawTopic !== 'general' && pages.includes(rawTopic as SettingsPage))
    )
      return;
    void navigate({
      to: '/server/{-$section}',
      params: { section: undefined },
      search: {},
      replace: true,
    });
  }, [settings.data, settings.isError, rawTopic, pages, navigate]);

  return (
    <Page>
      <PageHead title={t('settings.title')} description={t('settings.description')} />
      <div className="grid grid-cols-1 gap-6 md:grid-cols-[210px_minmax(0,1fr)]">
        <nav
          ref={topicsRef}
          aria-label={t('settings.topics')}
          className="fade-edges -mx-4 flex gap-1 overflow-x-auto px-4 pb-1 md:mx-0 md:flex-col md:overflow-visible md:p-0"
        >
          {pages.map((p) => {
            const Icon = PAGE_ICONS[p];
            return (
              <Link
                key={p}
                to="/server/{-$section}"
                params={{ section: undefined }}
                search={p === 'general' ? {} : { topic: p }}
                // Exact, so General's empty search isn't read as a subset of every topic's.
                activeOptions={{ exact: true }}
                aria-current={p === topic ? 'page' : undefined}
                className="flex shrink-0 items-center gap-2.5 rounded-md px-3 py-2 text-[13.5px] font-semibold whitespace-nowrap text-muted-foreground transition-colors duration-(--dur-1) hover:bg-accent hover:text-foreground aria-[current=page]:bg-card aria-[current=page]:text-foreground aria-[current=page]:shadow-[inset_0_0_0_1px_var(--border)]"
              >
                <Icon className="size-4" aria-hidden="true" />
                {t(`settings.topic.${p}`)}
              </Link>
            );
          })}
        </nav>
        <div className="flex max-w-[820px] min-w-0 flex-col gap-5">
          <h2 className="h2">{t(`settings.topic.${topic}`)}</h2>
          {settings.isError ? (
            <QueryError
              title={t('settings.error')}
              error={settings.error}
              onRetry={() => void settings.refetch()}
            />
          ) : null}
          {!settings.data ? (
            settings.isError ? null : (
              <div
                className="skel h-[220px] rounded-xl"
                role="status"
                aria-label={t('common.loading')}
              />
            )
          ) : (
            <>
              <RestartNotice settings={settings.data} />
              <Topic topic={topic} settings={settings.data} />
            </>
          )}
        </div>
      </div>
    </Page>
  );
}

function Topic({ topic, settings }: { topic: SettingsPage; settings: AdminSettings }) {
  switch (topic) {
    case 'network':
      return <NetworkTopic settings={settings} />;
    case 'signin':
      return <SigninTopic settings={settings} />;
    case 'players':
      return <PlayersTopic settings={settings} />;
    case 'metadata':
      return <MetadataTopic settings={settings} />;
    case 'transcoding':
      return <TranscodingTopic />;
    case 'household':
      return <HouseholdTopic settings={settings} />;
    case 'demo':
      return <DemoTopic settings={settings} />;
    case 'backups':
      return <BackupsTopic settings={settings} />;
    case 'notifications':
      return <NotificationsTopic />;
    case 'import':
      return <ImportTopic />;
    case 'bridge':
      return <BridgeTopic />;
    case 'modules':
      return <ModulesTopic settings={settings} />;
    case 'audible':
      return <AudibleTopic />;
    default:
      return <GeneralTopic settings={settings} />;
  }
}

function GeneralTopic({ settings }: { settings: AdminSettings }) {
  const { t } = useTranslation();
  return (
    <>
      <SettingsForm
        settings={settings}
        section="general"
        title={t('settings.general.card')}
        savedTitle={t('settings.general.saved')}
        fields={[
          { name: 'name', kind: 'text', placeholder: DEFAULT_SERVER_NAME },
          {
            name: 'public_url',
            kind: 'text',
            mono: true,
            placeholder: 'https://books.example.com',
          },
          {
            name: 'lan_url',
            kind: 'text',
            mono: true,
            placeholder: 'http://192.168.1.20:8080',
          },
        ]}
      />
      <SettingsForm
        settings={settings}
        section="general"
        title={t('settings.general.history')}
        description={t('settings.general.historyBody')}
        fields={[
          { name: 'session_days', kind: 'number', placeholder: '400', range: SESSION_DAYS_RANGE },
        ]}
      />
      <Card aria-labelledby="updates-title">
        <CardHeader
          titleId="updates-title"
          title={t('settings.updates.title')}
          action={
            <Link
              to="/server/{-$section}"
              params={{ section: 'about' }}
              className={cn(buttonVariants({ variant: 'ghost', size: 'sm' }))}
            >
              {t('settings.updates.about')}
              <ArrowRight aria-hidden="true" />
            </Link>
          }
        />
        <div className="px-5">
          <SettingRow
            title={t('settings.general.update_check')}
            badges={<SettingBadges settings={settings} id="general.update_check" />}
            htmlFor="update-switch"
            description={t('settings.general.update_checkBody')}
            descriptionId="update-switch-desc"
          >
            <InstantSwitch
              id="update-switch"
              checked={settings.general.update_check}
              disabled={Boolean(lockOf(settings, 'general.update_check'))}
              describedBy="update-switch-desc"
              patch={(on) => ({ general: { update_check: on } })}
              failedTitle={t('settings.updates.failed')}
              onSaved={(on) =>
                toast.add({
                  title: on ? t('settings.updates.on') : t('settings.updates.off'),
                  description: on ? undefined : t('settings.updates.offBody'),
                  type: 'success',
                })
              }
            />
          </SettingRow>
        </div>
      </Card>
    </>
  );
}

function NetworkTopic({ settings }: { settings: AdminSettings }) {
  const { t } = useTranslation();
  const modes = ['off', 'selfsigned', 'autocert'] as const;
  return (
    <>
      <SettingsForm
        settings={settings}
        section="network"
        title={t('settings.network.https')}
        description={t('settings.network.httpsBody')}
        confirmRestart
        fields={[
          {
            name: 'tls_mode',
            kind: 'radio',
            options: modes.map((m) => ({
              value: m,
              title: t(`settings.network.mode.${m}`),
              description: t(`settings.network.mode.${m}Body`),
            })),
          },
          { name: 'tls_home_http', kind: 'switch' },
          { name: 'tls_hosts', kind: 'list', placeholder: 'books.example.com' },
        ]}
        visible={(name, draft) =>
          name === 'tls_home_http'
            ? draft.tls_mode === 'selfsigned'
            : name !== 'tls_hosts' || draft.tls_mode === 'autocert'
        }
      >
        <CertificateRow />
      </SettingsForm>
      <SettingsForm
        settings={settings}
        section="network"
        title={t('settings.network.card')}
        confirmRestart
        fields={[
          { name: 'bind', kind: 'text', mono: true, placeholder: '0.0.0.0:8080' },
          { name: 'trusted_proxies', kind: 'list', placeholder: '10.0.0.2/32' },
          { name: 'cors_origins', kind: 'list', placeholder: 'http://localhost:8081' },
        ]}
      />
    </>
  );
}

const CERT_BADGE: Record<CertStatus, 'success' | 'warning' | 'destructive' | 'secondary'> = {
  ok: 'success',
  warn: 'warning',
  bad: 'destructive',
  waiting: 'secondary',
};

/** The served certificate's state, from the system status. */
function CertificateRow() {
  const { t, i18n } = useTranslation();
  const system = useSystem();
  const lang = i18n.resolvedLanguage ?? 'en';
  const tls = system.data?.tls;
  let value: React.ReactNode = <span className="skel inline-block h-5 w-40" />;
  if (system.isError)
    value = <span className="text-muted-foreground">{t('settings.unknown')}</span>;
  else if (tls) {
    const look = certificateLook(tls, Date.now());
    value = look ? (
      <Badge variant={CERT_BADGE[look.status]}>
        {t(look.key, { days: formatNumber(look.days ?? 0, lang), count: look.days ?? 0 })}
      </Badge>
    ) : (
      <span className="text-muted-foreground">{t('settings.network.cert.none')}</span>
    );
  }
  const first = tls?.certificates[0];
  return (
    <SettingRow
      title={t('settings.network.cert.title')}
      description={
        first?.issued
          ? t('settings.network.cert.detail', {
              issuer: first.issuer || t('settings.unknown'),
              date: formatDate(first.not_after, lang),
            })
          : undefined
      }
    >
      {value}
    </SettingRow>
  );
}

function PlayersTopic({ settings }: { settings: AdminSettings }) {
  const { t } = useTranslation();
  const p = settings.players;
  return (
    <>
      <Card aria-labelledby="player-title">
        <CardHeader titleId="player-title" title={t('settings.players.card')} />
        <div className="divide-y px-5">
          <SettingRow
            title={t('settings.players.web_player')}
            description={t(`settings.players.source.${p.web_player || 'none'}Body`)}
          >
            <StatusText tone={p.web_player ? 'ok' : 'off'} className="font-semibold">
              {t(`settings.players.source.${p.web_player || 'none'}`)}
            </StatusText>
          </SettingRow>
          {p.web_dir ? (
            <SettingRow
              title={t('settings.players.web_dir')}
              badges={<SettingBadges settings={settings} id="players.web_dir" />}
              description={t('settings.players.web_dirBody')}
            >
              <span className="font-mono text-[12.5px] [overflow-wrap:anywhere]">{p.web_dir}</span>
            </SettingRow>
          ) : null}
        </div>
      </Card>
      <SettingsForm
        settings={settings}
        section="players"
        title={t('settings.players.links')}
        description={t('settings.players.linksBody')}
        fields={[
          { name: 'apple_app_ids', kind: 'list', placeholder: 'ABCDE12345.app.audiosilo' },
          { name: 'android_package', kind: 'text', mono: true, placeholder: 'app.audiosilo' },
          { name: 'android_sha256', kind: 'list', placeholder: 'AB:CD:…' },
        ]}
      />
    </>
  );
}

function MetadataTopic({ settings }: { settings: AdminSettings }) {
  const { t, i18n } = useTranslation();
  const m = settings.metadata;
  // A switch-on saved here: its run (at once, unless one ran within the day)
  // is watched for a few minutes; otherwise only a report that never ran is
  // polled (pollsReport, server#335).
  const [watch, setWatch] = useState<ReportWatch | null>(null);
  const watchRun = () => setWatch({ at: Date.now(), lastRun: m.report_status?.last_run_at });
  useSettings((s) => pollsReport(s.metadata, watch, Date.now()));
  return (
    <>
      <Card aria-labelledby="metadata-title">
        <CardHeader
          titleId="metadata-title"
          title={t('settings.metadata.title')}
          description={t('settings.metadata.description')}
        />
        <div className="divide-y px-5">
          <SettingRow
            title={t('settings.metadata.toggle')}
            badges={<SettingBadges settings={settings} id="metadata.enabled" />}
            htmlFor="metadata-switch"
            description={t('settings.metadata.toggleBody')}
            descriptionId="metadata-switch-desc"
          >
            <InstantSwitch
              id="metadata-switch"
              checked={m.enabled && m.available}
              disabled={!m.available || Boolean(lockOf(settings, 'metadata.enabled'))}
              describedBy="metadata-switch-desc"
              patch={(on) => ({ metadata: { enabled: on } })}
              failedTitle={t('settings.metadata.failed')}
              onSaved={(on) => {
                if (on && m.report_unknown) watchRun();
                toast.add({
                  title: on ? t('settings.metadata.on') : t('settings.metadata.off'),
                  description: on ? undefined : t('settings.metadata.offBody'),
                  type: 'success',
                });
              }}
            />
          </SettingRow>
          {m.enabled && m.available ? <MetadataStatusRow /> : null}
          {m.upcoming !== undefined && m.available ? (
            <JobRow
              settings={settings}
              field="upcoming"
              name="upcoming"
              runText={<UpcomingRunText status={m.upcoming_status} />}
            />
          ) : null}
          {m.upcoming_window_days !== undefined && m.available ? (
            <SettingRow
              title={t('settings.metadata.upcomingWindow')}
              description={t('settings.metadata.upcomingWindowBody')}
            >
              <span data-testid="upcoming-window">
                {t(
                  'settings.metadata.upcomingWindowDays',
                  counted(m.upcoming_window_days, i18n.resolvedLanguage ?? 'en'),
                )}
              </span>
            </SettingRow>
          ) : null}
          {m.auto_match !== undefined && m.available ? (
            <JobRow
              settings={settings}
              field="auto_match"
              name="auto_match"
              runText={<AutoMatchRunText on={m.auto_match} />}
              runTextWhenOff
              turnedOnBody={t('settings.metadata.auto_matchOnBody')}
            />
          ) : null}
          {m.report_unknown !== undefined && m.available ? (
            <JobRow
              settings={settings}
              field="report_unknown"
              name="report"
              runText={<ReportRunText status={m.report_status} />}
              onTurnedOn={watchRun}
            />
          ) : null}
        </div>
        {!m.available ? (
          <Notice
            tone="warn"
            icon={TriangleAlert}
            title={t('settings.metadata.unavailable')}
            className="mx-5 mb-5"
          >
            {t('settings.metadata.unavailableBody')}
          </Notice>
        ) : null}
      </Card>
      <SettingsForm
        settings={settings}
        section="metadata"
        title={t('settings.metadata.sourceCard')}
        description={t('settings.metadata.sourceCardBody')}
        fields={[
          {
            name: 'mode',
            kind: 'radio',
            columns: 2,
            options: METADATA_MODES.map((mode) => ({
              value: mode,
              title: t(`settings.metadata.mode.${mode}`),
              description: t(`settings.metadata.mode.${mode}Body`),
            })),
          },
        ]}
      />
      <SettingsForm
        settings={settings}
        section="metadata"
        title={t('settings.metadata.matchingCard')}
        description={t('settings.metadata.matchingCardBody')}
        fields={[
          {
            name: 'region',
            kind: 'select',
            options: [
              { value: '', label: t('settings.metadata.regionNone') },
              ...regionOptions(i18n.resolvedLanguage ?? 'en'),
            ],
          },
        ]}
      >
        <RegionSuggestion settings={settings} />
      </SettingsForm>
      <SettingsForm
        settings={settings}
        section="metadata"
        title={t('settings.metadata.addressCard')}
        fields={[
          { name: 'base_url', kind: 'text', mono: true, placeholder: 'https://meta.audiosilo.app' },
        ]}
      />
      <ClearMatchesZone />
    </>
  );
}

/**
 * A metadata job's switch and the result of its last run.
 */
function JobRow({
  settings,
  field,
  name,
  runText,
  runTextWhenOff,
  turnedOnBody,
  onTurnedOn,
}: {
  settings: AdminSettings;
  field: 'upcoming' | 'auto_match' | 'report_unknown';
  /** The i18n key and element id stem: settings.metadata.<name>, <name>-switch. */
  name: 'upcoming' | 'auto_match' | 'report';
  runText: ReactNode;
  /** Show runText while metadata is on even with the job off (runs it starts regardless). */
  runTextWhenOff?: boolean;
  /** The turned-on toast's description. */
  turnedOnBody?: string;
  /** Called once a save has turned the job on. */
  onTurnedOn?: () => void;
}) {
  const { t } = useTranslation();
  const m = settings.metadata;
  const on = m.enabled && Boolean(m[field]);
  return (
    <SettingRow
      title={t(`settings.metadata.${name}`)}
      badges={<SettingBadges settings={settings} id={`metadata.${field}`} />}
      htmlFor={`${name}-switch`}
      description={
        <>
          {t(`settings.metadata.${name}Body`)}
          {!m.enabled ? (
            <span className="mt-1 block">{t('settings.metadata.needsMetadata')}</span>
          ) : null}
          {on || (runTextWhenOff && m.enabled) ? runText : null}
        </>
      }
      descriptionId={`${name}-switch-desc`}
    >
      {field === 'upcoming' && on ? (
        <CheckUpcoming lastRun={m.upcoming_status?.last_run_at} />
      ) : null}
      <InstantSwitch
        id={`${name}-switch`}
        checked={on}
        disabled={!m.enabled || Boolean(lockOf(settings, `metadata.${field}`))}
        describedBy={`${name}-switch-desc`}
        patch={(v) => ({ metadata: { [field]: v } })}
        failedTitle={t(`settings.metadata.${name}Failed`)}
        onSaved={(v) => {
          if (v) onTurnedOn?.();
          toast.add({
            title: v ? t(`settings.metadata.${name}On`) : t(`settings.metadata.${name}Off`),
            description: v ? turnedOnBody : undefined,
            type: 'success',
          });
        }}
      />
    </SettingRow>
  );
}

/** LibriVox imports can also produce an automatic run while match-on-add is off. */
function AutoMatchRunText({ on }: { on: boolean }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const runs = useMatchRuns();
  if (!runs.data) return null;
  // The run Health's card would pick among automatic runs: the two agree on what
  // waits for review.
  const run = autoCardRun(runs.data.runs);
  if (!run && !on) return null;
  const retry = on ? autoRetryText(runs.data.auto_match, t, lang) : undefined;
  let text: string;
  if (!run) text = t('settings.metadata.auto_matchNever');
  else if (matchRunActive(run)) text = t('health.bulkMatch.matchingNew');
  else
    text =
      stoppedRunText(run, t, lang) ??
      t('settings.metadata.auto_matchLast', {
        applied: formatNumber(run.counts.applied, lang),
        held: formatNumber(heldForReview(run), lang),
        when: formatRecent(run.applied_at ?? run.finished_at ?? run.started_at, lang, t),
      });
  return (
    <>
      {retry ? <span className="mt-1 block">{retry}</span> : null}
      <span className="mt-1 block">
        {text}{' '}
        <Link
          to="/health/{-$section}"
          params={{ section: undefined }}
          search={{ issue: 'unmatched' }}
          className="font-semibold text-brand-ink hover:underline"
        >
          {t('health.kind.unmatched')}
        </Link>
      </span>
    </>
  );
}

/** Watch the last-check line until the server records the requested run. */
function CheckUpcoming({ lastRun }: { lastRun?: string }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const [busy, setBusy] = useState(false);
  const [watch, setWatch] = useState<ReportWatch | null>(null);
  useSettings(
    (s) =>
      s.metadata.enabled &&
      !!s.metadata.upcoming &&
      awaitingRun(watch, s.metadata.upcoming_status?.last_run_at, Date.now()),
  );
  const check = async () => {
    setBusy(true);
    try {
      await api.checkUpcoming();
      setWatch({ at: Date.now(), lastRun });
      toast.add({ title: t('settings.metadata.upcomingQueued'), type: 'success' });
    } catch (err) {
      toastError(t('health.toast.checkFailed'), err, {
        upcoming_off: 'settings.metadata.upcomingOff',
      });
    } finally {
      setBusy(false);
      void qc.invalidateQueries({ queryKey: keys.settings });
    }
  };
  return (
    <Button
      variant="outline"
      size="sm"
      disabled={busy}
      onClick={() => void check()}
      // "Check now" alone doesn't say what it checks: the row's description does.
      aria-describedby="upcoming-switch-desc"
    >
      {t('common.checkNow')}
    </Button>
  );
}

/** The report's last run in words: not yet, sent, not taken, or failed. */
function ReportRunText({ status }: { status?: ReportStatus }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const state = status?.state ?? 'never';
  const when = status?.last_run_at ? formatRecent(status.last_run_at, lang, t) : '';
  let text: string;
  switch (state) {
    case 'ok':
      text = status?.last_sent
        ? t('settings.metadata.reportSent', {
            when,
            count: status.last_sent,
            formatted: formatNumber(status.last_sent, lang),
          })
        : t('settings.metadata.reportNothing', { when });
      break;
    case 'not_offered':
      text = t('settings.metadata.reportNotOffered', { when });
      break;
    case 'failed':
      // A run can fail after some of its reports went in (server#314).
      text = status?.last_sent
        ? t('settings.metadata.reportLastFailedSent', {
            when,
            count: status.last_sent,
            formatted: formatNumber(status.last_sent, lang),
          })
        : t('settings.metadata.reportLastFailed', { when });
      break;
    default:
      text = t('settings.metadata.reportNever');
  }
  const tone = state === 'failed' ? 'bad' : state === 'not_offered' ? 'warn' : undefined;
  return (
    <span className="mt-1 block" data-testid="report-run">
      {tone ? (
        <StatusText tone={tone} colored>
          {text}
        </StatusText>
      ) : (
        text
      )}
    </span>
  );
}

/** The check's last run in words: not yet, failed, or when and what it found. */
function UpcomingRunText({ status }: { status?: UpcomingStatus }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const text = upcomingRunText(t, status, lang);
  return (
    <span className="mt-1 block" data-testid="upcoming-run">
      {status?.last_error && !isLastRunOK(status) ? (
        <StatusText tone="bad" colored>
          {text}
        </StatusText>
      ) : (
        text
      )}
    </span>
  );
}

/** The last run succeeded (a failure after it is still news). */
const isLastRunOK = (s: UpcomingStatus) =>
  Boolean(s.last_success_at) && s.last_success_at === s.last_run_at;

function upcomingRunText(t: TFunction, s: UpcomingStatus | undefined, lang: string): string {
  if (!s?.last_run_at) return t('settings.metadata.upcomingNever');
  const when = formatRecent(s.last_run_at, lang, t);
  if (!isLastRunOK(s)) {
    return t('settings.metadata.upcomingLastFailed', { when, error: s.last_error ?? '' });
  }
  return t('settings.metadata.upcomingLast', {
    when,
    count: s.items,
    series: t('settings.metadata.upcomingSeries', {
      count: s.series,
      formatted: formatNumber(s.series, lang),
    }),
    formatted: formatNumber(s.items, lang),
  });
}

/**
 * How lookups are going: the service's health, or in mirror mode the local
 * copy's state with a link to its details (Health > System), followed while the
 * copy is busy as Health > System follows it.
 */
function MetadataStatusRow() {
  const { t, i18n } = useTranslation();
  const system = useSystem();
  const h = system.data?.metadata.health;
  const mirror = system.data && activeMirror(system.data);
  useMirrorPoll(mirror);
  if (mirror) {
    return (
      <SettingRow
        title={t('settings.metadata.status')}
        description={
          <Link
            to="/health/{-$section}"
            params={{ section: 'system' }}
            className="font-semibold text-brand-ink hover:underline"
          >
            {t('settings.metadata.mirrorDetails')}
          </Link>
        }
      >
        <StatusText tone={mirrorLook(mirror).status} colored className="font-semibold">
          {t(`settings.metadata.mirror.${mirror.state}`)}
        </StatusText>
      </SettingRow>
    );
  }
  return (
    <SettingRow title={t('settings.metadata.status')}>
      {!h ? (
        <span className="skel inline-block h-5 w-36" />
      ) : (
        <StatusText tone={h.reachable ? 'ok' : 'bad'} colored className="font-semibold">
          {h.reachable
            ? t('settings.metadata.responding', {
                ms: formatNumber(h.latency_ms, i18n.resolvedLanguage ?? 'en'),
              })
            : t('settings.metadata.notResponding')}
        </StatusText>
      )}
    </SettingRow>
  );
}

function TranscodingTopic() {
  const { t } = useTranslation();
  const system = useSystem();
  return (
    <Card aria-labelledby="transcoding-title">
      <CardHeader
        titleId="transcoding-title"
        title={t('settings.transcoding.card')}
        description={t('settings.transcoding.cardBody')}
      />
      <div className="divide-y px-5">
        {system.isError ? (
          <div className="py-4">
            <QueryError
              title={t('system.error')}
              error={system.error}
              onRetry={() => void system.refetch()}
            />
          </div>
        ) : !system.data ? (
          <div className="py-4">
            <span className="skel block h-16" role="status" aria-label={t('common.loading')} />
          </div>
        ) : (
          system.data.tools.map((tool) => (
            <SettingRow
              key={tool.name}
              title={tool.name}
              description={
                tool.path ? (
                  <span className="font-mono [overflow-wrap:anywhere]">{tool.path}</span>
                ) : (
                  t(`settings.transcoding.missing.${tool.name}`)
                )
              }
            >
              {tool.path ? (
                <Badge variant="success">
                  {tool.version || t('settings.transcoding.found')}
                  {tool.source === 'downloaded' ? ` · ${t('settings.transcoding.downloaded')}` : ''}
                </Badge>
              ) : (
                <Badge variant="warning">{t('settings.transcoding.off')}</Badge>
              )}
            </SettingRow>
          ))
        )}
      </div>
      <Notice tone="info" icon={Info} className="mx-5 mb-5">
        {t('settings.transcoding.how')}
      </Notice>
    </Card>
  );
}

/**
 * Household members: whether people may add them from the player, and how many
 * each. A person's own switch is on their page (Account tab).
 */
function HouseholdTopic({ settings }: { settings: AdminSettings }) {
  const { t } = useTranslation();
  const h = settings.household;
  return (
    <SettingsForm
      settings={settings}
      section="household"
      title={t('settings.household.card')}
      description={t('settings.household.cardBody')}
      fields={[
        { name: 'members_enabled', kind: 'switch' },
        {
          name: 'max_members',
          kind: 'number',
          placeholder: String(h.max_members_default),
          range: { min: h.max_members_min, max: h.max_members_max },
        },
      ]}
    />
  );
}

function DemoTopic({ settings }: { settings: AdminSettings }) {
  const { t, i18n } = useTranslation();
  const libraries = useLibraries();
  const names = (libraries.data ?? []).map((l) => l.name);
  const current = settings.demo.library;
  const options = [
    { value: '', label: t('settings.demo.noLibrary') },
    ...[...new Set(current ? [current, ...names] : names)].map((n) => ({ value: n, label: n })),
  ];
  return (
    <SettingsForm
      settings={settings}
      section="demo"
      title={t('settings.demo.card')}
      description={t('settings.demo.cardBody')}
      fields={[
        { name: 'enabled', kind: 'switch' },
        { name: 'library', kind: 'select', options },
        {
          name: 'max_users',
          kind: 'number',
          placeholder: t('settings.demo.maxDefault', {
            n: formatNumber(settings.demo.max_users_default, i18n.resolvedLanguage ?? 'en'),
          }),
        },
        { name: 'idle_ttl', kind: 'text', mono: true, placeholder: '24h' },
      ]}
    />
  );
}
