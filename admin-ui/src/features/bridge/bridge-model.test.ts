import { describe, expect, it } from 'vitest';
import { ApiError } from '@/api/client';
import type { BridgeJobState } from '@/api/types';
import en from '@/i18n/locales/en.json';
import {
  BRIDGE_JOB_KINDS,
  BRIDGE_JOB_STATES,
  backupAsin,
  bridgeCompose,
  bridgeServerUrl,
  COMPOSE_SERVER_URL,
  codeExchanged,
  failureCode,
  holdParams,
  isOpen,
  listedProgress,
  jobActions,
  jobGone,
  jobPollMs,
  JOBS_POLL_IDLE_MS,
  JOBS_POLL_OPEN_MS,
  jobsPollMs,
  kindName,
  serverScheduled,
  mappingState,
  presence,
  PROGRESS_CODES,
  progressCount,
  progressOf,
  progressText,
  resultSummary,
  safeHttpUrl,
  secondsLeft,
  stateLook,
  STATUS_POLL_MS,
  STATUS_POLL_PAIRING_MS,
  statusPollMs,
} from './bridge-model';

const job = (state: BridgeJobState, cancel_requested = false) => ({ state, cancel_requested });

describe('job states', () => {
  it('knows which states are still open (bridge.IsOpen)', () => {
    expect(BRIDGE_JOB_STATES.filter(isOpen)).toEqual([
      'queued',
      'claimed',
      'running',
      'needs_attention',
    ]);
  });

  it('offers Cancel on an open job, not once it ended or while a cancel is waiting', () => {
    expect(jobActions(job('queued'))).toEqual({ cancel: true, cancelling: false });
    expect(jobActions(job('needs_attention'))).toEqual({ cancel: true, cancelling: false });
    expect(jobActions(job('running'))).toEqual({ cancel: true, cancelling: false });
    expect(jobActions(job('running', true))).toEqual({ cancel: false, cancelling: true });
    expect(jobActions(job('claimed', true))).toEqual({ cancel: false, cancelling: true });
    for (const s of ['done', 'failed', 'cancelled'] as const)
      expect(jobActions(job(s))).toEqual({ cancel: false, cancelling: false });
    // A finished job that had a cancel asked for is just finished.
    expect(jobActions(job('cancelled', true))).toEqual({ cancel: false, cancelling: false });
  });

  it('labels each state, "cancelling" over a running one', () => {
    expect(stateLook(job('done'))).toEqual({ key: 'bridge.state.done', tone: 'success' });
    expect(stateLook(job('failed'))).toEqual({ key: 'bridge.state.failed', tone: 'destructive' });
    expect(stateLook(job('needs_attention')).tone).toBe('warning');
    expect(stateLook(job('running', true))).toEqual({
      key: 'bridge.state.cancelling',
      tone: 'warning',
    });
  });

  it('names known kinds and leaves the rest as their code', () => {
    const t = (key: string, opts?: Record<string, unknown>) =>
      key === 'bridge.kind.bridge.verify' ? 'Verify' : String(opts?.defaultValue);
    expect(kindName(t, 'bridge.verify')).toBe('Verify');
    expect(kindName(t, 'podcast.fetch')).toBe('podcast.fetch');
  });
});

describe('job kinds', () => {
  it('lists every kind the console names, so the filter offers each (server#186)', () => {
    const named = Object.keys(en)
      .filter((key) => key.startsWith('bridge.kind.'))
      .map((key) => key.slice('bridge.kind.'.length));
    expect([...BRIDGE_JOB_KINDS].sort()).toEqual(named.sort());
  });
});

