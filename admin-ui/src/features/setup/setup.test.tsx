import { act, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { getToken, setToken } from '@/api/token';
import {
  SETUP_STEPS,
  type AdminLibrary,
  type AdminSettings,
  type LibraryPreview,
  type SetupEnvelope,
  type SetupPatch,
  type SetupState,
} from '@/api/types';
import { mockFetch, type MockReply, type MockRoute } from '@/test/fetch-mock';
import {
  admin,
  idle,
  importRow,
  libraries,
  settingsWith,
  settingsWithMetadata,
  setupEnvelope,
  systemStatus,
  unmatchedSummary,
} from '@/test/fixtures';
import { renderApp } from '@/test/render-app';
import { signedInRoutes } from '@/test/routes';

// The first-run flow (FIRST-RUN-PLAN.md Phase F1) against a mocked server:
// the redirect, the folder check, the naming pick, the library created after
// the metadata step, a locked setting, and Finish.

beforeEach(() => setToken('stored'));
afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

const names = (o: Partial<LibraryPreview['samples'][number]['tags']> = {}) => ({
  title: '',
  author: '',
  narrator: '',
  series: '',
  position: '',
  ...o,
});

const preview: LibraryPreview = {
  root: '/audiobooks',
  counts: { audio_files: 812, folder_books: 64, file_books: 3, capped: false },
  same_root: null,
  samples: [
    {
      rel_path: 'Pratchett/Discworld/04 - Mort',
      tags: names({ title: 'Mort' }),
      path: names({ title: 'Mort', author: 'Pratchett', series: 'Discworld', position: '4' }),
      abs: false,
    },
  ],
  blanks: { tags: 4, path: 1 },
  suggested: 'path',
};

/** The setup routes: the state kept in memory, PUT merging into it. */
function flowRoutes(
  start: Partial<SetupState> = {},
  over: Record<string, MockRoute> = {},
  env: Partial<SetupEnvelope> = {},
) {
  // The account step (first) is behind the admin unless a test marks it. The
  // steps object stays the test's own, so a test can change it meanwhile.
  const steps = start.steps ?? {};
  if (!('account' in steps)) steps.account = 'done';
  const state: SetupState = { finished: false, dismissed: false, ...start, steps };
  return signedInRoutes({
    'GET /admin/setup': () => ({ body: setupEnvelope(state, env) }),
    'PUT /admin/setup': (req) => {
      const p = req.body as SetupPatch;
      const finishing = p.finished === true && !state.finished;
      Object.assign(state, { ...p, steps: { ...state.steps, ...p.steps } });
      // As catalog.UpdateSetupState: finishing marks every unmarked step
      // skipped (no books library here, so the folder step too).
      if (finishing) for (const id of SETUP_STEPS) state.steps[id] ??= 'skipped';
      return { body: state };
    },
    'POST /admin/setup/preview': { body: preview },
    'GET /admin/libraries': { body: { libraries: [] } },
    'GET /admin/system': { body: systemStatus() },
    ...over,
  });
}

/** A pairing the phone step can show (a link a phone reaches). */
const pairOk = {
  body: {
    pairing_token: 'p1',
    server_id: 's1',
    web_url: 'https://books.example.com/web/connect?token=p1&sid=s1',
  },
};

const sent = (calls: ReturnType<typeof mockFetch>, method: string, path: string) =>
  calls.filter((c) => c.method === method && c.path === path).map((c) => c.body);
const puts = (calls: ReturnType<typeof mockFetch>) => sent(calls, 'PUT', '/admin/setup');

describe('the first-run redirect', () => {
  it('sends an unfinished server to the flow, outside the shell, once a session', async () => {
    mockFetch(flowRoutes());
    const { router } = renderApp('/');
    await waitFor(() => expect(router.state.location.pathname).toBe('/setup'));
    expect(await screen.findByRole('heading', { name: 'Where are your books?' })).toBeVisible();
    // No top bar: the flow is a page of its own.
    expect(screen.queryAllByRole('navigation', { name: 'Primary' })).toEqual([]);

    await userEvent.setup().click(screen.getByRole('link', { name: 'Finish later' }));
    await waitFor(() => expect(router.state.location.pathname).toBe('/'));
    await screen.findAllByRole('navigation', { name: 'Primary' });
    expect(router.state.location.pathname).toBe('/');
  });

  it('opens a deep link in a fresh session, and the Overview after it (server#365)', async () => {
    // A link the flow opens in a new tab (the Overview card's): a fresh session, signed in.
    const calls = mockFetch(flowRoutes({}, { 'GET /admin/users': { body: { users: [] } } }));
    const { router } = renderApp('/server?topic=import');
    expect(
      await screen.findByText('Bring listening history over from Audiobookshelf'),
    ).toBeVisible();
    await waitFor(() => expect(calls.some((c) => c.path === '/admin/setup')).toBe(true));
    // The state has loaded and the page stayed.
    await screen.findByText('Bring listening history over from Audiobookshelf');
    expect(router.state.location.pathname).toBe('/server');
    expect(router.state.location.search).toEqual({ topic: 'import' });

    // Moving on to the Overview from there doesn't pull the admin into the flow.
    await act(() => router.navigate({ to: '/' }));
    await screen.findAllByRole('navigation', { name: 'Primary' });
    await screen.findByRole('region', { name: 'Server' });
    expect(router.state.location.pathname).toBe('/');
  });

  it('decides on the page it opened on, not the one showing when the state arrives (server#383)', async () => {
    // The state is slow; the admin opened a deep link and went on to the
    // Overview before it came.
    let release = () => {};
    const held = new Promise<void>((r) => (release = r));
    const base = flowRoutes({}, { 'GET /admin/users': { body: { users: [] } } });
    const read = base['GET /admin/setup'];
    mockFetch({
      ...base,
      'GET /admin/setup': async (req) => {
        await held;
        return typeof read === 'function' ? read(req) : (read as MockReply);
      },
    });
    const { router } = renderApp('/server?topic=import');
    await screen.findByText('Bring listening history over from Audiobookshelf');
    await act(() => router.navigate({ to: '/' }));
    await screen.findByRole('region', { name: 'Server' });
    release();
    // Decided (the session is marked either way), and it stayed.
    await waitFor(() => expect(sessionStorage.getItem('audiosilo.setup.redirected')).toBe('1'));
    expect(router.state.location.pathname).toBe('/');
  });

  it('leaves a finished server alone', async () => {
    mockFetch(signedInRoutes());
    const { router } = renderApp('/');
    await screen.findByRole('region', { name: 'Server' });
    expect(router.state.location.pathname).toBe('/');
  });
});

describe('the folder step', () => {
  it('checks the folder and says what it found', async () => {
    const calls = mockFetch(flowRoutes({}, {}, { mount_hints: ['/audiobooks', '/data'] }));
    renderApp('/setup');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: '/audiobooks' }));
    expect(await screen.findByText('Found 812 audio files')).toBeVisible();
    expect(screen.getByText(/Book folders: 64/)).toBeVisible();
    expect(screen.getByLabelText('Library name')).toHaveValue('Audiobooks');
    const post = calls.find((c) => c.path === '/admin/setup/preview');
    expect(post?.body).toEqual({ root: '/audiobooks' });
  });

  it('keeps a name typed for one folder to that folder', async () => {
    mockFetch(flowRoutes());
    renderApp('/setup');
    const user = userEvent.setup();
    const folder = await screen.findByLabelText('Books folder');
    await user.type(folder, '/audiobooks');
    await user.click(screen.getByRole('button', { name: 'Check folder' }));
    const name = await screen.findByLabelText('Library name');
    await user.clear(name);
    await user.type(name, 'Bedtime stories');
    // Another folder hides the name; back at the first, it is there again.
    await user.clear(folder);
    await user.type(folder, '/srv/kids');
    expect(screen.queryByLabelText('Library name')).not.toBeInTheDocument();
    await user.clear(folder);
    await user.type(folder, '/audiobooks');
    expect(screen.getByLabelText('Library name')).toHaveValue('Bedtime stories');
    // Continue on another folder, never checked: it gets its own name, not that one.
    await user.clear(folder);
    await user.type(folder, '/srv/kids');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByRole('heading', { name: 'How are your books named?' })).toBeVisible();
    expect(JSON.parse(localStorage.getItem('audiosilo.setup.draft') ?? '{}')).toEqual({
      root: '/srv/kids',
      name: 'Kids',
    });
  });

  it('words an unreadable folder with the Docker hint', async () => {
    mockFetch(
      flowRoutes(
        {},
        {
          'POST /admin/setup/preview': {
            status: 404,
            body: {
              error: 'folder not found or not readable',
              code: 'folder_unreadable',
              folder_access: { server_user: '1000:1000', owner: '1026:100' },
            },
          },
        },
      ),
    );
    renderApp('/setup');
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText('Books folder'), '/Users/me/Audiobooks');
    await user.click(screen.getByRole('button', { name: 'Check folder' }));
    expect(
      await screen.findByText(
        /\/Users\/me\/Audiobooks isn't there, isn't a folder, or the server can't read it\. In Docker/,
      ),
    ).toBeVisible();
    expect(
      screen.getByText(/The server runs as 1000:1000. The folder belongs to 1026:100/),
    ).toBeVisible();
    // Nothing to name until a folder is found (ADMIN-06).
    expect(screen.queryByLabelText('Library name')).not.toBeInTheDocument();
  });

  it("Browse picks a folder from the server's and checks it (server#184)", async () => {
    const calls = mockFetch(
      flowRoutes(
        {},
        {
          'GET /admin/fs/dirs': (req) =>
            req.query.get('path') === '/mnt'
              ? {
                  body: {
                    path: '/mnt',
                    parent: '/',
                    dirs: [{ name: 'books', path: '/mnt/books' }],
                  },
                }
              : { body: { path: '/', dirs: [{ name: 'mnt', path: '/mnt' }] } },
        },
      ),
    );
    renderApp('/setup');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Browse' }));
    await user.click(await screen.findByRole('button', { name: 'mnt' }));
    await user.click(await screen.findByRole('button', { name: 'Choose books' }));
    expect(screen.getByLabelText('Books folder')).toHaveValue('/mnt/books');
    expect(await screen.findByText('Found 812 audio files')).toBeVisible();
    // The picker closes once a folder is chosen.
    expect(screen.queryByRole('button', { name: 'Choose books' })).toBeNull();
    const post = calls.find((c) => c.path === '/admin/setup/preview');
    expect(post?.body).toEqual({ root: '/mnt/books' });
  });

  it('refuses a relative path before asking the server', async () => {
    const calls = mockFetch(flowRoutes());
    renderApp('/setup');
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText('Books folder'), 'audiobooks');
    await user.click(screen.getByRole('button', { name: 'Check folder' }));
    expect(await screen.findByText(/Type the whole path/)).toBeVisible();
    expect(calls.some((c) => c.path === '/admin/setup/preview')).toBe(false);
  });

  it('lists config libraries as already added', async () => {
    mockFetch(
      flowRoutes(
        {},
        { 'GET /admin/libraries': { body: { libraries: libraries([{ from_config: true }]) } } },
      ),
    );
    renderApp('/setup');
    const added = await screen.findByRole('region', { name: 'Already added' });
    const rows = within(added).getAllByRole('listitem');
    expect(within(rows[0]).getByText('From your config')).toBeVisible();
    expect(within(rows[1]).queryByText('From your config')).not.toBeInTheDocument();
  });
});

