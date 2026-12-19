import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { keys, REPORT_STATUS_POLL_MS, UPCOMING_CHECK_POLL_MS } from '@/api/hooks';
import { setToken } from '@/api/token';
import { formatHourMinute } from '@/lib/format';
import { mockFetch, type MockRoute } from '@/test/fetch-mock';
import {
  matchRun,
  mirrorStatus,
  mixedAutoBatch,
  mirrorSystem,
  settingsWith,
  settingsWithMetadata,
  systemStatus,
} from '@/test/fixtures';
import { renderApp } from '@/test/render-app';
import { patchEcho, signedInRoutes } from '@/test/routes';
import { REPORT_WATCH_MS, type SettingsPage } from './settings-model';

// Server > Settings: topics, forms that send only what changed, refusals on
// their field, locked and restart settings, and the switches that save at once.

function routes(over: Record<string, MockRoute> = {}) {
  return signedInRoutes({
    'GET /admin/system': { body: systemStatus() },
    ...over,
  });
}

beforeEach(() => setToken('stored'));
afterEach(() => vi.useRealTimers());

describe('settings', () => {
  it.each([
    '/server?topic=audible',
    '/server/settings?topic=audible',
    '/server?topic=unknown',
    '/server?topic=',
    '/server?topic=general',
  ])('replaces an unavailable topic with the General URL: %s', async (path) => {
    mockFetch(routes());
    const { router } = renderApp(path);
    expect(await screen.findByRole('textbox', { name: 'Server name' })).toBeInTheDocument();
    await waitFor(() => expect(router.state.location.href).toBe('/server'));
    const nav = screen.getByRole('navigation', { name: 'Settings topics' });
    expect(within(nav).getByRole('link', { name: 'General' })).toHaveAttribute(
      'aria-current',
      'page',
    );
  });

  it('normalizes a module topic when its module is turned off', async () => {
    const base = settingsWith();
    mockFetch(
      routes({
        'GET /admin/settings': { body: settingsWith({ modules: { audible: true } }) },
        'GET /admin/audible/accounts': { body: { accounts: [] } },
        'GET /admin/audible/titles': { body: { titles: [], next: '' } },
        'GET /admin/bridge': { body: { paired: false, kinds: [] } },
      }),
    );
    const { router, queryClient } = renderApp('/server?topic=audible');
    await screen.findByRole('heading', { name: 'Audible titles' });
    act(() => queryClient.setQueryData(keys.settings, base));
    await waitFor(() => expect(router.state.location.href).toBe('/server'));
    expect(screen.getByRole('textbox', { name: 'Server name' })).toBeInTheDocument();
  });

  it('keeps a settings draft on Cancel and discards it when leaving', async () => {
    mockFetch(routes());
    const { router } = renderApp('/server');
    const user = userEvent.setup();
    const name = await screen.findByRole('textbox', { name: 'Server name' });
    await user.type(name, 'Hearthside');
    // The browser's own unload prompt covers reload and closing the tab.
    expect(router.history._getBlockers().some((b) => b.enableBeforeUnload === true)).toBe(true);
    const network = screen.getByRole('link', { name: 'Network & HTTPS' });
    await user.click(network);
    let dialog = await screen.findByRole('dialog', { name: 'Leave without saving?' });
    await user.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(name).toHaveValue('Hearthside');
    expect(router.state.location.search).toEqual({});
    await user.click(network);
    dialog = await screen.findByRole('dialog', { name: 'Leave without saving?' });
    await user.click(within(dialog).getByRole('button', { name: 'Discard and leave' }));
    await waitFor(() => expect(router.state.location.search).toEqual({ topic: 'network' }));
    await user.click(screen.getByRole('link', { name: 'General' }));
    expect(await screen.findByRole('textbox', { name: 'Server name' })).toHaveValue('');
  });

  it('keeps one guard for multiple cards and clears it after reset and save', async () => {
    const base = settingsWith();
    mockFetch(routes({ 'PATCH /admin/settings': patchEcho(base) }));
    const { router } = renderApp('/server');
    const user = userEvent.setup();
    const name = await screen.findByRole('textbox', { name: 'Server name' });
    const days = screen.getByRole('textbox', { name: 'Days to keep sessions' });
    await user.type(name, 'Hearthside');
    await user.clear(days);
    await user.type(days, '90');
    await user.click(within(name.closest('section')!).getByRole('button', { name: 'Reset' }));
    await user.click(screen.getByRole('link', { name: 'Network & HTTPS' }));
    const dialog = await screen.findByRole('dialog', { name: 'Leave without saving?' });
    expect(screen.getAllByRole('dialog')).toHaveLength(1);
    await user.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await user.click(
      within(days.closest('section')!).getByRole('button', { name: 'Save changes' }),
    );
    await screen.findByText('Listening history saved');
    expect(router.history._getBlockers()).toHaveLength(0);
    await user.click(screen.getByRole('link', { name: 'Network & HTTPS' }));
    await waitFor(() => expect(router.state.location.search).toEqual({ topic: 'network' }));
    expect(screen.queryByRole('dialog', { name: 'Leave without saving?' })).not.toBeInTheDocument();
  });

  it('polls an enabled report until its delayed result arrives, then stops', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    const base = settingsWith();
    let report = settingsWith({
      metadata: {
        ...base.metadata,
        report_unknown: true,
        report_status: { state: 'never', last_sent: 0 },
      },
    });
    const calls = mockFetch(routes({ 'GET /admin/settings': () => ({ body: report }) }));
    renderApp('/server?topic=metadata');
    expect(await screen.findByTestId('report-run')).toHaveTextContent('Not sent yet');
    report = settingsWith({
      metadata: {
        ...report.metadata,
        report_status: { state: 'ok', last_sent: 3, last_run_at: new Date().toISOString() },
      },
    });
    await act(() => vi.advanceTimersByTimeAsync(REPORT_STATUS_POLL_MS));
    await waitFor(() =>
      expect(screen.getByTestId('report-run')).toHaveTextContent('3 unknown ASINs sent'),
    );
    const reads = () => calls.filter((c) => c.path === '/admin/settings').length;
    // Settled: the status changes once a day, so it isn't asked again (server#335).
    const settled = reads();
    await act(() => vi.advanceTimersByTimeAsync(REPORT_STATUS_POLL_MS * 3));
    expect(reads()).toBe(settled);
  });

  it('stops polling a pending report on leaving the topic', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    const base = settingsWith();
    const pending = settingsWith({
      metadata: {
        ...base.metadata,
        report_unknown: true,
        report_status: { state: 'never', last_sent: 0 },
      },
    });
    const calls = mockFetch(routes({ 'GET /admin/settings': { body: pending } }));
    const { router, unmount } = renderApp('/server?topic=metadata');
    await screen.findByTestId('report-run');
    const reads = () => calls.filter((c) => c.path === '/admin/settings').length;
    // Still polling while the topic is shown.
    const before = reads();
    await act(() => vi.advanceTimersByTimeAsync(REPORT_STATUS_POLL_MS));
    expect(reads()).toBeGreaterThan(before);
    await act(() =>
      router.navigate({ to: '/server/{-$section}', params: { section: undefined }, search: {} }),
    );
    const afterLeave = reads();
    await act(() => vi.advanceTimersByTimeAsync(REPORT_STATUS_POLL_MS * 2));
    expect(reads()).toBe(afterLeave);
    unmount();
    await act(() => vi.advanceTimersByTimeAsync(REPORT_STATUS_POLL_MS));
    expect(reads()).toBe(afterLeave);
  });

  it("watches a switch-on for its run, then stops once it's recorded", async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    const base = settingsWith();
    const earlier = new Date(Date.now() - 3 * 86_400_000).toISOString();
    let current = settingsWith({
      metadata: {
        ...base.metadata,
        report_unknown: false,
        report_status: { state: 'ok', last_sent: 2, last_run_at: earlier },
      },
    });
    const calls = mockFetch(
      routes({
        'GET /admin/settings': () => ({ body: current }),
        'PATCH /admin/settings': () => {
          current = settingsWith({
            metadata: { ...current.metadata, report_unknown: true },
          });
          return { body: current };
        },
      }),
    );
    renderApp('/server?topic=metadata');
    const user = userEvent.setup();
    await user.click(
      await screen.findByRole('switch', { name: 'Help complete the community database' }),
    );
    await screen.findByText('Reporting unknown ASINs is on');
    const reads = () => calls.filter((c) => c.path === '/admin/settings').length;
    const before = reads();
    // The run hasn't been recorded yet: still asked.
    await act(() => vi.advanceTimersByTimeAsync(REPORT_STATUS_POLL_MS));
    await waitFor(() => expect(reads()).toBe(before + 1));
    current = settingsWith({
      metadata: {
        ...current.metadata,
        report_status: { state: 'ok', last_sent: 5, last_run_at: new Date().toISOString() },
      },
    });
    await act(() => vi.advanceTimersByTimeAsync(REPORT_STATUS_POLL_MS));
    await waitFor(() =>
      expect(screen.getByTestId('report-run')).toHaveTextContent('5 unknown ASINs sent'),
    );
    const recorded = reads();
    await act(() => vi.advanceTimersByTimeAsync(REPORT_STATUS_POLL_MS * 3));
    expect(reads()).toBe(recorded);
  });

  it('keeps a saved report toggle when an older status poll finishes afterwards', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    const base = settingsWith();
    const on = settingsWith({ metadata: { ...base.metadata, report_unknown: true } });
    let finishPoll!: () => void;
    const poll = new Promise<void>((resolve) => {
      finishPoll = resolve;
    });
    let reads = 0;
    mockFetch(
      routes({
        'GET /admin/settings': async () => {
          if (++reads > 1) await poll;
          return { body: on };
        },
        'PATCH /admin/settings': patchEcho(on),
      }),
    );
    const { queryClient } = renderApp('/server?topic=metadata');
    const user = userEvent.setup();
    const toggle = await screen.findByRole('switch', {
      name: 'Help complete the community database',
    });
    await act(() => vi.advanceTimersByTimeAsync(REPORT_STATUS_POLL_MS));
    expect(reads).toBe(2);
    await user.click(toggle);
    await screen.findByText('Reporting unknown ASINs is off');
    await act(async () => {
      finishPoll();
      await poll;
    });
    await waitFor(() => expect(queryClient.isFetching({ queryKey: keys.settings })).toBe(0));
    expect(toggle).not.toBeChecked();
    expect(screen.queryByTestId('report-run')).not.toBeInTheDocument();
  });

  it('preserves settings drafts and their guard when a status poll fails and recovers', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    const base = settingsWith();
    const on = settingsWith({ metadata: { ...base.metadata, report_unknown: true } });
    let reads = 0;
    let fail = true;
    mockFetch(
      routes({
        'GET /admin/settings': () => (++reads > 1 && fail ? 'network-error' : { body: on }),
      }),
    );
    const { router } = renderApp('/server?topic=metadata');
    const user = userEvent.setup();
    const address = await screen.findByRole('textbox', { name: 'Service address' });
    await user.clear(address);
    await user.type(address, 'https://metadata.example.com');
    await act(() => vi.advanceTimersByTimeAsync(REPORT_STATUS_POLL_MS));
    await screen.findByText("Settings couldn't load");
    expect(screen.getByRole('textbox', { name: 'Service address' })).toHaveValue(
      'https://metadata.example.com',
    );
    expect(router.history._getBlockers()).toHaveLength(1);
    fail = false;
    await user.click(screen.getByRole('button', { name: 'Try again' }));
    await waitFor(() =>
      expect(screen.queryByText("Settings couldn't load")).not.toBeInTheDocument(),
    );
    expect(screen.getByRole('textbox', { name: 'Service address' })).toHaveValue(
      'https://metadata.example.com',
    );
    expect(router.history._getBlockers()).toHaveLength(1);
  });

  it('clears the draft guard when a successful save normalizes to the existing value', async () => {
    const base = settingsWith();
    mockFetch(routes({ 'PATCH /admin/settings': { body: base } }));
    const { router } = renderApp('/server');
    const user = userEvent.setup();
    const name = await screen.findByRole('textbox', { name: 'Server name' });
    await user.type(name, '   ');
    await user.click(
      within(name.closest('section')!).getByRole('button', { name: 'Save changes' }),
    );
    await screen.findByText('Server details saved');
    await waitFor(() => expect(router.history._getBlockers()).toHaveLength(0));
    expect(name).toHaveValue('');
    await user.click(screen.getByRole('link', { name: 'Network & HTTPS' }));
    await waitFor(() => expect(router.state.location.search).toEqual({ topic: 'network' }));
  });

  it('stops report polling when reporting or metadata is switched off', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    const base = settingsWith();
    const on = settingsWith({ metadata: { ...base.metadata, report_unknown: true } });
    const calls = mockFetch(routes({ 'GET /admin/settings': { body: on } }));
    const { queryClient } = renderApp('/server?topic=metadata');
    await screen.findByTestId('report-run');
    const reads = () => calls.filter((c) => c.path === '/admin/settings').length;
    const before = reads();
    for (const metadata of [
      { ...on.metadata, report_unknown: false },
      { ...on.metadata, enabled: false },
    ]) {
      act(() => queryClient.setQueryData(keys.settings, settingsWith({ metadata })));
      await waitFor(() => expect(screen.queryByTestId('report-run')).not.toBeInTheDocument());
      await act(() => vi.advanceTimersByTimeAsync(REPORT_STATUS_POLL_MS * 2));
      expect(reads()).toBe(before);
    }
  });

  it('opens on General and moves between topics', async () => {
    mockFetch(routes());
    const { router } = renderApp('/server');
    expect(await screen.findByRole('textbox', { name: 'Server name' })).toBeInTheDocument();
    const nav = screen.getByRole('navigation', { name: 'Settings topics' });
    expect(within(nav).getByRole('link', { name: 'General' })).toHaveAttribute(
      'aria-current',
      'page',
    );
    await userEvent.setup().click(within(nav).getByRole('link', { name: 'Demo mode' }));
    await waitFor(() => expect(router.state.location.search).toEqual({ topic: 'demo' }));
    expect(await screen.findByRole('switch', { name: 'Enable demo mode' })).toBeInTheDocument();
    // Only the open topic reads as current (General's empty search matches every topic).
    expect(within(nav).getByRole('link', { name: 'Demo mode' })).toHaveAttribute(
      'aria-current',
      'page',
    );
    expect(within(nav).getByRole('link', { name: 'General' })).not.toHaveAttribute('aria-current');
  });

  it('saves only the changed fields and says they apply now', async () => {
    const base = settingsWith();
    const calls = mockFetch(routes({ 'PATCH /admin/settings': patchEcho(base) }));
    renderApp('/server');
    const user = userEvent.setup();
    const name = await screen.findByRole('textbox', { name: 'Server name' });
    const save = within(name.closest('section') as HTMLElement).getByRole('button', {
      name: 'Save changes',
    });
    expect(save).toBeDisabled();
    await user.type(name, 'Hearthside');
    await user.click(save);
    expect(await screen.findByText('Server details saved')).toBeInTheDocument();
    expect(screen.getByText('Applied now. No restart needed.')).toBeInTheDocument();
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
      general: { name: 'Hearthside' },
    });
  });

  it('keeps listening sessions for the days set', async () => {
    const base = settingsWith();
    const calls = mockFetch(routes({ 'PATCH /admin/settings': patchEcho(base) }));
    renderApp('/server');
    const user = userEvent.setup();
    const days = await screen.findByRole('textbox', { name: 'Days to keep sessions' });
    expect(days).toHaveValue('400');
    await user.clear(days);
    await user.type(days, '90');
    await user.click(
      within(days.closest('section') as HTMLElement).getByRole('button', { name: 'Save changes' }),
    );
    expect(await screen.findByText('Listening history saved')).toBeInTheDocument();
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
      general: { session_days: 90 },
    });
  });

  it('says a day count outside the range in a sentence and sends nothing (ADMIN-08)', async () => {
    const calls = mockFetch(routes({ 'PATCH /admin/settings': patchEcho(settingsWith()) }));
    renderApp('/server');
    const user = userEvent.setup();
    const days = await screen.findByRole('textbox', { name: 'Days to keep sessions' });
    await user.clear(days);
    await user.type(days, '5');
    expect(await screen.findByText('Enter a whole number from 30 to 3,650.')).toBeInTheDocument();
    await user.click(
      within(days.closest('section') as HTMLElement).getByRole('button', { name: 'Save changes' }),
    );
    expect(calls.some((c) => c.method === 'PATCH')).toBe(false);
  });

  it('saves the home address under the public one, and locks it to its variable', async () => {
    const base = settingsWith();
    const calls = mockFetch(routes({ 'PATCH /admin/settings': patchEcho(base) }));
    renderApp('/server');
    const user = userEvent.setup();
    const home = await screen.findByRole('textbox', { name: 'Home address' });
    expect(home).toHaveAttribute('placeholder', 'http://192.168.1.20:8080');
    expect(home.closest('section')).toBe(
      screen.getByRole('textbox', { name: 'Public address' }).closest('section'),
    );
    await user.type(home, 'http://192.168.1.20:8080');
    await user.click(
      within(home.closest('section') as HTMLElement).getByRole('button', { name: 'Save changes' }),
    );
    expect(await screen.findByText('Server details saved')).toBeInTheDocument();
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
      general: { lan_url: 'http://192.168.1.20:8080' },
    });
  });

  it('locks the home address the environment sets', async () => {
    mockFetch(
      routes({
        'GET /admin/settings': {
          body: settingsWith({
            general: {
              name: '',
              public_url: '',
              lan_url: 'http://nas.local:8080',
              update_check: true,
              session_days: 400,
            },
            locked: { 'general.lan_url': 'AUDIOSILO_LAN_URL' },
          }),
        },
      }),
    );
    renderApp('/server');
    expect(await screen.findByRole('textbox', { name: 'Home address' })).toBeDisabled();
    expect(screen.getByText('Set by AUDIOSILO_LAN_URL')).toBeInTheDocument();
  });

  it('shows a refusal on the field it names and keeps the edit', async () => {
    mockFetch(
      routes({
        'PATCH /admin/settings': {
          status: 400,
          body: {
            error: 'general.public_url: must be an address starting with https:// or http://',
            code: 'invalid_setting',
            field: 'general.public_url',
          },
        },
      }),
    );
    renderApp('/server');
    const user = userEvent.setup();
    const url = await screen.findByRole('textbox', { name: 'Public address' });
    await user.type(url, 'books.example.com');
    await user.click(
      within(url.closest('section') as HTMLElement).getByRole('button', { name: 'Save changes' }),
    );
    expect(await screen.findByRole('alert')).toHaveTextContent('must be an address starting with');
    expect(url).toHaveAttribute('aria-invalid', 'true');
    expect(url).toHaveValue('books.example.com');
  });

  it('locks a setting the environment sets', async () => {
    mockFetch(
      routes({
        'GET /admin/settings': {
          body: settingsWith({
            general: {
              name: '',
              public_url: 'https://env.example.com',
              lan_url: '',
              update_check: true,
              session_days: 400,
            },
            locked: { 'general.public_url': 'AUDIOSILO_PUBLIC_URL' },
          }),
        },
      }),
    );
    renderApp('/server');
    expect(await screen.findByRole('textbox', { name: 'Public address' })).toBeDisabled();
    expect(screen.getByText('Set by AUDIOSILO_PUBLIC_URL')).toBeInTheDocument();
  });

  it('offers no save on a card the environment sets entirely', async () => {
    mockFetch(
      routes({
        'GET /admin/settings': {
          body: settingsWith({
            network: { ...settingsWith().network, tls_mode: 'off' },
            locked: { 'network.tls_mode': 'AUDIOSILO_TLS_MODE' },
          }),
        },
      }),
    );
    renderApp('/server?topic=network');
    expect(await screen.findByText('Set by AUDIOSILO_TLS_MODE')).toBeInTheDocument();
    // Only the Network card (listen address, proxies, origins) can be saved.
    expect(screen.getAllByRole('button', { name: 'Save changes' })).toHaveLength(1);
  });

  it('asks before saving a restart setting, then lists it as waiting', async () => {
    const base = settingsWith();
    const calls = mockFetch(
      routes({
        'PATCH /admin/settings': patchEcho(base, { restart_pending: ['network.bind'] }),
      }),
    );
    renderApp('/server?topic=network');
    const user = userEvent.setup();
    const bind = await screen.findByRole('textbox', { name: 'Listen address' });
    await user.clear(bind);
    await user.type(bind, '0.0.0.0:9443');
    const card = bind.closest('section') as HTMLElement;
    await user.click(within(card).getByRole('button', { name: 'Save changes' }));
    const dialog = await screen.findByRole('dialog', {
      name: 'Save and apply at the next restart?',
    });
    await user.click(within(dialog).getByRole('button', { name: 'Save changes' }));
    expect(
      await screen.findByText('Restart AudioSilo to finish applying your changes'),
    ).toBeInTheDocument();
    expect(screen.getByText(/Listen address\. Until then/)).toBeInTheDocument();
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
      network: { bind: '0.0.0.0:9443' },
    });
  });

  it("asks for certificate names only with Let's Encrypt, one per line", async () => {
    const base = settingsWith();
    const calls = mockFetch(routes({ 'PATCH /admin/settings': patchEcho(base) }));
    renderApp('/server?topic=network');
    const user = userEvent.setup();
    expect(await screen.findByText(/^Valid · [\d,]+ days left$/)).toBeInTheDocument();
    expect(screen.queryByRole('textbox', { name: 'Certificate names' })).not.toBeInTheDocument();
    await user.click(screen.getByRole('radio', { name: /Let's Encrypt/ }));
    const hosts = screen.getByRole('textbox', { name: 'Certificate names' });
    await user.type(hosts, 'books.example.com{Enter}audio.example.com');
    const card = hosts.closest('section') as HTMLElement;
    await user.click(within(card).getByRole('button', { name: 'Save changes' }));
    await user.click(
      within(await screen.findByRole('dialog')).getByRole('button', { name: 'Save changes' }),
    );
    await waitFor(() =>
      expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
        network: { tls_mode: 'autocert', tls_hosts: ['books.example.com', 'audio.example.com'] },
      }),
    );
  });

  it('offers plain HTTP at home only with a self-signed certificate, saved for the restart', async () => {
    const base = settingsWith();
    const calls = mockFetch(
      routes({
        'PATCH /admin/settings': patchEcho(base, { restart_pending: ['network.tls_home_http'] }),
      }),
    );
    renderApp('/server?topic=network');
    const user = userEvent.setup();
    const toggle = await screen.findByRole('switch', { name: 'Plain HTTP at home' });
    expect(toggle).toBeChecked();
    // Other modes have no use for it.
    await user.click(screen.getByRole('radio', { name: /Let's Encrypt/ }));
    expect(screen.queryByRole('switch', { name: 'Plain HTTP at home' })).not.toBeInTheDocument();
    await user.click(screen.getByRole('radio', { name: /Self-signed/ }));
    const again = screen.getByRole('switch', { name: 'Plain HTTP at home' });
    await user.click(again);
    const card = again.closest('section') as HTMLElement;
    await user.click(within(card).getByRole('button', { name: 'Save changes' }));
    await user.click(
      within(await screen.findByRole('dialog')).getByRole('button', { name: 'Save changes' }),
    );
    await waitFor(() =>
      expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
        network: { tls_home_http: false },
      }),
    );
    expect(await screen.findByText(/Plain HTTP at home\. Until then/)).toBeInTheDocument();
  });

  it('turns the update check off at once', async () => {
    const base = settingsWith();
    const calls = mockFetch(routes({ 'PATCH /admin/settings': patchEcho(base) }));
    renderApp('/server');
    const toggle = await screen.findByRole('switch', { name: 'Check for new versions' });
    expect(toggle).toBeChecked();
    await userEvent.setup().click(toggle);
    expect(await screen.findByText('Update check is off')).toBeInTheDocument();
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
      general: { update_check: false },
    });
  });

  it('turns community metadata off', async () => {
    const base = settingsWith();
    const calls = mockFetch(routes({ 'PATCH /admin/settings': patchEcho(base) }));
    renderApp('/server?topic=metadata');
    const toggle = await screen.findByRole('switch', { name: 'Look up community metadata' });
    expect(toggle).toBeChecked();
    expect(await screen.findByText('Responding · 84 ms')).toBeInTheDocument();
    // An older server sends no upcoming switch: none is shown.
    expect(
      screen.queryByRole('switch', { name: 'Match new books when they are added' }),
    ).toBeNull();
    expect(screen.queryByRole('switch', { name: 'Check for upcoming releases' })).toBeNull();
    expect(
      screen.queryByRole('switch', { name: 'Help complete the community database' }),
    ).toBeNull();
    await userEvent.setup().click(toggle);
    expect(await screen.findByText('Community metadata is off')).toBeInTheDocument();
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({ metadata: { enabled: false } });
    expect(toggle).not.toBeChecked();
  });

  it('saves matching on add in either direction and links the newest automatic result to Health', async () => {
    const state = settingsWithMetadata({ auto_match: false });
    const auto = matchRun({
      id: 8,
      auto: true,
      applied_at: new Date(Date.now() - 7_200_000).toISOString(),
    });
    auto.counts = { ...auto.counts, auto: 12, pending: 0, applied: 12, review: 3 };
    const calls = mockFetch(
      routes({
        'GET /admin/settings': { body: state },
        'PATCH /admin/settings': patchEcho(state),
        'GET /admin/match-runs': {
          body: { runs: [matchRun({ id: 9 }), auto, matchRun({ id: 7, auto: true })], region: '' },
        },
      }),
    );
    renderApp('/server?topic=metadata');
    const toggle = await screen.findByRole('switch', {
      name: 'Match new books when they are added',
    });
    expect(toggle).not.toBeChecked();
    const user = userEvent.setup();
    await user.click(toggle);
    expect(
      await screen.findByText(
        'New books are matched from now on. To match the books already here, use Match automatically in Health.',
      ),
    ).toBeVisible();
    expect(toggle).toBeChecked();
    expect(toggle).toHaveAccessibleDescription(/12 filled in, 3 for you to review, 2 hr. ago/);
    expect(screen.getByRole('link', { name: 'Not matched to community metadata' })).toHaveAttribute(
      'href',
      '/admin/health?issue=unmatched',
    );
    await user.click(toggle);
    expect(await screen.findByText('Matching new books is off')).toBeVisible();
    expect(toggle).not.toBeChecked();
    expect(calls.filter((c) => c.method === 'PATCH').map((c) => c.body)).toEqual([
      { metadata: { auto_match: true } },
      { metadata: { auto_match: false } },
    ]);
  });

  it('counts what Health shows after a mixed batch, and says when an outage lets matching go on', async () => {
    const list = mixedAutoBatch();
    mockFetch(
      routes({
        'GET /admin/settings': { body: settingsWithMetadata({ auto_match: true }) },
        'GET /admin/match-runs': { body: list },
      }),
    );
    renderApp('/server?topic=metadata');
    const toggle = await screen.findByRole('switch', {
      name: 'Match new books when they are added',
    });
    // The newer refresh held nothing; the match run Health shows holds one.
    await waitFor(() =>
      expect(toggle).toHaveAccessibleDescription(/1 filled in, 1 for you to review/),
    );
    const time = formatHourMinute(list.auto_match!.retry_at!, 'en');
    expect(toggle).toHaveAccessibleDescription(
      new RegExp(
        `The community metadata service didn't answer\\. New books will be matched again at ${time}\\.`,
      ),
    );
  });

  it.each([true, false])(
    'explains why automatic matching cannot be changed (metadata enabled: %s)',
    async (enabled) => {
      const settings = settingsWithMetadata(
        { enabled, auto_match: true },
        enabled ? { 'metadata.auto_match': 'AUDIOSILO_METADATA_AUTO_MATCH' } : {},
      );
      const calls = mockFetch(routes({ 'GET /admin/settings': { body: settings } }));
      renderApp('/server?topic=metadata');
      const toggle = await screen.findByRole('switch', {
        name: 'Match new books when they are added',
      });
      expect(toggle).toHaveAttribute('aria-disabled', 'true');
      if (enabled) {
        expect(toggle).toBeChecked();
        expect(screen.getByText('Set by AUDIOSILO_METADATA_AUTO_MATCH')).toBeVisible();
      } else {
        expect(toggle).not.toBeChecked();
        expect(toggle).toHaveAccessibleDescription(/Needs community metadata on/);
      }
      await userEvent.setup().click(toggle);
      expect(calls.some((c) => c.method === 'PATCH')).toBe(false);
    },
  );

  it('switches the upcoming releases check, and says how its last run went', async () => {
    const base = settingsWith();
    // One instant for both: a run is a success only when the two are equal.
    const ranAt = new Date(Date.now() - 2 * 3_600_000).toISOString();
    const on = settingsWith({
      metadata: {
        ...base.metadata,
        upcoming: true,
        upcoming_window_days: 90,
        upcoming_status: {
          last_run_at: ranAt,
          last_success_at: ranAt,
          series: 12,
          items: 5,
        },
      },
    });
    const calls = mockFetch(
      routes({ 'GET /admin/settings': { body: on }, 'PATCH /admin/settings': patchEcho(on) }),
    );
    renderApp('/server?topic=metadata');
    const toggle = await screen.findByRole('switch', { name: 'Check for upcoming releases' });
    expect(toggle).toBeChecked();
    expect(screen.getByTestId('upcoming-run')).toHaveTextContent(
      'Last checked 2 hr. ago: 12 series, 5 books coming or missing',
    );
    // The window is read-only, from the server's config.
    expect(screen.getByTestId('upcoming-window')).toHaveTextContent('90 days');
    await userEvent.setup().click(toggle);
    expect(await screen.findByText('Upcoming releases check is off')).toBeInTheDocument();
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
      metadata: { upcoming: false },
    });
    expect(toggle).not.toBeChecked();
    expect(screen.queryByTestId('upcoming-run')).not.toBeInTheDocument();
    expect(screen.getByTestId('upcoming-window')).toBeInTheDocument();
  });

  it('requests a full upcoming check by keyboard and refreshes its last result', async () => {
    const state = settingsWith();
    state.metadata.upcoming = true;
    let requested = false;
    const ranAt = new Date().toISOString();
    const calls = mockFetch(
      routes({
        'GET /admin/settings': () => ({ body: state }),
        'POST /admin/upcoming/check': () => {
          requested = true;
          state.metadata.upcoming_status = {
            last_run_at: ranAt,
            last_success_at: ranAt,
            series: 3,
            items: 8,
          };
          return { status: 202 };
        },
      }),
    );
    renderApp('/server?topic=metadata');
    const button = await screen.findByRole('button', { name: 'Check now' });
    button.focus();
    await userEvent.setup().keyboard('{Enter}');
    expect(await screen.findByText('Upcoming releases check requested')).toBeInTheDocument();
    await waitFor(() => expect(screen.getByTestId('upcoming-run')).toHaveTextContent('8 books'));
    expect(requested).toBe(true);
    expect(calls.some((c) => c.method === 'PATCH')).toBe(false);
  });

  describe('Check now, until its result lands (server#653)', () => {
    const RAN = new Date(Date.now() - 2 * 3_600_000).toISOString();
    const ran = (at: string, items: number) => ({
      last_run_at: at,
      last_success_at: at,
      series: 3,
      items,
    });

    /** A server that takes the check and records nothing until `state` is changed. */
    function checkServer(over: Record<string, MockRoute> = {}) {
      const state = settingsWith();
      state.metadata.upcoming = true;
      state.metadata.upcoming_status = ran(RAN, 5);
      const calls = mockFetch(
        routes({
          'GET /admin/settings': () => ({ body: structuredClone(state) }),
          'PATCH /admin/settings': (req) => {
            Object.assign(state.metadata, (req.body as { metadata: object }).metadata);
            return { body: structuredClone(state) };
          },
          'POST /admin/upcoming/check': { status: 202 },
          ...over,
        }),
      );
      const reads = () => calls.filter((c) => c.path === '/admin/settings').length;
      return { state, calls, reads };
    }
    const run = () => screen.getByTestId('upcoming-run');
    const button = () => screen.getByRole('button', { name: 'Check now' });
    const held = () => expect(button()).toHaveAttribute('aria-disabled', 'true');
    const ready = () => expect(button()).not.toHaveAttribute('aria-disabled', 'true');
    const press = async () => {
      await userEvent.setup().click(await screen.findByRole('button', { name: 'Check now' }));
      await screen.findByText('Upcoming releases check requested');
    };
    const poll = (n = 1) => act(() => vi.advanceTimersByTimeAsync(UPCOMING_CHECK_POLL_MS * n + 1));

    it.each([
      ['a result', (at: string) => ran(at, 8), /^Last checked .+ 8 books coming or missing$/],
      [
        'a failure',
        (at: string) => ({ ...ran(RAN, 5), last_run_at: at, last_error: 'no answer' }),
        /^Last check failed .+: no answer$/,
      ],
    ] as const)('says Checking and holds the button until %s lands', async (_, landed, text) => {
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
      const { state, calls, reads } = checkServer();
      renderApp('/server?topic=metadata');
      expect(await screen.findByTestId('upcoming-run')).toHaveTextContent('5 books');
      await press();
      expect(run()).toHaveTextContent(/^Checking\.\.\.$/);
      held();
      // Still running: the old result stays away, and a second press sends nothing.
      await poll(2);
      expect(run()).toHaveTextContent(/^Checking\.\.\.$/);
      await userEvent.setup().click(button());
      expect(calls.filter((c) => c.path === '/admin/upcoming/check')).toHaveLength(1);

      state.metadata.upcoming_status = landed(new Date().toISOString());
      await poll();
      await waitFor(() => expect(run()).toHaveTextContent(text));
      ready();
      // Landed: nothing more is asked.
      const settled = reads();
      await poll(4);
      expect(reads()).toBe(settled);
    });

    it('takes no earlier run the page had not heard of for the result', async () => {
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
      const { state } = checkServer();
      renderApp('/server?topic=metadata');
      expect(await screen.findByTestId('upcoming-run')).toHaveTextContent('5 books');
      // The daily run, since the page read the settings.
      state.metadata.upcoming_status = ran(new Date(Date.now() - 60_000).toISOString(), 6);
      await press();
      await poll();
      expect(run()).toHaveTextContent(/^Checking\.\.\.$/);
      held();
      state.metadata.upcoming_status = ran(new Date().toISOString(), 8);
      await poll();
      await waitFor(() => expect(run()).toHaveTextContent('8 books'));
    });

    it('goes back to the last result when the request fails', async () => {
      const { calls } = checkServer({
        'POST /admin/upcoming/check': { status: 500, body: { error: 'the server tripped' } },
      });
      renderApp('/server?topic=metadata');
      await userEvent.setup().click(await screen.findByRole('button', { name: 'Check now' }));
      expect(await screen.findByText('the server tripped')).toBeInTheDocument();
      await waitFor(ready);
      expect(run()).toHaveTextContent('5 books');
      expect(calls.some((c) => c.path === '/admin/upcoming/check')).toBe(true);
    });

    it('gives up after the watch window, with the last result and the button back', async () => {
      const { reads } = checkServer();
      renderApp('/server?topic=metadata');
      await screen.findByTestId('upcoming-run');
      vi.useFakeTimers({
        toFake: ['setInterval', 'clearInterval', 'setTimeout', 'clearTimeout', 'Date'],
      });
      fireEvent.click(button());
      await act(() => vi.advanceTimersByTimeAsync(1000));
      expect(run()).toHaveTextContent(/^Checking\.\.\.$/);
      await act(() => vi.advanceTimersByTimeAsync(REPORT_WATCH_MS - 5000));
      expect(run()).toHaveTextContent(/^Checking\.\.\.$/);
      held();
      await act(() => vi.advanceTimersByTimeAsync(5000));
      expect(run()).toHaveTextContent('5 books');
      ready();
      const gaveUp = reads();
      await act(() => vi.advanceTimersByTimeAsync(UPCOMING_CHECK_POLL_MS * 4));
      expect(reads()).toBe(gaveUp);
    });

    it('still says Checking on coming back to the topic, until the result lands', async () => {
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
      const { state, reads } = checkServer();
      const { router } = renderApp('/server?topic=metadata');
      await screen.findByTestId('upcoming-run');
      await press();
      const go = (search: { topic?: SettingsPage }) =>
        act(() =>
          router.navigate({ to: '/server/{-$section}', params: { section: undefined }, search }),
        );
      await go({});
      await screen.findByRole('textbox', { name: 'Server name' });
      const away = reads();
      await poll(2);
      expect(reads()).toBe(away);
      await go({ topic: 'metadata' });
      expect(await screen.findByTestId('upcoming-run')).toHaveTextContent(/^Checking\.\.\.$/);
      held();
      state.metadata.upcoming_status = ran(new Date().toISOString(), 8);
      await poll();
      await waitFor(() => expect(run()).toHaveTextContent('8 books'));
      ready();
    });

    it('stops waiting when the job is switched off, which ends its run unrecorded', async () => {
      checkServer();
      renderApp('/server?topic=metadata');
      await screen.findByTestId('upcoming-run');
      await press();
      held();
      const toggle = screen.getByRole('switch', { name: 'Check for upcoming releases' });
      await userEvent.setup().click(toggle);
      await waitFor(() => expect(screen.queryByTestId('upcoming-run')).toBeNull());
      await screen.findByText('Upcoming releases check is off');
      await userEvent.setup().click(toggle);
      expect(await screen.findByTestId('upcoming-run')).toHaveTextContent('5 books');
      ready();
    });
  });

  it('explains a refused upcoming check when another admin has switched it off', async () => {
    const state = settingsWith();
    state.metadata.upcoming = true;
    mockFetch(
      routes({
        'GET /admin/settings': { body: state },
        'POST /admin/upcoming/check': () => {
          state.metadata.upcoming = false;
          return { status: 404, body: { code: 'upcoming_off', error: 'refused' } };
        },
      }),
    );
    renderApp('/server?topic=metadata');
    await userEvent.setup().click(await screen.findByRole('button', { name: 'Check now' }));
    expect(await screen.findByText('Upcoming releases check is off')).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Check now' })).toBeNull());
  });

  it('says when the upcoming releases check has not run or failed', async () => {
    const base = settingsWith();
    const failed = settingsWith({
      metadata: {
        ...base.metadata,
        upcoming: true,
        upcoming_status: {
          last_run_at: new Date(Date.now() - 60_000).toISOString(),
          last_success_at: new Date(Date.now() - 86_400_000).toISOString(),
          last_error: 'metadata service unreachable',
          series: 3,
          items: 1,
        },
      },
    });
    mockFetch(routes({ 'GET /admin/settings': { body: failed } }));
    renderApp('/server?topic=metadata');
    expect(await screen.findByTestId('upcoming-run')).toHaveTextContent(
      /^Last check failed .+: metadata service unreachable$/,
    );
    // An older server sends no window: no line for it.
    expect(screen.queryByTestId('upcoming-window')).toBeNull();
  });

  it('says a check that has not run yet runs once switched on, or after the start', async () => {
    const base = settingsWith();
    mockFetch(
      routes({
        'GET /admin/settings': {
          body: settingsWith({
            metadata: {
              ...base.metadata,
              upcoming: true,
              upcoming_status: { series: 0, items: 0 },
            },
          }),
        },
      }),
    );
    renderApp('/server?topic=metadata');
    expect(await screen.findByTestId('upcoming-run')).toHaveTextContent(
      'Not run yet: the first check runs as soon as this is switched on, or about an hour after the server starts.',
    );
  });

  it('holds the upcoming releases check off while the lookup is off', async () => {
    const base = settingsWith();
    mockFetch(
      routes({
        'GET /admin/settings': {
          body: settingsWith({ metadata: { ...base.metadata, enabled: false, upcoming: true } }),
        },
      }),
    );
    renderApp('/server?topic=metadata');
    const toggle = await screen.findByRole('switch', { name: 'Check for upcoming releases' });
    expect(toggle).not.toBeChecked();
    expect(toggle).toHaveAttribute('aria-disabled', 'true');
    expect(screen.queryByRole('button', { name: 'Check now' })).not.toBeInTheDocument();
  });

  it('switches the unknown-ASIN report off by default, and says how its last run went', async () => {
    const base = settingsWith();
    const off = settingsWith({
      metadata: {
        ...base.metadata,
        report_unknown: false,
        report_status: { state: 'never', last_sent: 0 },
      },
    });
    const calls = mockFetch(
      routes({ 'GET /admin/settings': { body: off }, 'PATCH /admin/settings': patchEcho(off) }),
    );
    renderApp('/server?topic=metadata');
    const toggle = await screen.findByRole('switch', {
      name: 'Help complete the community database',
    });
    expect(toggle).not.toBeChecked();
    expect(screen.queryByTestId('report-run')).not.toBeInTheDocument();
    expect(screen.getByText(/stores only each ASIN, a count and the dates\.$/)).toBeInTheDocument();
    await userEvent.setup().click(toggle);
    expect(await screen.findByText('Reporting unknown ASINs is on')).toBeInTheDocument();
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
      metadata: { report_unknown: true },
    });
    expect(toggle).toBeChecked();
    expect(screen.getByTestId('report-run')).toHaveTextContent(
      'Not sent yet: the first report goes out as soon as this is switched on, or about an hour after the server starts.',
    );
  });

  it.each([
    [{ state: 'ok', last_sent: 12 }, 'Last report 2 hr. ago: 12 unknown ASINs sent'],
    [{ state: 'ok', last_sent: 1 }, 'Last report 2 hr. ago: 1 unknown ASIN sent'],
    [{ state: 'ok', last_sent: 0 }, 'Last checked 2 hr. ago: nothing new to send'],
    [
      { state: 'not_offered', last_sent: 0 },
      'Last tried 2 hr. ago: the metadata service doesn’t take reports (it needs an https address and a service that accepts them). It is tried again about a week after that attempt. Switching this off and on does not reset the wait.',
    ],
    [{ state: 'failed', last_sent: 0 }, "Last report failed 2 hr. ago; it's tried again tomorrow."],
    [
      { state: 'failed', last_sent: 4 },
      'Last report 2 hr. ago stopped part way: 4 unknown ASINs were sent, and the rest are tried again tomorrow.',
    ],
  ] as const)('says the report last ran %o', async (status, text) => {
    const base = settingsWith();
    mockFetch(
      routes({
        'GET /admin/settings': {
          body: settingsWith({
            metadata: {
              ...base.metadata,
              report_unknown: true,
              report_status: {
                ...status,
                last_run_at: new Date(Date.now() - 2 * 3_600_000).toISOString(),
              },
            },
          }),
        },
      }),
    );
    renderApp('/server?topic=metadata');
    expect(await screen.findByTestId('report-run')).toHaveTextContent(text);
  });

  it('holds the unknown-ASIN report off while the lookup is off, and hides it from an older server', async () => {
    const base = settingsWith();
    mockFetch(
      routes({
        'GET /admin/settings': {
          body: settingsWith({
            metadata: { ...base.metadata, enabled: false, report_unknown: true },
          }),
        },
      }),
    );
    renderApp('/server?topic=metadata');
    const toggle = await screen.findByRole('switch', {
      name: 'Help complete the community database',
    });
    expect(toggle).not.toBeChecked();
    expect(toggle).toHaveAttribute('aria-disabled', 'true');
    expect(toggle).toHaveAccessibleDescription(/Needs community metadata on/);
    expect(screen.queryByTestId('report-run')).not.toBeInTheDocument();
  });

  it('sets the preferred Audible marketplace', async () => {
    const base = settingsWith();
    const calls = mockFetch(routes({ 'PATCH /admin/settings': patchEcho(base) }));
    const user = userEvent.setup();
    renderApp('/server?topic=metadata');
    const select = await screen.findByRole('combobox', { name: /Audible marketplace/ });
    expect(select).toHaveValue('');
    await user.selectOptions(select, 'United Kingdom (audible.co.uk)');
    await user.click(
      within(select.closest('section') as HTMLElement).getByRole('button', {
        name: 'Save changes',
      }),
    );
    await waitFor(() =>
      expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({ metadata: { region: 'uk' } }),
    );
  });

  it('switches to a local copy, applied at the next restart', async () => {
    const base = settingsWith();
    const calls = mockFetch(
      routes({
        'PATCH /admin/settings': patchEcho(base, { restart_pending: ['metadata.mode'] }),
      }),
    );
    renderApp('/server?topic=metadata');
    const user = userEvent.setup();
    const remote = await screen.findByRole('radio', {
      name: /Ask the metadata service for each book/,
    });
    expect(remote).toBeChecked();
    const mirror = screen.getByRole('radio', { name: /Keep a local copy/ });
    // The cost and the privacy gain are on the choice itself.
    expect(mirror).toHaveAccessibleName(/About 1\.8 GB on disk/);
    expect(mirror).toHaveAccessibleName(/No book is looked up over the internet/);
    await user.click(mirror);
    const card = mirror.closest('section') as HTMLElement;
    expect(within(card).getByText('Restart to apply')).toBeInTheDocument();
    await user.click(within(card).getByRole('button', { name: 'Save changes' }));
    expect(
      await screen.findByText('Restart AudioSilo to finish applying your changes'),
    ).toBeInTheDocument();
    expect(screen.getByText(/next start: Metadata source\. Until then/)).toBeInTheDocument();
    expect(within(card).getByText('Waiting for a restart')).toBeInTheDocument();
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
      metadata: { mode: 'mirror' },
    });
  });

  it("shows the local copy's state as the status in mirror mode", async () => {
    mockFetch(
      routes({
        'GET /admin/settings': {
          body: settingsWith({ metadata: { ...settingsWith().metadata, mode: 'mirror' } }),
        },
        'GET /admin/system': {
          body: mirrorSystem(mirrorStatus({ state: 'downloading', fallback: true })),
        },
        'GET /admin/meta/mirror': {
          body: mirrorStatus({ state: 'downloading', fallback: true }),
        },
      }),
    );
    renderApp('/server?topic=metadata');
    expect(await screen.findByText('Local copy downloading')).toBeInTheDocument();
    expect(screen.queryByText(/Responding/)).not.toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Details in Health > System' })).toHaveAttribute(
      'href',
      '/admin/health/system',
    );
  });

  it('follows the local copy while it opens, as Health > System does', async () => {
    let systemGets = 0;
    const calls = mockFetch(
      routes({
        'GET /admin/settings': {
          body: settingsWith({ metadata: { ...settingsWith().metadata, mode: 'mirror' } }),
        },
        'GET /admin/system': () => ({
          body: mirrorSystem(
            ++systemGets === 1
              ? mirrorStatus({ state: 'opening', fallback: true, tag: undefined })
              : mirrorStatus(),
          ),
        }),
        'GET /admin/meta/mirror': { body: mirrorStatus() },
      }),
    );
    renderApp('/server?topic=metadata');
    expect(await screen.findByText('Opening the local copy')).toBeInTheDocument();
    expect(await screen.findByText('Local copy ready')).toBeInTheDocument();
    expect(calls.some((c) => c.path === '/admin/meta/mirror')).toBe(true);
  });

  it("can't turn metadata on without a configured service, and says how to fix it", async () => {
    mockFetch(
      routes({
        'GET /admin/settings': {
          body: settingsWith({
            metadata: {
              enabled: false,
              base_url: '',
              region: '',
              mode: 'remote',
              available: false,
            },
          }),
        },
      }),
    );
    renderApp('/server?topic=metadata');
    const toggle = await screen.findByRole('switch', { name: 'Look up community metadata' });
    expect(toggle).toHaveAttribute('aria-disabled', 'true');
    expect(screen.getByText('No metadata service is configured')).toBeInTheDocument();
  });

  it('clears the community matches of one library once the word is typed', async () => {
    const calls = mockFetch(
      routes({
        'DELETE /admin/community-matches': { body: { books: 12, covers: 3, runs: 1 } },
      }),
    );
    const user = userEvent.setup();
    renderApp('/server?topic=metadata');
    const zone = await screen.findByRole('region', { name: 'Danger zone' });
    await user.selectOptions(
      await within(zone).findByRole('combobox', { name: 'Library to clear' }),
      'Kids',
    );
    await user.click(within(zone).getByRole('button', { name: 'Clear matches' }));
    const dialog = await screen.findByRole('dialog', {
      name: 'Clear the community matches in Kids?',
    });
    const confirm = within(dialog).getByRole('button', { name: 'Clear matches' });
    expect(confirm).toBeDisabled();
    await user.type(within(dialog).getByRole('textbox'), 'clear');
    await user.click(confirm);
    expect(await screen.findByText('12 books are back to their own metadata.')).toBeInTheDocument();
    const sent = calls.find((c) => c.method === 'DELETE');
    expect(sent?.query.get('library_id')).toBe('2');
  });

  it('says to wait while a match run is working', async () => {
    mockFetch(
      routes({
        'DELETE /admin/community-matches': {
          status: 409,
          body: { error: 'a match run is already working', code: 'match_run_busy' },
        },
      }),
    );
    const user = userEvent.setup();
    renderApp('/server?topic=metadata');
    const zone = await screen.findByRole('region', { name: 'Danger zone' });
    await user.click(within(zone).getByRole('button', { name: 'Clear matches' }));
    const dialog = await screen.findByRole('dialog', {
      name: 'Clear the community matches in every library?',
    });
    await user.type(within(dialog).getByRole('textbox'), 'clear');
    await user.click(within(dialog).getByRole('button', { name: 'Clear matches' }));
    expect(
      await within(dialog).findByText(
        'A match run is working. Wait for it to finish, or stop it, then try again.',
      ),
    ).toBeInTheDocument();
  });

  it('restores the switch when the change fails', async () => {
    mockFetch(
      routes({
        'PATCH /admin/settings': { status: 500, body: { error: 'could not save settings' } },
      }),
    );
    renderApp('/server?topic=metadata');
    const toggle = await screen.findByRole('switch', { name: 'Look up community metadata' });
    await userEvent.setup().click(toggle);
    expect(await screen.findByText('could not save settings')).toBeInTheDocument();
    expect(toggle).toBeChecked();
  });

  it('shows the tools the server found for transcoding', async () => {
    mockFetch(
      routes({
        'GET /admin/system': {
          body: systemStatus({
            tools: [
              { name: 'ffmpeg', path: '', version: '', source: '' },
              {
                name: 'ffprobe',
                path: '/data/tools/ffprobe',
                version: '7.0',
                source: 'downloaded',
              },
            ],
          }),
        },
      }),
    );
    renderApp('/server?topic=transcoding');
    expect(await screen.findByText('7.0 · downloaded')).toBeInTheDocument();
    expect(screen.getByText(/Not found, so books in formats/)).toBeInTheDocument();
  });

  it('sends a number field that is not a number as typed, for the server to refuse', async () => {
    const calls = mockFetch(
      routes({
        'PATCH /admin/settings': {
          status: 400,
          body: { error: 'wrong type of value', code: 'invalid_setting', field: 'demo.max_users' },
        },
      }),
    );
    renderApp('/server?topic=demo');
    const user = userEvent.setup();
    await user.type(
      await screen.findByRole('textbox', { name: 'Most guests at once' }),
      '50 users',
    );
    await user.click(screen.getByRole('button', { name: 'Save changes' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('wrong type of value');
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
      demo: { max_users: '50 users' },
    });
  });

  it('never saves an edit to a field hidden since', async () => {
    const base = settingsWith();
    const calls = mockFetch(routes({ 'PATCH /admin/settings': patchEcho(base) }));
    renderApp('/server?topic=network');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('radio', { name: /Let's Encrypt/ }));
    await user.type(
      screen.getByRole('textbox', { name: 'Certificate names' }),
      'books.example.com',
    );
    await user.click(screen.getByRole('radio', { name: /^Off/ }));
    const card = screen.getByRole('radio', { name: /^Off/ }).closest('section') as HTMLElement;
    await user.click(within(card).getByRole('button', { name: 'Save changes' }));
    await user.click(
      within(await screen.findByRole('dialog')).getByRole('button', { name: 'Save changes' }),
    );
    await waitFor(() =>
      expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
        network: { tls_mode: 'off' },
      }),
    );
  });

  it('offers the libraries for the demo and the default guest cap', async () => {
    mockFetch(routes());
    renderApp('/server?topic=demo');
    const select = await screen.findByRole('combobox', { name: 'Guests can listen to' });
    expect(within(select).getByRole('option', { name: 'Fiction' })).toBeInTheDocument();
    expect(screen.getByRole('textbox', { name: 'Most guests at once' })).toHaveAttribute(
      'placeholder',
      '200 (default)',
    );
  });

  it('saves the household member settings, only what changed', async () => {
    const base = settingsWith();
    const calls = mockFetch(routes({ 'PATCH /admin/settings': patchEcho(base) }));
    renderApp('/server?topic=household');
    const user = userEvent.setup();
    const toggle = await screen.findByRole('switch', { name: 'People can add household members' });
    expect(toggle).toBeChecked();
    const max = screen.getByRole('textbox', { name: 'Members per person' });
    expect(max).toHaveValue('6');
    await user.click(toggle);
    await user.clear(max);
    await user.type(max, '3');
    await user.click(screen.getByRole('button', { name: 'Save changes' }));
    await waitFor(() =>
      expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
        household: { members_enabled: false, max_members: 3 },
      }),
    );
    expect(await screen.findByText('Household members saved')).toBeInTheDocument();
  });

  it('refuses a member cap outside 1 to 50 before saving', async () => {
    const calls = mockFetch(routes());
    renderApp('/server?topic=household');
    const user = userEvent.setup();
    const max = await screen.findByRole('textbox', { name: 'Members per person' });
    const save = screen.getByRole('button', { name: 'Save changes' });
    for (const bad of ['0', '51', '2.5', 'six']) {
      await user.clear(max);
      await user.type(max, bad);
      expect(await screen.findByRole('alert')).toHaveTextContent(
        'Enter a whole number from 1 to 50.',
      );
      expect(max).toHaveAttribute('aria-invalid', 'true');
      expect(save).toBeDisabled();
    }
    await user.type(max, '{Enter}');
    expect(calls.some((c) => c.method === 'PATCH')).toBe(false);
    await user.clear(max);
    await user.type(max, '50');
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    expect(save).toBeEnabled();
  });

  it('locks the household settings the environment sets', async () => {
    mockFetch(
      routes({
        'GET /admin/settings': {
          body: settingsWith({
            household: {
              members_enabled: false,
              max_members: 4,
              max_members_default: 6,
              max_members_min: 1,
              max_members_max: 50,
            },
            locked: {
              'household.members_enabled': 'AUDIOSILO_HOUSEHOLD_MEMBERS_ENABLED',
              'household.max_members': 'AUDIOSILO_HOUSEHOLD_MAX_MEMBERS',
            },
          }),
        },
      }),
    );
    renderApp('/server?topic=household');
    const toggle = await screen.findByRole('switch', { name: 'People can add household members' });
    expect(toggle).not.toBeChecked();
    expect(toggle).toHaveAttribute('aria-disabled', 'true');
    expect(screen.getByRole('textbox', { name: 'Members per person' })).toBeDisabled();
    expect(screen.getByText('Set by AUDIOSILO_HOUSEHOLD_MAX_MEMBERS')).toBeInTheDocument();
    // Every field is set elsewhere: nothing to save here.
    expect(screen.queryByRole('button', { name: 'Save changes' })).not.toBeInTheDocument();
  });
});