describe('polling', () => {
  it('asks for jobs every few seconds while any is open', () => {
    expect(jobsPollMs([job('done'), job('running')])).toBe(JOBS_POLL_OPEN_MS);
    expect(jobsPollMs([job('done'), job('failed')])).toBe(JOBS_POLL_IDLE_MS);
    expect(jobsPollMs([])).toBe(JOBS_POLL_IDLE_MS);
  });

  it('asks for the status every few seconds while a pairing code waits', () => {
    expect(statusPollMs({ pairing: { expires_at: '2026-10-15T12:00:00Z' } })).toBe(
      STATUS_POLL_PAIRING_MS,
    );
    expect(statusPollMs({ pairing: null })).toBe(STATUS_POLL_MS);
    expect(statusPollMs(undefined)).toBe(STATUS_POLL_MS);
  });
});

describe('pairing', () => {
  it('tells when a Bridge took the code: paired at a new moment', () => {
    expect(codeExchanged(undefined, { paired: true, paired_at: '2026-10-15T12:00:00Z' })).toBe(
      true,
    );
    expect(codeExchanged(undefined, { paired: false })).toBe(false);
    // Making a code while a Bridge is paired: the old pairing is not the new one.
    const before = '2026-10-01T09:00:00Z';
    expect(codeExchanged(before, { paired: true, paired_at: before })).toBe(false);
    expect(codeExchanged(before, { paired: true, paired_at: '2026-10-15T12:00:00Z' })).toBe(true);
  });

  it('counts the code down to zero', () => {
    const now = Date.parse('2026-10-15T12:00:00Z');
    expect(secondsLeft('2026-10-15T12:15:00Z', now)).toBe(900);
    expect(secondsLeft('2026-10-15T11:59:00Z', now)).toBe(0);
    expect(secondsLeft('nonsense', now)).toBe(0);
  });
});

describe('status', () => {
  it('reads online, offline (heard before) or waiting (never heard)', () => {
    expect(presence({ online: true, heartbeat_at: '2026-10-15T12:00:00Z' })).toBe('online');
    expect(presence({ online: false, heartbeat_at: '2026-10-15T12:00:00Z' })).toBe('offline');
    expect(presence({ online: false })).toBe('waiting');
  });

  it('sums up a mapping', () => {
    const m = {
      library_id: 1,
      mount_path: '/libraries/fiction',
      mapped: true,
      writable: true,
      checked_path: 'A/B',
      error: '',
    };
    expect(mappingState(m)).toBe('ready');
    expect(mappingState({ ...m, writable: false })).toBe('readOnly');
    expect(mappingState({ ...m, mapped: false, error: 'size differs' })).toBe('notMapped');
    expect(mappingState(null)).toBe('unknown');
  });

  it('links only to an http(s) page', () => {
    expect(safeHttpUrl('http://192.168.1.20:8090/')).toBe('http://192.168.1.20:8090/');
    expect(safeHttpUrl('https://bridge.lan')).toBe('https://bridge.lan/');
    expect(safeHttpUrl('javascript:alert(1)')).toBeUndefined();
    expect(safeHttpUrl('data:text/html,hi')).toBeUndefined();
    expect(safeHttpUrl('/relative')).toBeUndefined();
    expect(safeHttpUrl(undefined)).toBeUndefined();
  });
});