describe('folder, naming and metadata', () => {
  it('creates the library with the chosen source only after the metadata step', async () => {
    let created: AdminLibrary[] = [];
    const calls = mockFetch(
      flowRoutes(
        {},
        {
          'GET /admin/libraries': () => ({ body: { libraries: created } }),
          'POST /admin/libraries': (req) => {
            const body = req.body as { name: string; root: string };
            created = libraries([{ ...body, id: 7 }]).slice(0, 1);
            return { status: 201, body: created[0] };
          },
        },
      ),
    );
    renderApp('/setup');
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText('Books folder'), '/audiobooks');
    await user.click(screen.getByRole('button', { name: 'Continue' }));

    // Naming: the samples side by side, the side with fewer blanks preselected.
    expect(await screen.findByRole('heading', { name: 'How are your books named?' })).toBeVisible();
    const samples = screen.getByRole('list', { name: 'Sample books' });
    expect(within(samples).getByText('Pratchett/Discworld/04 - Mort')).toBeVisible();
    // The blanks in words, and nothing about disagreeing while none do (ADMIN-06).
    expect(
      screen.getByText(
        'Gaps in these samples: 4 in the tags, 1 in the folder names. Either way, the narrator comes from the tags.',
      ),
    ).toBeVisible();
    expect(screen.queryByText(/disagree on/)).toBeNull();
    expect(screen.getByRole('radio', { name: /Folder names first/ })).toBeChecked();
    expect(calls.some((c) => c.path === '/admin/libraries' && c.method === 'POST')).toBe(false);
    await user.click(screen.getByRole('button', { name: 'Continue' }));

    // Metadata: nothing changed, so no settings PATCH; the library is created now.
    expect(await screen.findByRole('heading', { name: 'Community metadata' })).toBeVisible();
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    expect(
      await screen.findByRole('heading', { name: 'How will people reach the server?' }),
    ).toBeVisible();
    const post = calls.find((c) => c.path === '/admin/libraries' && c.method === 'POST');
    expect(post?.body).toEqual({
      kind: 'books',
      name: 'Audiobooks',
      root: '/audiobooks',
      metadata_source: 'path',
    });
    expect(calls.some((c) => c.method === 'PATCH' && c.path === '/admin/settings')).toBe(false);
    expect(puts(calls)).toEqual([
      { steps: { folder: 'done' } },
      { steps: { naming: 'done' } },
      { steps: { metadata: 'done' } },
    ]);
    // The scan shows from here on.
    expect(await screen.findByRole('region', { name: 'Library scans' })).toBeVisible();
  });

  it('says how many details the two disagree on, when they do (ADMIN-06)', async () => {
    localStorage.setItem(
      'audiosilo.setup.draft',
      JSON.stringify({ root: '/audiobooks', name: 'Audiobooks' }),
    );
    const sample = preview.samples[0];
    mockFetch(
      flowRoutes(
        { steps: { folder: 'done' } },
        {
          'POST /admin/setup/preview': {
            body: { ...preview, samples: [{ ...sample, tags: names({ title: 'Mortality' }) }] },
          },
        },
      ),
    );
    renderApp('/setup?step=naming');
    expect(await screen.findByText(/The two disagree on 1 detail, marked below\./)).toBeVisible();
  });

  it('keeps the pick made for each library the naming step offers', async () => {
    localStorage.setItem(
      'audiosilo.setup.draft',
      JSON.stringify({ root: '/audiobooks', name: 'Audiobooks' }),
    );
    const calls = mockFetch(
      flowRoutes(
        { steps: { folder: 'done' } },
        {
          'GET /admin/libraries': { body: { libraries: libraries([{ from_config: true }]) } },
          'PATCH /admin/libraries/1': (req) => ({
            body: { ...libraries()[0], ...(req.body as object) },
          }),
        },
      ),
    );
    renderApp('/setup?step=naming');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('radio', { name: /The files' tags first/ }));
    // Beside a draft, only config's libraries: Kids was made in the console.
    expect(screen.queryByRole('option', { name: /Kids/ })).toBeNull();
    await user.selectOptions(screen.getByLabelText('Library'), 'Fiction (from your config)');
    // An existing library opens on its own source, the preview's side a hint.
    expect(await screen.findByRole('radio', { name: /The files' tags first/ })).toBeChecked();
    expect(await screen.findByText(/Folder names look more complete/)).toBeVisible();
    await user.click(screen.getByRole('radio', { name: /Folder names first/ }));
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'Community metadata' });
    const patch = calls.find((c) => c.method === 'PATCH' && c.path === '/admin/libraries/1');
    expect(patch?.body).toEqual({ metadata_source: 'path' });
    expect(JSON.parse(localStorage.getItem('audiosilo.setup.draft') ?? '{}')).toEqual({
      root: '/audiobooks',
      name: 'Audiobooks',
      source: 'tags',
    });
  });

  it('with no draft, names a books library that exists already and switches its source', async () => {
    // A library the older setup page's fields made: not from config, no draft here.
    const calls = mockFetch(
      flowRoutes(
        { steps: { folder: 'done' } },
        {
          'GET /admin/libraries': { body: { libraries: libraries().slice(0, 1) } },
          'PATCH /admin/libraries/1': (req) => ({
            body: { ...libraries()[0], ...(req.body as object) },
          }),
        },
      ),
    );
    renderApp('/setup');
    expect(await screen.findByRole('heading', { name: 'How are your books named?' })).toBeVisible();
    expect(await screen.findByRole('radio', { name: /The files' tags first/ })).toBeChecked();
    const user = userEvent.setup();
    await user.click(screen.getByRole('radio', { name: /Folder names first/ }));
    expect(screen.getByText(/re-reads the details of its 2,400 books/)).toBeVisible();
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'Community metadata' });
    const preview = calls.find((c) => c.path === '/admin/setup/preview');
    expect(preview?.body).toEqual({ root: libraries()[0].root });
    const patch = calls.find((c) => c.method === 'PATCH' && c.path === '/admin/libraries/1');
    expect(patch?.body).toEqual({ metadata_source: 'path' });
    expect(puts(calls)).toEqual([{ steps: { naming: 'done' } }]);
  });

  it("plain Continue keeps an existing library's source, whatever the preview suggests", async () => {
    const calls = mockFetch(
      flowRoutes(
        { steps: { folder: 'done' } },
        { 'GET /admin/libraries': { body: { libraries: libraries().slice(0, 1) } } },
      ),
    );
    renderApp('/setup?step=naming');
    expect(await screen.findByRole('radio', { name: /The files' tags first/ })).toBeChecked();
    expect(await screen.findByText(/Folder names look more complete/)).toBeVisible();
    // The Suggested badge is the new library's; an existing one gets the hint.
    expect(screen.queryByText('Suggested')).toBeNull();
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'Community metadata' });
    expect(calls.some((c) => c.method === 'PATCH' && c.path.startsWith('/admin/libraries'))).toBe(
      false,
    );
    expect(puts(calls)).toEqual([{ steps: { naming: 'done' } }]);
  });

  it('suggests no side when the preview read no samples', async () => {
    mockFetch(
      flowRoutes(
        { steps: { folder: 'done' } },
        {
          'GET /admin/libraries': { body: { libraries: libraries().slice(0, 1) } },
          'POST /admin/setup/preview': {
            body: { ...preview, samples: [], blanks: { tags: 0, path: 0 }, suggested: 'tags' },
          },
        },
      ),
    );
    renderApp('/setup?step=naming');
    expect(await screen.findByRole('radio', { name: /The files' tags first/ })).toBeChecked();
    expect(await screen.findByText('No books to show from this folder.')).toBeVisible();
    expect(screen.queryByText(/look more complete/)).toBeNull();
  });

  it('a skipped folder creates nothing', async () => {
    const calls = mockFetch(flowRoutes());
    renderApp('/setup');
    await userEvent.setup().click(await screen.findByRole('button', { name: 'Skip' }));
    expect(await screen.findByText('No folder to name yet')).toBeVisible();
    expect(puts(calls)).toEqual([{ steps: { folder: 'skipped' } }]);
  });

  it('asks for the books folder on Continue when the server has only a podcasts library', async () => {
    const calls = mockFetch(
      flowRoutes(
        {},
        {
          'GET /admin/libraries': {
            body: { libraries: libraries([{ name: 'Podcasts', kind: 'podcasts' }]).slice(0, 1) },
          },
        },
      ),
    );
    renderApp('/setup');
    await screen.findByRole('heading', { name: 'Where are your books?' });
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    expect(
      await screen.findByText(
        'Type the folder that holds your books, or skip this step to add a library later.',
      ),
    ).toBeVisible();
    expect(screen.queryByText('Choose the folder again')).toBeNull();
    expect(puts(calls)).toEqual([]);
  });

  it('Continue past naming with nothing left to name keeps it done', async () => {
    const calls = mockFetch(
      flowRoutes({ steps: { folder: 'skipped', naming: 'done', metadata: 'done' } }),
    );
    renderApp('/setup?step=naming');
    expect(await screen.findByText('No folder to name yet')).toBeVisible();
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    await waitFor(() => expect(puts(calls)).toEqual([{ steps: { naming: 'done' } }]));
  });
});

describe('a folder chosen in another browser (ADMIN-02)', () => {
  it('reopens the folder step as not done, even from a link to naming, and still creates the library', async () => {
    // Browser A chose the folder and left; this browser has no draft and the server no library.
    let created: AdminLibrary[] = [];
    const calls = mockFetch(
      flowRoutes(
        { steps: { folder: 'done' } },
        {
          'GET /admin/libraries': () => ({ body: { libraries: created } }),
          'POST /admin/libraries': (req) => {
            const body = req.body as { name: string; root: string };
            created = libraries([{ ...body, id: 7 }]).slice(0, 1);
            return { status: 201, body: created[0] };
          },
        },
      ),
    );
    renderApp('/setup?step=naming');
    expect(await screen.findByRole('heading', { name: 'Where are your books?' })).toBeVisible();
    expect(screen.getByText('Choose the folder again')).toBeVisible();
    const steps = screen.getByRole('navigation', { name: 'Setup steps' });
    expect(within(steps).getByRole('link', { name: /Books folder/ })).not.toHaveTextContent('done');

    const user = userEvent.setup();
    await user.type(screen.getByLabelText('Books folder'), '/audiobooks');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByRole('heading', { name: 'How are your books named?' })).toBeVisible();
    expect(screen.queryByText('Choose the folder again')).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'Community metadata' });
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'How will people reach the server?' });
    const post = calls.find((c) => c.path === '/admin/libraries' && c.method === 'POST');
    expect(post?.body).toMatchObject({ kind: 'books', root: '/audiobooks' });
  });
});

describe('the metadata step', () => {
  it.each([true, false])(
    'reads the saved match-on-add switch (%s) and saves the change on Continue',
    async (initial) => {
      const state = settingsWithMetadata({ auto_match: initial });
      const calls = mockFetch(
        flowRoutes(
          {},
          {
            'GET /admin/settings': { body: state },
            'PATCH /admin/settings': { body: settingsWithMetadata({ auto_match: !initial }) },
          },
        ),
      );
      renderApp('/setup?step=metadata');
      const toggle = await screen.findByRole('switch', {
        name: 'Match new books when they are added',
      });
      expect(toggle).toHaveAttribute('aria-checked', String(initial));
      const user = userEvent.setup();
      await user.click(toggle);
      expect(sent(calls, 'PATCH', '/admin/settings')).toEqual([]);
      await user.click(screen.getByRole('button', { name: 'Continue' }));
      await screen.findByRole('heading', { name: 'How will people reach the server?' });
      expect(sent(calls, 'PATCH', '/admin/settings')).toEqual([
        { metadata: { auto_match: !initial } },
      ]);
    },
  );

  it('honours the environment lock for matching on add', async () => {
    const state = settingsWithMetadata(
      { auto_match: true },
      { 'metadata.auto_match': 'AUDIOSILO_METADATA_AUTO_MATCH' },
    );
    const calls = mockFetch(flowRoutes({}, { 'GET /admin/settings': { body: state } }));
    renderApp('/setup?step=metadata');
    const toggle = await screen.findByRole('switch', {
      name: 'Match new books when they are added',
    });
    expect(toggle).toBeChecked();
    expect(toggle).toHaveAttribute('aria-disabled', 'true');
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'How will people reach the server?' });
    expect(sent(calls, 'PATCH', '/admin/settings')).toEqual([]);
  });

  it('leaves the switch as saved when the service is not configured', async () => {
    const off = settingsWith();
    off.metadata = { ...off.metadata, enabled: true, available: false };
    const calls = mockFetch(
      flowRoutes(
        {},
        {
          'GET /admin/settings': { body: off },
          'PATCH /admin/settings': (req) => ({ body: settingsWith(req.body as object) }),
        },
      ),
    );
    renderApp('/setup?step=metadata');
    expect(
      await screen.findByRole('switch', { name: 'Look up community metadata' }),
    ).not.toBeChecked();
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'How will people reach the server?' });
    expect(calls.some((c) => c.method === 'PATCH' && c.path === '/admin/settings')).toBe(false);
  });
});

