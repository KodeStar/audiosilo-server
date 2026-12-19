import { useEffect, useState } from 'react';
import { skipToken, useQuery, useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { api } from '@/api/client';
import { keys, UPCOMING_CHECK_POLL_MS, useSettings } from '@/api/hooks';
import type { AdminSettings } from '@/api/types';
import { toastError } from '@/lib/errors';
import { toast } from '@/lib/toast';
import { awaitingRun, RUN_WATCH_MS, type RunWatch } from './settings-model';

/**
 * The upcoming releases' Check now (server#653): `checking` from the press until
 * the server records a run (a failed one too), the job is switched off, or
 * RUN_WATCH_MS has passed with nothing recorded. A press while a run is
 * already under way joins it on the server, so that run's record ends it.
 *
 * The watch is kept in the query cache, not in this component, so leaving the
 * topic and coming back still reads Checking. A reload forgets it: the server
 * doesn't say that a check is running.
 */
export function useUpcomingCheck(m: AdminSettings['metadata']) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const on = m.enabled && Boolean(m.upcoming);
  const lastRun = m.upcoming_status?.last_run_at;
  const [sending, setSending] = useState(false);
  const { data: watch = null } = useQuery<RunWatch | null>({
    queryKey: keys.upcomingCheck,
    queryFn: skipToken,
    gcTime: RUN_WATCH_MS,
  });
  const awaiting = on && awaitingRun(watch, lastRun, Date.now());
  useSettings(() => awaiting, UPCOMING_CHECK_POLL_MS);

  // Ends the watch: without it nothing would render the row again once the polls
  // stop bringing news.
  useEffect(() => {
    if (!watch) return;
    const left = awaiting ? watch.at + RUN_WATCH_MS - Date.now() : 0;
    const id = setTimeout(() => qc.setQueryData(keys.upcomingCheck, null), Math.max(0, left));
    return () => clearTimeout(id);
  }, [watch, awaiting, qc]);

  const check = async () => {
    setSending(true);
    try {
      // The last run as the server has it now: the one on the page may be older
      // (a daily run since), and would read as this check's result.
      const before = await qc
        .fetchQuery({ queryKey: keys.settings, queryFn: api.settings, staleTime: 0 })
        .then(
          (s) => s.metadata.upcoming_status?.last_run_at,
          () => lastRun,
        );
      await api.checkUpcoming();
      qc.setQueryData<RunWatch>(keys.upcomingCheck, { at: Date.now(), lastRun: before });
      toast.add({ title: t('settings.metadata.upcomingQueued'), type: 'success' });
    } catch (err) {
      toastError(t('health.toast.checkFailed'), err, {
        upcoming_off: 'settings.metadata.upcomingOff',
      });
    } finally {
      setSending(false);
      void qc.invalidateQueries({ queryKey: keys.settings });
    }
  };
  return { checking: sending || awaiting, check };
}