describe('progress and results', () => {
  it('reads progress leniently', () => {
    expect(progressOf({ step: 'stat', message: 'Checking 3 files', done: 1, total: 3 })).toEqual({
      text: 'Checking 3 files',
      done: 1,
      total: 3,
    });
    expect(progressOf({ step: 'probe' })).toEqual({ text: 'probe' });
    expect(progressOf({ done: 2 })).toEqual({ text: undefined });
    expect(progressOf({ done: '2', total: 3 })).toEqual({ text: undefined });
    expect(progressOf({})).toEqual({});
    expect(progressOf(null)).toEqual({});
  });

  it("sums up bridge.verify's result, and nothing for an unknown shape", () => {
    expect(
      resultSummary({
        library_id: 1,
        mount_path: '/libraries/fiction',
        path: 'A/B',
        files: [
          { path: 'A/B/1.mp3', size: 10, expected_size: 10, ok: true },
          { path: 'A/B/2.mp3', size: 9, expected_size: 10, ok: false },
        ],
        writable: true,
        elapsed_ms: 1250,
      }),
    ).toEqual({
      files: { checked: 2, ok: 1 },
      writable: true,
      elapsedMs: 1250,
      mountPath: '/libraries/fiction',
    });
    expect(resultSummary({ episodes: 4 })).toBeNull();
    expect(resultSummary({})).toBeNull();
    expect(resultSummary(null)).toBeNull();
    // An audible.import's placed file is no check: not "1 file checked, it doesn't match".
    expect(
      resultSummary({
        library_id: 1,
        path: 'A/B',
        files: [{ path: 'A/B/B.m4b', size: 10 }],
        bytes: 10,
        enriched: true,
      }),
    ).toBeNull();
  });

  it('names the title an audible.import backs up, for no other kind', () => {
    expect(
      backupAsin({ kind: 'audible.import', params: { account: 'a', asin: 'B000000001' } }),
    ).toBe('B000000001');
    expect(backupAsin({ kind: 'bridge.verify', params: { asin: 'B000000001' } })).toBeUndefined();
    expect(backupAsin({ kind: 'audible.import', params: {} })).toBeUndefined();
  });

  it('turns the hold field into params', () => {
    expect(holdParams('')).toBeUndefined();
    expect(holdParams('0')).toBeUndefined();
    expect(holdParams(' 60 ')).toEqual({ hold_seconds: 60 });
    expect(holdParams('600')).toEqual({ hold_seconds: 600 });
    expect(holdParams('601')).toBeNull();
    expect(holdParams('-1')).toBeNull();
    expect(holdParams('1.5')).toBeNull();
    expect(holdParams('soon')).toBeNull();
  });
});

describe('bridgeCompose', () => {
  it("mounts each library read-write at the server's own path", () => {
    const c = bridgeCompose(['/mnt/books', '/mnt/kids', '/mnt/books', '']);
    expect(c).toContain('- /path/to/books:/mnt/books:rw');
    expect(c).toContain('- /path/to/kids:/mnt/kids:rw');
    expect(c.match(/:\/mnt\/books:rw/g)).toHaveLength(1);
    expect(c).toContain('# Each library folder, at the same path the server uses:');
    // No library yet: an example volume, said to be one.
    expect(bridgeCompose([])).toContain('- /path/to/audiobooks:/audiobooks:rw');
    expect(bridgeCompose([])).toContain('no library yet');
    expect(bridgeCompose([])).not.toContain('Each library folder');
    expect(c).toContain('image: ghcr.io/kodestar/audiosilo-bridge:latest');
    expect(c).toContain(`AUDIOSILO_BRIDGE_SERVER_URL: ${COMPOSE_SERVER_URL}`);
  });
});

describe('bridgeServerUrl', () => {
  it("offers the server's own address, or the compose name for a loopback one", () => {
    expect(bridgeServerUrl('http://192.168.1.20:8080')).toEqual({
      url: 'http://192.168.1.20:8080',
      loopback: false,
    });
    expect(bridgeServerUrl('http://127.0.0.1:19290')).toEqual({
      url: COMPOSE_SERVER_URL,
      loopback: true,
    });
  });
});

describe('serverScheduled', () => {
  const of = (kind: string, over: { params?: Record<string, unknown>; priority?: number } = {}) =>
    serverScheduled({ kind, params: {}, priority: 0, ...over });
  it('names the jobs the server queues itself: podcasts, Audible polls and syncs', () => {
    expect(of('podcast.fetch')).toBe(true);
    expect(of('podcast.retain')).toBe(true);
    expect(of('audible.poll')).toBe(true);
    expect(of('audible.sync')).toBe(true);
  });
  it('leaves out a follow and the book jobs, which someone asks for', () => {
    expect(of('podcast.subscribe')).toBe(false);
    expect(of('sidecars.generate')).toBe(false);
    expect(of('bridge.verify')).toBe(false);
  });
  it("reads a feed check by its origin: the scheduler's mark or priority, not a Check now", () => {
    expect(of('podcast.poll', { params: { scheduled: true } })).toBe(true);
    // Queued by the scheduler before the mark existed.
    expect(of('podcast.poll', { priority: -10 })).toBe(true);
    // A follower's Check now, its requester since deleted.
    expect(of('podcast.poll')).toBe(false);
    expect(of('podcast.poll', { params: { show_id: 'a1b2c3d4e5f60718' } })).toBe(false);
  });
});