describe('the reach step', () => {
  // The page's own address decides what the step offers: jsdom's URL, moved
  // to a home-network one for a test and back after.
  const jsdom = (globalThis as unknown as { jsdom: { reconfigure(o: { url: string }): void } })
    .jsdom;
  const testUrl = window.location.href;
  const browseAt = (url: string) => jsdom.reconfigure({ url });
  afterEach(() => browseAt(testUrl));

  it('shows a setting the environment sets as set by your config, and leaves it out', async () => {
    const calls = mockFetch(
      flowRoutes(
        {},
        {
          'GET /admin/settings': {
            body: settingsWith({ locked: { 'general.public_url': 'AUDIOSILO_PUBLIC_URL' } }),
          },
          'PATCH /admin/settings': (req) => ({ body: settingsWith(req.body as object) }),
        },
      ),
    );
    browseAt('http://192.168.1.20:8080/admin/setup');
    renderApp('/setup?step=reach');
    expect(await screen.findByLabelText('Public address')).toBeDisabled();
    // One indicator per locked row, naming the variable, as Settings does.
    expect(screen.getAllByText('Set by AUDIOSILO_PUBLIC_URL')).toHaveLength(1);
    expect(screen.queryByText('Set by your config')).not.toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: 'Use as the home address' }));
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'Coming from Audiobookshelf?' });
    const patch = calls.find((c) => c.method === 'PATCH' && c.path === '/admin/settings');
    expect(patch?.body).toEqual({ general: { lan_url: 'http://192.168.1.20:8080' } });
  });

  it('saves the server name with the addresses (server#184)', async () => {
    const calls = mockFetch(
      flowRoutes(
        {},
        { 'PATCH /admin/settings': (req) => ({ body: settingsWith(req.body as object) }) },
      ),
    );
    renderApp('/setup?step=reach');
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText('Server name'), '  Home library ');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'Coming from Audiobookshelf?' });
    const patch = calls.find((c) => c.method === 'PATCH' && c.path === '/admin/settings');
    expect(patch?.body).toEqual({ general: { name: 'Home library' } });
  });

  it('shows a server name the environment sets, and leaves it out', async () => {
    const calls = mockFetch(
      flowRoutes(
        {},
        {
          'GET /admin/settings': {
            body: settingsWith({
              general: { ...settingsWith().general, name: 'Attic' },
              locked: { 'general.name': 'AUDIOSILO_NAME' },
            }),
          },
        },
      ),
    );
    renderApp('/setup?step=reach');
    const name = await screen.findByLabelText('Server name');
    expect(name).toBeDisabled();
    expect(name).toHaveValue('Attic');
    expect(screen.getByText('Set by AUDIOSILO_NAME')).toBeVisible();
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'Coming from Audiobookshelf?' });
    expect(calls.some((c) => c.method === 'PATCH' && c.path === '/admin/settings')).toBe(false);
  });

  it('never offers a loopback address (localhost) as the home or public address', async () => {
    mockFetch(flowRoutes());
    browseAt('http://localhost:8080/admin/setup');
    renderApp('/setup?step=reach');
    expect(await screen.findByText('http://localhost:8080')).toBeVisible();
    expect(screen.queryByRole('button', { name: 'Use as the home address' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Use as the public address' })).toBeNull();
  });

  it('offers a public address only as the public one', async () => {
    mockFetch(flowRoutes());
    browseAt('https://books.example.com/admin/setup');
    renderApp('/setup?step=reach');
    expect(await screen.findByRole('button', { name: 'Use as the public address' })).toBeVisible();
    expect(screen.queryByRole('button', { name: 'Use as the home address' })).toBeNull();
  });

  it.each([
    [true, /trusted reverse proxy doing HTTPS in front/, /put a reverse proxy with HTTPS in front/],
    [
      false,
      /put a reverse proxy with HTTPS in front/,
      /trusted reverse proxy doing HTTPS in front/,
    ],
  ])(
    'with HTTPS off, says a trusted HTTPS proxy is in front only when there is one (trusted %s)',
    async (trusted, shown, hidden) => {
      mockFetch(
        flowRoutes(
          {},
          {
            'GET /admin/settings': {
              body: settingsWith({ network: { ...settingsWith().network, tls_mode: 'off' } }),
            },
          },
          {
            request: {
              host: 'books.example.com',
              // The server reports https only for a trusted proxy that says so.
              scheme: trusted ? 'https' : 'http',
              proxied: true,
              peer: '172.18.0.2',
              peer_trusted: trusted,
            },
          },
        ),
      );
      browseAt('https://books.example.com/admin/setup');
      renderApp('/setup?step=reach');
      expect(await screen.findByText(shown)).toBeVisible();
      expect(screen.queryByText(hidden)).toBeNull();
    },
  );

  it('offers an untrusted reverse proxy for trusted proxies', async () => {
    const calls = mockFetch(
      flowRoutes(
        {},
        { 'PATCH /admin/settings': { body: settingsWith() } },
        {
          request: {
            host: 'books.example.com',
            scheme: 'https',
            proxied: true,
            peer: '172.18.0.2',
            peer_trusted: false,
          },
        },
      ),
    );
    renderApp('/setup?step=reach');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Trust 172.18.0.2' }));
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'Coming from Audiobookshelf?' });
    const patch = calls.find((c) => c.method === 'PATCH' && c.path === '/admin/settings');
    expect(patch?.body).toEqual({ network: { trusted_proxies: ['172.18.0.2'] } });
  });
});

describe('the end of the flow', () => {
  const bridgeUnpaired = {
    paired: false,
    paired_by: null,
    pairing: null,
    online: false,
    kinds: [],
    features: [],
    libraries: [],
    workers: [],
  };

  it('the Bridge step is no longer the last: Continue goes on to the phone', async () => {
    const calls = mockFetch(
      flowRoutes({}, { 'GET /admin/bridge': { body: bridgeUnpaired }, 'POST /auth/pair': pairOk }),
    );
    renderApp('/setup?step=bridge');
    await screen.findByText(/image: ghcr.io\/kodestar\/audiosilo-bridge:latest/);
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByRole('heading', { name: 'Connect a phone' })).toBeVisible();
    expect(puts(calls)).toEqual([{ steps: { bridge: 'done' } }]);
  });

  it('Finish on the phone step marks the flow finished and opens Overview', async () => {
    const calls = mockFetch(flowRoutes({}, { 'POST /auth/pair': pairOk }));
    const { router } = renderApp('/setup?step=phone');
    await screen.findByRole('img', { name: 'Pairing QR code for your phone' });
    await userEvent.setup().click(screen.getByRole('button', { name: 'Finish setup' }));
    await waitFor(() => expect(router.state.location.pathname).toBe('/'));
    // Reached by a jump: Finish sends only the phone step, counted as done so
    // the card doesn't ask for it at once (ADMIN-05); the server marks every
    // step without a mark skipped, the folder too, since no library was made.
    expect(puts(calls)).toEqual([{ steps: { phone: 'done' }, finished: true }]);
    const card = await screen.findByRole('region', { name: 'Finish setting up' });
    expect(within(card).getByRole('link', { name: /Where are your books/ })).toBeVisible();
    expect(within(card).queryByRole('link', { name: /Connect a phone/ })).toBeNull();
  });

  it('Skip and finish on the phone step still leaves it to do later', async () => {
    const calls = mockFetch(
      flowRoutes(
        { steps: { folder: 'done', naming: 'done', metadata: 'done' } },
        { 'POST /auth/pair': pairOk },
      ),
    );
    const { router } = renderApp('/setup?step=phone');
    await screen.findByRole('img', { name: 'Pairing QR code for your phone' });
    await userEvent.setup().click(screen.getByRole('button', { name: 'Skip and finish' }));
    await waitFor(() => expect(router.state.location.pathname).toBe('/'));
    expect(puts(calls)[0]).toMatchObject({ steps: { phone: 'skipped' }, finished: true });
  });

  it("gives the compose snippet a volume for each library's root (ADMIN-07)", async () => {
    mockFetch(
      flowRoutes(
        { steps: { folder: 'done', naming: 'done', metadata: 'done' } },
        {
          'GET /admin/bridge': { body: bridgeUnpaired },
          'GET /admin/libraries': { body: { libraries: libraries().slice(0, 2) } },
        },
      ),
    );
    renderApp('/setup?step=bridge');
    const snippet = await screen.findByText(/image: ghcr.io\/kodestar\/audiosilo-bridge:latest/);
    expect(snippet.textContent?.match(/^ {6}- \/path\/to\/.*:rw$/gm)).toEqual([
      '      - /path/to/fiction:/mnt/tank/fiction:rw',
      '      - /path/to/kids:/mnt/nas/kids:rw',
    ]);
  });

  it('Finish keeps the marks already made, sending only its own step', async () => {
    const calls = mockFetch(
      flowRoutes(
        { steps: { folder: 'done', naming: 'done', metadata: 'done', reach: 'skipped' } },
        { 'POST /auth/pair': pairOk },
      ),
    );
    const { router } = renderApp('/setup?step=phone');
    await screen.findByRole('img', { name: 'Pairing QR code for your phone' });
    await userEvent.setup().click(screen.getByRole('button', { name: 'Finish setup' }));
    await waitFor(() => expect(router.state.location.pathname).toBe('/'));
    expect(puts(calls)).toEqual([{ steps: { phone: 'done' }, finished: true }]);
    const card = await screen.findByRole('region', { name: 'Finish setting up' });
    expect(within(card).queryByRole('link', { name: /Where are your books/ })).toBeNull();
    expect(within(card).getByRole('link', { name: /reach the server/ })).toBeVisible();
  });
});