describe('progress codes (server#224)', () => {
  const t = (key: string, opts?: Record<string, unknown>) => `${key} ${JSON.stringify(opts ?? {})}`;

  it('reads a known code with its params beside the English message', () => {
    const p = progressOf({
      step: 'download',
      message: 'Downloading section 2 of 3 from archive.org',
      message_code: 'downloading_section',
      message_params: { section: 2, sections: 3 },
      done: 1,
      total: 3,
    });
    expect(p).toEqual({
      text: 'Downloading section 2 of 3 from archive.org',
      said: { key: 'bridge.progress.downloading_section', values: { section: 2, sections: 3 } },
      done: 1,
      total: 3,
    });
    expect(progressText(t, p, 'en')).toBe(
      'bridge.progress.downloading_section {"section":"2","sections":"3"}',
    );
    // Its numbers read with the language's separators, as the count beside it.
    expect(
      progressText(
        t,
        {
          said: {
            key: 'bridge.progress.downloading_section',
            values: { section: 1200, sections: 1500 },
          },
        },
        'de',
      ),
    ).toBe('bridge.progress.downloading_section {"section":"1.200","sections":"1.500"}');
    // Only the params the code fills in are passed on.
    expect(
      progressOf({ message: 'Finding', message_code: 'finding_library', message_params: { x: 1 } })
        .said,
    ).toEqual({ key: 'bridge.progress.finding_library', values: {} });
  });

  it('counts once: no count when the step already names the total (server#671)', () => {
    const p = { done: 7, total: 61 };
    expect(progressCount(t, p, 'Downloading section 7 of 61', 'en')).toBeUndefined();
    expect(progressCount(t, { done: 1, total: 1200 }, 'Section 1 of 1.200', 'de')).toBeUndefined();
    // The section under way, one past those done (the LibriVox fetch's).
    expect(progressCount(t, p, 'Downloading section 8 of 61', 'en')).toBeUndefined();
    expect(progressCount(t, { done: 60, total: 61 }, 'Section 61 of 61', 'en')).toBeUndefined();
    // A step naming the total alone keeps the count of those done.
    expect(progressCount(t, p, 'Checking 61 files', 'en')).toBe(
      'bridge.jobs.count {"done":"7","total":"61"}',
    );
    // A step with no numbers, or other ones, keeps the count.
    expect(progressCount(t, p, 'Placing the book', 'en')).toBe(
      'bridge.jobs.count {"done":"7","total":"61"}',
    );
    expect(progressCount(t, p, 'Downloading section 7 of 610', 'en')).toBe(
      'bridge.jobs.count {"done":"7","total":"61"}',
    );
    expect(progressCount(t, p, undefined, 'en')).toBe(
      'bridge.jobs.count {"done":"7","total":"61"}',
    );
    expect(progressCount(t, {}, 'Placing the book', 'en')).toBeUndefined();
  });

  it("shows the Bridge's text for an older Bridge, an unknown code or missing params", () => {
    // An older Bridge sends no code.
    expect(
      progressText(t, progressOf({ step: 'stat', message: 'Comparing the files' }), 'en'),
    ).toBe('Comparing the files');
    // A newer Bridge's code this console doesn't know.
    expect(
      progressText(t, progressOf({ message: 'Reticulating', message_code: 'reticulating' }), 'en'),
    ).toBe('Reticulating');
    // A code missing a value it fills in, or with one of the wrong type.
    for (const message_params of [undefined, { section: 2 }, { section: 2, sections: {} }]) {
      expect(
        progressOf({ message: 'Downloading', message_code: 'downloading_section', message_params })
          .said,
      ).toBeUndefined();
    }
    expect(
      progressOf({
        message: 'x',
        message_code: 'library_not_writable',
        message_params: { library: ' ' },
      }).said,
    ).toBeUndefined();
    // Not an own key of the code list.
    expect(progressOf({ message: 'x', message_code: 'toString' }).said).toBeUndefined();
    expect(progressText(t, {}, 'en')).toBeUndefined();
  });

  it('has an English sentence for every code, filling in exactly its params', () => {
    const dict = en as Record<string, string>;
    const names = (s: string) => [...s.matchAll(/\{\{(\w+)\}\}/g)].map((m) => m[1]).sort();
    for (const [code, params] of Object.entries(PROGRESS_CODES)) {
      const sentence = dict[`bridge.progress.${code}`];
      expect(sentence, code).toBeTruthy();
      expect(names(sentence), code).toEqual([...params].sort());
    }
    const keys = Object.keys(dict).filter((k) => k.startsWith('bridge.progress.'));
    expect(keys).toHaveLength(Object.keys(PROGRESS_CODES).length);
  });

  it("keeps a failed job's coded last step", () => {
    const progress = {
      step: 'stat',
      message: 'Compared the files',
      message_code: 'compared_files',
    };
    expect(listedProgress({ state: 'failed', progress })).toEqual({
      text: 'Compared the files',
      said: { key: 'bridge.progress.compared_files', values: {} },
      last: true,
    });
    // A code alone (no message or step) is still the last step.
    expect(
      listedProgress({ state: 'failed', progress: { message_code: 'compared_files' } }),
    ).toEqual({ said: { key: 'bridge.progress.compared_files', values: {} }, last: true });
  });
});