describe('the 2.4.0 fixes', () => {
  const jsdom = (globalThis as unknown as { jsdom: { reconfigure(o: { url: string }): void } })
    .jsdom;
  const testUrl = window.location.href;
  const browseAt = (url: string) => jsdom.reconfigure({ url });
  afterEach(() => browseAt(testUrl));

  const pairAt = (web: string, addresses?: { home?: string }) => ({
    body: {
      pairing_token: 'p1',
      server_id: 's1',
      web_url: web,
      ...(addresses ? { addresses } : {}),
    },
  });

  it('counts the Audiobookshelf step as done on Continue (ADMIN-07)', async () => {
    const calls = mockFetch(flowRoutes({ steps: { folder: 'done', naming: 'done' } }));
    renderApp('/setup?step=abs');
    await screen.findByRole('heading', { name: 'Coming from Audiobookshelf?' });
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    await waitFor(() => expect(puts(calls)).toEqual([{ steps: { abs: 'done' } }]));
  });

  it("warns that a phone can't open a loopback link, and leads to the address step (ADMIN-02)", async () => {
    browseAt('http://127.0.0.1:8080/admin/setup');
    mockFetch(
      flowRoutes(
        {},
        { 'POST /auth/pair': pairAt('http://127.0.0.1:8080/web/connect?token=p1&sid=s1') },
      ),
    );
    renderApp('/setup?step=phone');
    const warning = await screen.findByText("A phone can't reach 127.0.0.1:8080");
    expect(warning).toBeVisible();
    const action = screen.getByRole('link', { name: "Set the server's address" });
    expect(action).toHaveAttribute('href', '/admin/setup?step=reach');
    // The address action leads and the QR is dimmed, saying why (ADMIN-07).
    const qr = screen.getByRole('img', {
      name: /won't work on a phone until the server has an address/,
    });
    expect(action.compareDocumentPosition(qr) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(qr.parentElement).toHaveClass('opacity-45');
    // Only the code: New code beside it works, so it isn't dimmed like a disabled button.
    const newCode = screen.getByRole('button', { name: 'New code' });
    expect(newCode).toBeEnabled();
    expect(newCode.closest('.opacity-45')).toBeNull();
  });

  it('records the phone step skipped when its link is unreachable (ADMIN-13.5)', async () => {
    browseAt('http://127.0.0.1:8080/admin/setup');
    const calls = mockFetch(
      flowRoutes(
        { finished: true, steps: { phone: 'skipped' } },
        { 'POST /auth/pair': pairAt('http://127.0.0.1:8080/web/connect?token=p1&sid=s1') },
      ),
    );
    renderApp('/setup?step=phone');
    await screen.findByText("A phone can't reach 127.0.0.1:8080");
    await userEvent.setup().click(screen.getByRole('button', { name: 'Finish setup' }));
    await waitFor(() => expect(puts(calls)).toEqual([{ steps: { phone: 'skipped' } }]));
  });

  it('points the phone at the home address when the page is open at a loopback one', async () => {
    browseAt('http://127.0.0.1:8080/admin/setup');
    mockFetch(
      flowRoutes(
        {},
        {
          'POST /auth/pair': pairAt('http://127.0.0.1:8080/web/connect?token=p1&sid=s1', {
            home: 'http://192.168.1.20:8080',
          }),
        },
      ),
    );
    renderApp('/setup?step=phone');
    expect(
      await screen.findByText(
        /sends your phone to the home address, http:\/\/192\.168\.1\.20:8080/,
      ),
    ).toBeVisible();
    expect(screen.queryByText(/A phone can't reach/)).toBeNull();
  });

  it('says nothing more when the pairing link is already reachable', async () => {
    mockFetch(
      flowRoutes(
        {},
        { 'POST /auth/pair': pairAt('https://books.example.com/web/connect?token=p1&sid=s1') },
      ),
    );
    renderApp('/setup?step=phone');
    await screen.findByRole('img', { name: 'Pairing QR code for your phone' });
    expect(screen.queryByText(/A phone can't reach/)).toBeNull();
    expect(screen.queryByText(/home address,/)).toBeNull();
  });

  it('refuses an address that is not one under its own field, asking nothing (ADMIN-06)', async () => {
    browseAt('http://192.168.1.20:8080/admin/setup');
    const calls = mockFetch(flowRoutes());
    renderApp('/setup?step=reach');
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText('Public address'), 'ftp://books.example.com');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    expect(
      await screen.findByText('Enter a full address, like https://books.example.com.'),
    ).toBeVisible();
    expect(screen.getByLabelText('Public address')).toHaveAttribute('aria-invalid', 'true');
    expect(calls.some((c) => c.method === 'PATCH')).toBe(false);
  });

  it('adds the scheme left off an address before saving it', async () => {
    browseAt('http://192.168.1.20:8080/admin/setup');
    const calls = mockFetch(
      flowRoutes(
        {},
        { 'PATCH /admin/settings': (req) => ({ body: settingsWith(req.body as object) }) },
      ),
    );
    renderApp('/setup?step=reach');
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText('Home address'), '192.168.1.20:8080/');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'Coming from Audiobookshelf?' });
    const patch = calls.find((c) => c.method === 'PATCH' && c.path === '/admin/settings');
    expect(patch?.body).toMatchObject({ general: { lan_url: 'http://192.168.1.20:8080' } });
  });

  it("puts the server's refusal of an address under that field", async () => {
    browseAt('http://192.168.1.20:8080/admin/setup');
    mockFetch(
      flowRoutes(
        {},
        {
          'PATCH /admin/settings': {
            status: 400,
            body: {
              error: 'not a usable address',
              code: 'invalid_setting',
              field: 'general.lan_url',
            },
          },
        },
      ),
    );
    renderApp('/setup?step=reach');
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText('Home address'), 'http://nas.local:8080');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    const alert = await screen.findByRole('alert');
    expect(screen.getByLabelText('Home address')).toHaveAttribute('aria-invalid', 'true');
    expect(alert.id).toBe(`${screen.getByLabelText('Home address').id}-error`);
  });

  it('decides nothing when the naming preview failed and nothing was picked (R-32)', async () => {
    const calls = mockFetch(
      flowRoutes(
        { steps: { folder: 'done' } },
        {
          'GET /admin/libraries': { body: { libraries: libraries().slice(0, 1) } },
          'POST /admin/setup/preview': { status: 500, body: { error: 'boom' } },
        },
      ),
    );
    renderApp('/setup?step=naming');
    await screen.findByRole('heading', { name: 'How are your books named?' });
    await waitFor(() => expect(calls.some((c) => c.path === '/admin/setup/preview')).toBe(true));
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'Community metadata' });
    expect(puts(calls)).toEqual([{ steps: { naming: 'skipped' } }]);
  });

  it("Finish sends only its own step, so another tab's marks are kept (R-10, server#183)", async () => {
    const steps: SetupState['steps'] = {};
    const calls = mockFetch(flowRoutes({ steps }, { 'POST /auth/pair': pairOk }));
    const { router } = renderApp('/setup?step=phone');
    await screen.findByRole('img', { name: 'Pairing QR code for your phone' });
    // Another tab finishes the backups step meanwhile.
    steps.backups = 'done';
    await userEvent.setup().click(screen.getByRole('button', { name: 'Finish setup' }));
    await waitFor(() => expect(router.state.location.pathname).toBe('/'));
    expect(puts(calls).at(-1)).toEqual({ steps: { phone: 'done' }, finished: true });
    expect(steps.backups).toBe('done');
  });

  it('Finish says a restart is still due for a choice made in the flow (ADMIN-03)', async () => {
    mockFetch(
      flowRoutes(
        {},
        {
          'GET /admin/settings': {
            body: settingsWith({ restart_pending: ['metadata.mode'] } as object),
          },
          'POST /auth/pair': pairOk,
        },
      ),
    );
    const { router } = renderApp('/setup?step=phone');
    await screen.findByRole('img', { name: 'Pairing QR code for your phone' });
    await userEvent.setup().click(screen.getByRole('button', { name: 'Finish setup' }));
    await waitFor(() => expect(router.state.location.pathname).toBe('/'));
    expect(
      await screen.findByText(
        'Restart AudioSilo to finish applying Metadata source. Everything else is in use now.',
      ),
    ).toBeVisible();
    // Overview says so too, with the way to Settings.
    expect(
      await screen.findByText('Restart AudioSilo to finish applying your changes'),
    ).toBeVisible();
    expect(screen.getByRole('link', { name: 'Open Settings' })).toBeVisible();
  });
});

describe('the account step (server#369)', () => {
  /** The flow with the account step not yet seen, and the env's printed_password. */
  const accountRoutes = (printed: boolean, over: Record<string, MockRoute> = {}) =>
    flowRoutes(
      { steps: { account: undefined } },
      {
        'PATCH /admin/users/1': (req) => ({
          body: { ...admin, ...(req.body as object) },
        }),
        'POST /auth/password': { status: 204 },
        ...over,
      },
      { printed_password: printed },
    );

  it('opens a fresh server at Your account, before the books folder', async () => {
    mockFetch(accountRoutes(true));
    const { router } = renderApp('/');
    await waitFor(() => expect(router.state.location.pathname).toBe('/setup'));
    expect(await screen.findByRole('heading', { name: 'Your account' })).toBeVisible();
    expect(screen.getByText('Step 1 of 9')).toBeVisible();
  });

  it('renames the admin and sets their own password, then goes on to the folder', async () => {
    const calls = mockFetch(accountRoutes(true));
    renderApp('/setup');
    expect(await screen.findByText('Your password came from the server log')).toBeVisible();
    expect(screen.getByText('At least 8 characters.')).toBeVisible();
    const user = userEvent.setup();
    const name = screen.getByLabelText('Username');
    expect(name).toHaveValue('chris');
    await user.clear(name);
    await user.type(name, ' kode ');
    await user.type(screen.getByLabelText('New password'), 'a-new-password');
    await user.type(screen.getByLabelText('New password again'), 'a-new-password');
    await user.type(screen.getByLabelText('Current password'), 'from-the-log');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByRole('heading', { name: 'Where are your books?' })).toBeVisible();
    expect(sent(calls, 'PATCH', '/admin/users/1')).toEqual([{ username: 'kode' }]);
    expect(sent(calls, 'POST', '/auth/password')).toEqual([
      { password: 'a-new-password', current_password: 'from-the-log' },
    ]);
    expect(puts(calls)).toEqual([{ steps: { account: 'done' } }]);
    // The console names the admin as the server now does.
    expect(screen.getByRole('button', { name: 'Back' })).toBeVisible();
    await user.click(screen.getByRole('button', { name: 'Back' }));
    expect(await screen.findByLabelText('Username')).toHaveValue('kode');
    // The password is their own now: the step no longer asks for one.
    expect(screen.queryByText('Your password came from the server log')).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByRole('heading', { name: 'Where are your books?' })).toBeVisible();
    expect(sent(calls, 'POST', '/auth/password')).toHaveLength(1);
  });

  it('asks for a new password while the admin still has the printed one', async () => {
    const calls = mockFetch(accountRoutes(true));
    renderApp('/setup');
    await screen.findByRole('heading', { name: 'Your account' });
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    expect(
      await screen.findByText(/Choose a new password, or keep the one from the log/),
    ).toBeVisible();
    expect(screen.getByRole('heading', { name: 'Your account' })).toBeVisible();
    expect(calls.some((c) => c.method !== 'GET' && c.method !== 'HEAD')).toBe(false);
  });

  it('checks the new password before asking the server', async () => {
    const calls = mockFetch(accountRoutes(false));
    renderApp('/setup');
    await screen.findByRole('heading', { name: 'Your account' });
    const user = userEvent.setup();
    await user.type(screen.getByLabelText('New password'), 'short');
    await user.type(screen.getByLabelText('New password again'), 'shorter');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByText('Use at least 8 characters.')).toBeVisible();
    expect(screen.getByText("The two passwords don't match.")).toBeVisible();
    expect(screen.getByText('Enter the password you signed in with.')).toBeVisible();
    expect(sent(calls, 'POST', '/auth/password')).toEqual([]);
  });

  it('lets an admin who chose their password (the setup page) change only the name', async () => {
    const calls = mockFetch(accountRoutes(false));
    renderApp('/setup');
    await screen.findByRole('heading', { name: 'Your account' });
    expect(screen.queryByText('Your password came from the server log')).toBeNull();
    expect(
      screen.getByText('Leave it empty to keep your current password. At least 8 characters.'),
    ).toBeVisible();
    const user = userEvent.setup();
    await user.clear(screen.getByLabelText('Username'));
    await user.type(screen.getByLabelText('Username'), 'kode');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'Where are your books?' });
    expect(sent(calls, 'PATCH', '/admin/users/1')).toEqual([{ username: 'kode' }]);
    expect(sent(calls, 'POST', '/auth/password')).toEqual([]);
  });

  it('a wrong current password keeps the session, says so under the field and leaves a new name unsent', async () => {
    const calls = mockFetch(
      accountRoutes(true, {
        'POST /auth/password': {
          status: 401,
          body: { error: 'current password is incorrect', code: 'current_password_incorrect' },
        },
      }),
    );
    renderApp('/setup');
    await screen.findByRole('heading', { name: 'Your account' });
    const user = userEvent.setup();
    await user.clear(screen.getByLabelText('Username'));
    await user.type(screen.getByLabelText('Username'), 'kode');
    await user.type(screen.getByLabelText('New password'), 'a-new-password');
    await user.type(screen.getByLabelText('New password again'), 'a-new-password');
    await user.type(screen.getByLabelText('Current password'), 'wrong');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByText("That isn't the password you signed in with.")).toBeVisible();
    expect(getToken()).toBe('stored');
    expect(screen.getByRole('heading', { name: 'Your account' })).toBeVisible();
    expect(sent(calls, 'PATCH', '/admin/users/1')).toEqual([]);
    expect(puts(calls)).toEqual([]);
  });

  it('a name refused after the password changed sends the password once', async () => {
    let taken = true;
    const calls = mockFetch(
      accountRoutes(true, {
        'PATCH /admin/users/1': (req) =>
          taken
            ? { status: 409, body: { error: 'username already taken', code: 'username_taken' } }
            : { body: { ...admin, ...(req.body as object) } },
      }),
    );
    renderApp('/setup');
    await screen.findByRole('heading', { name: 'Your account' });
    const user = userEvent.setup();
    await user.clear(screen.getByLabelText('Username'));
    await user.type(screen.getByLabelText('Username'), 'sam');
    await user.type(screen.getByLabelText('New password'), 'a-new-password');
    await user.type(screen.getByLabelText('New password again'), 'a-new-password');
    await user.type(screen.getByLabelText('Current password'), 'from-the-log');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByText(/Someone already has that name/)).toBeVisible();
    expect(sent(calls, 'POST', '/auth/password')).toHaveLength(1);
    taken = false;
    await user.clear(screen.getByLabelText('Username'));
    await user.type(screen.getByLabelText('Username'), 'kode');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByRole('heading', { name: 'Where are your books?' })).toBeVisible();
    expect(sent(calls, 'POST', '/auth/password')).toHaveLength(1);
    expect(sent(calls, 'PATCH', '/admin/users/1')).toEqual([
      { username: 'sam' },
      { username: 'kode' },
    ]);
  });

  it('records the password change before a pending rename, including when the admin leaves via the stepper', async () => {
    let finishRename!: (result: MockReply) => void;
    const rename = new Promise<MockReply>((resolve) => {
      finishRename = resolve;
    });
    const calls = mockFetch(accountRoutes(true, { 'PATCH /admin/users/1': () => rename }));
    renderApp('/setup');
    await screen.findByRole('heading', { name: 'Your account' });
    const user = userEvent.setup();
    await user.clear(screen.getByLabelText('Username'));
    await user.type(screen.getByLabelText('Username'), 'sam');
    await user.type(screen.getByLabelText('New password'), 'a-new-password');
    await user.type(screen.getByLabelText('New password again'), 'a-new-password');
    await user.type(screen.getByLabelText('Current password'), 'from-the-log');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    await waitFor(() => expect(sent(calls, 'PATCH', '/admin/users/1')).toHaveLength(1));
    expect(
      calls.filter((c) => ['POST', 'PUT', 'PATCH'].includes(c.method)).map((c) => c.path),
    ).toEqual(['/auth/password', '/admin/setup', '/admin/users/1']);
    expect(puts(calls)).toEqual([{ steps: { account: 'done' } }]);
    finishRename({
      status: 409,
      body: { error: 'username already taken', code: 'username_taken' },
    });
    expect(await screen.findByText(/Someone already has that name/)).toBeVisible();
    expect(screen.getByText('Your new password is saved')).toBeVisible();
    expect(screen.queryByText('Your password came from the server log')).toBeNull();
    expect(puts(calls)).toEqual([{ steps: { account: 'done' } }]);
    await user.click(screen.getByRole('link', { name: /Books folder/ }));
    expect(await screen.findByRole('heading', { name: 'Where are your books?' })).toBeVisible();
    await user.click(screen.getByRole('button', { name: 'Back' }));
    await user.click(screen.getByRole('button', { name: 'Keep chris and this password' }));
    await screen.findByRole('heading', { name: 'Where are your books?' });
    expect(puts(calls)).toEqual([{ steps: { account: 'done' } }]);
  });

  it('a name someone has shows under the field, and nothing else is sent', async () => {
    const calls = mockFetch(
      accountRoutes(false, {
        'PATCH /admin/users/1': {
          status: 409,
          body: { error: 'username already taken', code: 'username_taken' },
        },
      }),
    );
    renderApp('/setup');
    await screen.findByRole('heading', { name: 'Your account' });
    const user = userEvent.setup();
    await user.clear(screen.getByLabelText('Username'));
    await user.type(screen.getByLabelText('Username'), 'sam');
    await user.click(screen.getByRole('button', { name: 'Continue' }));
    expect(await screen.findByText(/Someone already has that name/)).toBeVisible();
    expect(puts(calls)).toEqual([]);
  });

  it('Skip keeps the name and the password', async () => {
    const calls = mockFetch(accountRoutes(true));
    renderApp('/setup');
    await screen.findByRole('heading', { name: 'Your account' });
    await userEvent
      .setup()
      .click(screen.getByRole('button', { name: 'Keep chris and this password' }));
    await screen.findByRole('heading', { name: 'Where are your books?' });
    expect(puts(calls)).toEqual([{ steps: { account: 'skipped' } }]);
    expect(sent(calls, 'PATCH', '/admin/users/1')).toEqual([]);
  });
});