describe('listedProgress', () => {
  const progress = { step: 'download', message: 'Downloading 2 of 3', done: 2, total: 3 };
  it("shows an open job's step, and a failed or cancelled job's last one (server#386)", () => {
    expect(listedProgress({ state: 'running', progress })).toEqual({
      text: 'Downloading 2 of 3',
      done: 2,
      total: 3,
    });
    for (const state of ['failed', 'cancelled'] as const) {
      expect(listedProgress({ state, progress })).toEqual({
        text: 'Downloading 2 of 3',
        done: 2,
        total: 3,
        last: true,
      });
    }
    expect(listedProgress({ state: 'failed', progress: {} })).toEqual({});
  });
  it("drops a done job's last step", () => {
    expect(listedProgress({ state: 'done', progress })).toEqual({});
  });
});

describe('failureCode', () => {
  const codes = ['exists', 'disk_full'] as const;
  it("reads a job's known code from its result, else its error (server#386)", () => {
    expect(failureCode({ result: { code: 'exists' }, error: 'disk_full' }, codes)).toBe('exists');
    expect(failureCode({ result: { code: ' disk_full ' } }, codes)).toBe('disk_full');
    expect(failureCode({ result: {}, error: 'disk_full: no space left' }, codes)).toBe('disk_full');
    expect(failureCode({ result: null, error: 'exists' }, codes)).toBe('exists');
  });
  it('names nothing it does not know, even when the error would', () => {
    expect(failureCode({ result: { code: 'mystery' }, error: 'exists' }, codes)).toBeUndefined();
    expect(failureCode({ error: 'exists_not' }, codes)).toBeUndefined();
    expect(failureCode({}, codes)).toBeUndefined();
  });
});

describe('tracked jobs', () => {
  it('polls only an open job, and stops for one that is gone', () => {
    expect(jobPollMs(undefined)).toBe(false);
    expect(jobPollMs({ state: 'running' })).toBe(JOBS_POLL_OPEN_MS);
    expect(jobPollMs({ state: 'done' })).toBe(false);
    expect(jobGone(new ApiError(404, 'job not found'))).toBe(true);
    expect(jobGone(new ApiError(502, 'bad gateway'))).toBe(false);
    expect(jobGone(new Error('offline'))).toBe(false);
    expect(jobGone(null)).toBe(false);
  });
});