describe('the phone step explains signing in (server#369)', () => {
  it('says how the admin and everyone else sign in, with a way to invite', async () => {
    mockFetch(flowRoutes({}, { 'POST /auth/pair': pairOk }));
    renderApp('/setup?step=phone');
    expect(await screen.findByText('How signing in works')).toBeVisible();
    expect(screen.getByText(/the auth code from the server log/)).toBeVisible();
    expect(screen.getByText(/They don't need a password/)).toBeVisible();
    const invite = screen.getByRole('link', { name: 'Invite someone' });
    expect(invite).toHaveAttribute('href', '/admin/people?invite=true');
    expect(invite).toHaveAttribute('target', '_blank');
    expect(screen.getByText('Step 9 of 9')).toBeVisible();
  });
});

describe('the Audiobookshelf import inside the abs step (server#366)', () => {
  /** Health's summary with three books not matched. */
  const unmatched = () => ({ body: unmatchedSummary(3) });
  const appliedImport = importRow({ status: 'applied', applied_at: '2026-11-14T10:05:00Z' });

  it('holds Connect while the first scan runs, then offers Match automatically', async () => {
    // The libraries poll each second while a scan runs: the clock is the test's.
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    let scanning = true;
    const calls = mockFetch(
      flowRoutes(
        { steps: { folder: 'done', naming: 'done' } },
        {
          'GET /admin/libraries': () => ({
            body: {
              libraries: libraries([
                { scan: scanning ? { ...idle, running: true, total: 40, done: 12 } : idle },
              ]),
            },
          }),
          'GET /admin/issues': unmatched(),
          'GET /admin/users': { body: { users: [] } },
        },
      ),
    );
    renderApp('/setup?step=abs');
    await screen.findByRole('heading', { name: 'Coming from Audiobookshelf?' });
    // The import is right here, not in another tab, without its own step counter.
    const connect = await screen.findByRole('region', { name: 'Connect to Audiobookshelf' });
    expect(screen.queryByText('Step 1 of 3')).not.toBeInTheDocument();
    expect(
      within(connect).getByText(/Wait for the scan to finish/, { selector: '[role="status"]' }),
    ).toBeVisible();
    const button = within(connect).getByRole('button', { name: 'Connect' });
    expect(button).toBeDisabled();
    const user = userEvent.setup();
    await user.type(
      within(connect).getByRole('textbox', { name: 'Audiobookshelf address' }),
      'http://192.168.1.20:13378',
    );
    await user.type(within(connect).getByLabelText('API token'), 'abs-token');
    await user.keyboard('{Enter}');
    expect(calls.some((c) => c.path === '/admin/imports/abs/users')).toBe(false);
    expect(
      screen.queryByRole('link', { name: 'Match automatically (opens in a new tab)' }),
    ).not.toBeInTheDocument();

    // The scan ends: Connect works, and the offer opens Health in a new tab.
    scanning = false;
    await act(() => vi.advanceTimersByTimeAsync(1000));
    await waitFor(() => expect(button).toBeEnabled());
    expect(within(connect).queryByText(/Wait for the scan to finish/)).not.toBeInTheDocument();
    const offer = await screen.findByRole('link', {
      name: 'Match automatically (opens in a new tab)',
    });
    expect(offer).toHaveAttribute('href', '/admin/health?issue=unmatched');
    expect(offer).toHaveAttribute('target', '_blank');
    expect(screen.getByText('3 books not matched')).toBeVisible();
    expect(calls.some((c) => c.method === 'POST' && c.path.startsWith('/admin/match-runs'))).toBe(
      false,
    );

    await user.click(button);
    await waitFor(() =>
      expect(calls.some((c) => c.path === '/admin/imports/abs/users')).toBe(true),
    );
  });

  it('says the folder step comes first while there is no books library (server#396)', async () => {
    const calls = mockFetch(
      flowRoutes(
        { steps: { folder: 'skipped', naming: 'skipped' } },
        { 'GET /admin/users': { body: { users: [] } } },
      ),
    );
    renderApp('/setup?step=abs');
    const connect = await screen.findByRole('region', { name: 'Connect to Audiobookshelf' });
    expect(
      within(connect).getByText(/Add your books folder first \(Where are your books\?\)/, {
        selector: '[role="status"]',
      }),
    ).toBeVisible();
    expect(within(connect).getByRole('button', { name: 'Connect' })).toBeDisabled();
    const user = userEvent.setup();
    await user.type(
      within(connect).getByRole('textbox', { name: 'Audiobookshelf address' }),
      'http://192.168.1.20:13378',
    );
    await user.type(within(connect).getByLabelText('API token'), 'abs-token');
    await user.keyboard('{Enter}');
    expect(calls.some((c) => c.path === '/admin/imports/abs/users')).toBe(false);
  });

  it('holds Start and Apply while a scan runs, with one Back while mapping (server#396)', async () => {
    let scanning = false;
    const review = importRow({
      status: 'review',
      summary: {
        items: 2,
        matched: { path: 2, asin: 0, isbn: 0, title: 0 },
        unmatched: 0,
        sessions: 5,
        skipped_after_cutoff: 0,
        listened: 3600,
        estimated: 0,
        progress: 1,
        finished: 0,
        bookmarks: 0,
        first_listen: '2026-01-01T00:00:00Z',
        last_listen: '2026-02-01T00:00:00Z',
      },
    });
    const calls = mockFetch(
      flowRoutes(
        { steps: { folder: 'done', naming: 'done' } },
        {
          'GET /admin/libraries': () => ({
            body: {
              libraries: libraries([
                { scan: scanning ? { ...idle, running: true, total: 40, done: 12 } : idle },
              ]),
            },
          }),
          'GET /admin/imports': { body: { imports: [review] } },
          'GET /admin/users': { body: { users: [admin] } },
          'POST /admin/imports/abs/users': {
            body: {
              users: [{ abs_id: 'u1', username: 'chris', type: 'root', suggested_user_id: 1 }],
            },
          },
        },
      ),
    );
    const { queryClient } = renderApp('/setup?step=abs');
    const connect = await screen.findByRole('region', { name: 'Connect to Audiobookshelf' });
    const user = userEvent.setup();
    await user.type(
      within(connect).getByRole('textbox', { name: 'Audiobookshelf address' }),
      'http://192.168.1.20:13378',
    );
    await user.type(within(connect).getByLabelText('API token'), 'abs-token');
    expect(screen.getAllByRole('button', { name: 'Back' })).toHaveLength(1);
    await user.click(within(connect).getByRole('button', { name: 'Connect' }));
    // Mapping: the map card's Back only, the step's waits until it closes.
    await screen.findByRole('combobox', { name: 'AudioSilo person for chris' });
    expect(screen.getAllByRole('button', { name: 'Back' })).toHaveLength(1);

    // A scan starts (a rescan, a library added in another tab): Start and Apply wait.
    scanning = true;
    await act(() => queryClient.invalidateQueries({ queryKey: ['admin', 'libraries'] }));
    await waitFor(() =>
      expect(screen.getByRole('button', { name: /Fetch history for/ })).toBeDisabled(),
    );
    const card = screen.getByRole('region', { name: 'samantha → sam' });
    expect(within(card).getByRole('button', { name: 'Apply for sam' })).toBeDisabled();
    expect(within(card).getByText(/Wait for the scan to finish/)).toBeVisible();
    expect(calls.some((c) => c.method === 'POST' && c.path === '/admin/imports/abs')).toBe(false);
  });

  it('offers Match automatically once an import is applied, and Continue still ends the step', async () => {
    const calls = mockFetch(
      flowRoutes(
        { steps: { folder: 'done', naming: 'done' } },
        {
          // No library yet (the folder came from config, say): only the applied import offers it.
          'GET /admin/libraries': { body: { libraries: [] } },
          'GET /admin/issues': unmatched(),
          'GET /admin/imports': { body: { imports: [appliedImport] } },
        },
      ),
    );
    renderApp('/setup?step=abs');
    const history = await screen.findByRole('region', { name: 'Past imports' });
    expect(await within(history).findByText('3 books not matched')).toBeVisible();
    expect(
      within(history).getByRole('link', { name: 'Match automatically (opens in a new tab)' }),
    ).toHaveAttribute('target', '_blank');
    // One offer, not a second one under the import.
    expect(
      screen.getAllByRole('link', { name: 'Match automatically (opens in a new tab)' }),
    ).toHaveLength(1);
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    await waitFor(() => expect(puts(calls)).toEqual([{ steps: { abs: 'done' } }]));
  });

  it('holds the offer until the imports are read: an applied one shows it in the history only', async () => {
    let answer!: () => void;
    const held = new Promise<void>((resolve) => {
      answer = resolve;
    });
    mockFetch(
      flowRoutes(
        { steps: { folder: 'done', naming: 'done' } },
        {
          // A scanned library: the step would offer Match automatically under the form.
          'GET /admin/libraries': { body: { libraries: libraries() } },
          'GET /admin/issues': unmatched(),
          'GET /admin/imports': async () => {
            await held;
            return { body: { imports: [appliedImport] } };
          },
        },
      ),
    );
    renderApp('/setup?step=abs');
    await screen.findByRole('region', { name: 'Connect to Audiobookshelf' });
    // The count is here before the imports: no offer yet, it would move when they arrive.
    await expect(
      screen.findByRole(
        'link',
        { name: 'Match automatically (opens in a new tab)' },
        { timeout: 250 },
      ),
    ).rejects.toThrow();
    answer();
    const history = await screen.findByRole('region', { name: 'Past imports' });
    expect(
      await within(history).findByRole('link', {
        name: 'Match automatically (opens in a new tab)',
      }),
    ).toBeVisible();
    expect(
      screen.getAllByRole('link', { name: 'Match automatically (opens in a new tab)' }),
    ).toHaveLength(1);
  });
});

describe('the marketplace nearest the admin (server#192)', () => {
  afterEach(() => vi.restoreAllMocks());
  const metadataRoutes = (metadata: Partial<AdminSettings['metadata']>, over = {}) =>
    flowRoutes(
      {},
      {
        'GET /admin/settings': { body: settingsWithMetadata(metadata) },
        'PATCH /admin/settings': (req) => ({ body: settingsWith(req.body as object) }),
        ...over,
      },
    );
  const patches = (calls: ReturnType<typeof mockFetch>) => sent(calls, 'PATCH', '/admin/settings');

  it('preselects it from the browser when none was ever chosen, and saves it on Continue', async () => {
    vi.spyOn(navigator, 'languages', 'get').mockReturnValue(['en-GB', 'en']);
    const calls = mockFetch(metadataRoutes({ region_chosen: false }));
    renderApp('/setup?step=metadata');
    expect(await screen.findByLabelText('Audible marketplace')).toHaveValue('uk');
    expect(screen.getByText(/Picked from your browser's language and time zone/)).toBeVisible();
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'How will people reach the server?' });
    expect(patches(calls)).toEqual([{ metadata: { region: 'uk' } }]);
  });

  it('saves the preselection even when it is the US store, so it counts as chosen', async () => {
    vi.spyOn(navigator, 'languages', 'get').mockReturnValue(['en-US']);
    vi.spyOn(Intl.DateTimeFormat.prototype, 'resolvedOptions').mockReturnValue({
      timeZone: 'America/Chicago',
    } as Intl.ResolvedDateTimeFormatOptions);
    const calls = mockFetch(metadataRoutes({ region_chosen: false }));
    renderApp('/setup?step=metadata');
    expect(await screen.findByLabelText('Audible marketplace')).toHaveValue('us');
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'How will people reach the server?' });
    expect(patches(calls)).toEqual([{ metadata: { region: 'us' } }]);
  });

  it('preselects by the time zone over an en-US browser (server#391)', async () => {
    vi.spyOn(navigator, 'languages', 'get').mockReturnValue(['en-US', 'en']);
    vi.spyOn(Intl.DateTimeFormat.prototype, 'resolvedOptions').mockReturnValue({
      timeZone: 'Europe/Paris',
    } as Intl.ResolvedDateTimeFormatOptions);
    mockFetch(metadataRoutes({ region_chosen: false }));
    renderApp('/setup?step=metadata');
    expect(await screen.findByLabelText('Audible marketplace')).toHaveValue('fr');
  });

  it('with nothing to place a store, keeps no preference and saves nothing as chosen (server#391)', async () => {
    vi.spyOn(navigator, 'languages', 'get').mockReturnValue(['nl-NL']);
    vi.spyOn(Intl.DateTimeFormat.prototype, 'resolvedOptions').mockReturnValue({
      timeZone: 'Europe/Amsterdam',
    } as Intl.ResolvedDateTimeFormatOptions);
    const calls = mockFetch(metadataRoutes({ region_chosen: false }));
    renderApp('/setup?step=metadata');
    expect(await screen.findByLabelText('Audible marketplace')).toHaveValue('');
    expect(screen.queryByText(/Picked from your browser's language and time zone/)).toBeNull();
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'How will people reach the server?' });
    expect(patches(calls)).toEqual([]);
  });

  it.each([
    ['one already chosen', { region_chosen: true }],
    ['an older server that says nothing', {}],
  ])('keeps the saved value for %s', async (_, metadata) => {
    vi.spyOn(navigator, 'languages', 'get').mockReturnValue(['en-GB']);
    const calls = mockFetch(metadataRoutes(metadata));
    renderApp('/setup?step=metadata');
    expect(await screen.findByLabelText('Audible marketplace')).toHaveValue('');
    expect(screen.queryByText(/Picked from your browser/)).toBeNull();
    await userEvent.setup().click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'How will people reach the server?' });
    expect(patches(calls)).toEqual([]);
  });

  it('never preselects over a marketplace the environment sets', async () => {
    vi.spyOn(navigator, 'languages', 'get').mockReturnValue(['en-GB']);
    const s = settingsWithMetadata(
      { region: 'de', region_chosen: true },
      { 'metadata.region': 'AUDIOSILO_METADATA_REGION' },
    );
    mockFetch(flowRoutes({}, { 'GET /admin/settings': { body: s } }));
    renderApp('/setup?step=metadata');
    const select = await screen.findByLabelText('Audible marketplace');
    expect(select).toHaveValue('de');
    expect(select).toBeDisabled();
  });
});
