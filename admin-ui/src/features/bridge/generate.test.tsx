import { act, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { keys } from '@/api/hooks';
import { setToken } from '@/api/token';
import type { BridgeEstimate, BridgeJob, BridgeStatus, SeriesBook } from '@/api/types';
import { mockFetch, type MockRequest, type MockRoute } from '@/test/fetch-mock';
import { libraries, serverInfo } from '@/test/fixtures';
import { bookDetail } from '@/test/library-fixtures';
import { renderApp } from '@/test/render-app';
import { signedInRoutes } from '@/test/routes';

// The book page's characters-and-recaps action: the gate, the confirmation
// with its estimate, the queue order, and a job's live status.

const BOOK_PATH = 'Brandon Sanderson/The Stormlight Archive/01 - The Way of Kings';
const URL = `/library/book?library=1&path=${encodeURIComponent(BOOK_PATH)}`;

const bridgeOn = {
  ...serverInfo,
  capabilities: { ...serverInfo.capabilities, bridge: true },
  bridge: { version: '0.2.0', features: ['bridge', 'sidecars'] },
};

/** The contributions module on (Phase 2b): the contribute switch is offered. */
const contributionsOn = {
  ...bridgeOn,
  capabilities: { ...bridgeOn.capabilities, contributions: true },
  bridge: { version: '0.3.0', features: ['bridge', 'sidecars', 'contribute'] },
};

function estimate(over: Partial<BridgeEstimate> = {}): BridgeEstimate {
  return {
    kind: 'sidecars.generate',
    library_id: 1,
    path: BOOK_PATH,
    source: 'audio',
    duration_seconds: 163800,
    asr_hours: 11.4,
    agent_cost_usd: 18.2,
    subscription: false,
    agent_ready: true,
    can_contribute: true,
    figures: true,
    writable: true,
    can_describe: false,
    can_carryover: false,
    has: {
      community: { characters: false, recaps: false, description: false },
      local: { characters: false, recaps: false, description: false },
    },
    earlier: [],
    ...over,
  };
}

/** A book of the estimate's series block, missing unless told otherwise. */
function seriesBook(index: string, over: Partial<SeriesBook> = {}): SeriesBook {
  return {
    library_id: 1,
    path: `B/${index}`,
    title: `Book ${index}`,
    series_index: index,
    asr_hours: 2,
    agent_cost_usd: 3,
    state: 'missing',
    ...over,
  };
}

/** This book in its series block. */
const thisBook = (over: Partial<SeriesBook> = {}) =>
  seriesBook('1', { path: BOOK_PATH, title: 'The Way of Kings', current: true, ...over });

function job(over: Partial<BridgeJob> = {}): BridgeJob {
  return {
    id: 31,
    kind: 'sidecars.generate',
    library_id: 1,
    path: BOOK_PATH,
    params: { source: 'auto', contribute: 'local' },
    state: 'running',
    progress: {},
    result: {},
    error: '',
    requested_by: { id: 1, username: 'chris' },
    priority: 0,
    attempts: 1,
    lease_until: null,
    cancel_requested: false,
    created_at: '2026-10-15T12:00:00Z',
    updated_at: '2026-10-15T12:10:00Z',
    claimed_at: '2026-10-15T12:00:05Z',
    finished_at: null,
    ...over,
  };
}

function routes(over: Record<string, MockRoute> = {}) {
  return signedInRoutes({
    'GET /server': { body: bridgeOn },
    'GET /admin/libraries/1/book': { body: bookDetail() },
    'GET /admin/bridge/jobs': { body: { jobs: [] } },
    'GET /admin/bridge/estimate': { body: estimate() },
    ...over,
  });
}

const queued = (calls: MockRequest[]) =>
  calls.filter((c) => c.method === 'POST' && c.path === '/admin/bridge/jobs');

/** The estimates asked for, brief (the card) or full (the dialog). */
const estimates = (calls: MockRequest[], brief: boolean) =>
  calls.filter(
    (c) => c.path === '/admin/bridge/estimate' && (c.query.get('brief') === '1') === brief,
  );

beforeEach(() => setToken('stored'));
afterEach(() => vi.unstubAllGlobals());

describe('generate characters and recaps', () => {
  it('waits for the library kind and skips estimates and chapter editing for an episode', async () => {
    let finish!: () => void;
    const pending = new Promise<void>((resolve) => {
      finish = resolve;
    });
    const calls = mockFetch(
      routes({
        'GET /admin/libraries': async () => {
          await pending;
          return { body: { libraries: libraries([{ id: 1, kind: 'podcasts' }]) } };
        },
      }),
    );
    const { queryClient } = renderApp(URL);
    await screen.findByRole('heading', { name: 'Chapters' });
    expect(screen.queryByRole('button', { name: 'Edit chapters' })).toBeNull();
    expect(estimates(calls, true)).toHaveLength(0);
    await act(async () => finish());
    await waitFor(() => expect(queryClient.getQueryState(keys.libraries)?.status).toBe('success'));
    expect(screen.queryByRole('button', { name: 'Edit chapters' })).toBeNull();
    expect(estimates(calls, true)).toHaveLength(0);
  });

  it('stays hidden without an online Bridge offering it, and asks nothing', async () => {
    const calls = mockFetch(routes({ 'GET /server': { body: serverInfo } }));
    renderApp(URL);
    await screen.findByRole('heading', { level: 1, name: 'The Way of Kings' });
    expect(screen.queryByRole('button', { name: /generate characters/i })).toBeNull();
    expect(calls.some((c) => c.path.startsWith('/admin/bridge'))).toBe(false);
  });

  it('says the community covers the book, with a link to the card, instead of the action', async () => {
    const user = userEvent.setup();
    mockFetch(
      routes({
        'GET /admin/bridge/estimate': {
          body: estimate({
            has: {
              community: { characters: true, recaps: true, description: false },
              // Files generated here before: masked by the community's, so no note and no Regenerate.
              local: { characters: true, recaps: true, description: false },
            },
          }),
        },
      }),
    );
    renderApp(URL);
    await screen.findByText('The community already has characters and recaps for this book.');
    expect(screen.queryByRole('button', { name: /generate characters/i })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Regenerate' })).toBeNull();
    expect(screen.queryByText('Generated on this server.')).toBeNull();
    const card = document.getElementById('characters-and-recaps')!;
    const scrolled = vi.spyOn(card, 'scrollIntoView');
    const link = screen.getByRole('link', { name: 'See them' });
    expect(link).toHaveAttribute('href', '#characters-and-recaps');
    await user.click(link);
    expect(scrolled).toHaveBeenCalled();
    expect(card).toHaveFocus();
  });

  it('offers Generate while the community has only one of characters and recaps', async () => {
    mockFetch(
      routes({
        'GET /admin/bridge/estimate': {
          body: estimate({
            has: {
              community: { characters: true, recaps: false, description: false },
              local: { characters: false, recaps: false, description: false },
            },
          }),
        },
      }),
    );
    renderApp(URL);
    await screen.findByRole('button', { name: /generate characters/i });
    expect(screen.queryByText(/already has characters and recaps/)).toBeNull();
  });

  it('offers Generate, not Regenerate, when the only file generated here is masked by the community', async () => {
    // The player reads /meta's work.generated, where a masked file shows nowhere: the two
    // label the book alike (server#218). The job still rewrites that file, so the dialog
    // says so.
    const user = userEvent.setup();
    mockFetch(
      routes({
        'GET /admin/bridge/estimate': {
          body: estimate({
            has: {
              community: { characters: true, recaps: false, description: false },
              local: { characters: true, recaps: false, description: false },
            },
          }),
        },
      }),
    );
    renderApp(URL);
    const action = await screen.findByRole('button', { name: /generate characters/i });
    expect(screen.queryByRole('button', { name: 'Regenerate' })).toBeNull();
    expect(screen.queryByText('Generated on this server.')).toBeNull();
    await user.click(action);
    const dialog = await screen.findByRole('dialog', { name: 'Generate characters and recaps' });
    expect(
      await within(dialog).findByText('This replaces the characters and recaps generated before.'),
    ).toBeInTheDocument();
  });

  it('says nothing is replaced when the book has no generated characters or recaps', async () => {
    const user = userEvent.setup();
    mockFetch(routes());
    renderApp(URL);
    await user.click(await screen.findByRole('button', { name: 'Generate characters and recaps' }));
    const dialog = await screen.findByRole('dialog', { name: 'Generate characters and recaps' });
    await within(dialog).findByRole('button', { name: 'Generate' });
    expect(
      within(dialog).queryByText('This replaces the characters and recaps generated before.'),
    ).toBeNull();
  });

  it('shows no covered line while the Bridge is away', async () => {
    const calls = mockFetch(routes({ 'GET /server': { body: serverInfo } }));
    renderApp(URL);
    await screen.findByRole('heading', { level: 1, name: 'The Way of Kings' });
    expect(calls.some((c) => c.path === '/admin/bridge/estimate')).toBe(false);
    expect(screen.queryByText(/already has characters and recaps/)).toBeNull();
  });

  it('shows the estimate and the series, and queues up to here, the whole series or this book alone', async () => {
    const user = userEvent.setup();
    const calls = mockFetch(
      routes({
        'GET /server': { body: contributionsOn },
        'GET /admin/bridge/estimate': {
          body: estimate({
            source: 'ebook',
            ebook: `${BOOK_PATH}/The Way of Kings.epub`,
            asr_hours: 0,
            agent_cost_usd: 4,
            series: {
              name: 'The Stormlight Archive',
              more_before: false,
              more_after: true,
              books: [
                seriesBook('0.5', { path: 'B/Prequel 0', title: 'Prequel' }),
                thisBook(),
                seriesBook('2', { title: 'Words of Radiance', asr_hours: 3, agent_cost_usd: 5 }),
              ],
            },
          }),
        },
        'POST /admin/bridge/jobs': (req) => ({
          status: 201,
          body: job({ path: (req.body as { path: string }).path, state: 'queued' }),
        }),
      }),
    );
    renderApp(URL);
    await user.click(await screen.findByRole('button', { name: 'Generate characters and recaps' }));
    const dialog = await screen.findByRole('dialog', { name: 'Generate characters and recaps' });
    expect(await within(dialog).findByText('The ebook beside it')).toBeInTheDocument();
    expect(within(dialog).getByText('The Way of Kings.epub')).toBeInTheDocument();
    // A Bridge that can contribute, with the module on: the switch starts on.
    expect(within(dialog).getByRole('switch')).toBeChecked();
    expect(
      within(dialog).getByText('On this server, and offered to the community metadata'),
    ).toBeInTheDocument();
    // The series, each book with its state, this one marked, more after it.
    const series = within(dialog).getByRole('region', { name: 'Series: The Stormlight Archive' });
    expect(within(series).getByText('Prequel')).toBeInTheDocument();
    expect(within(series).getAllByText('Not yet')).toHaveLength(3);
    expect(within(series).getByText('Later books not shown')).toBeInTheDocument();
    // Up to here, by default: the earlier book first, said in one sentence.
    expect(within(series).getByRole('radio', { name: /up to here/i })).toBeChecked();
    expect(
      within(series).getByText('Book 0.5 goes first; book 1 waits for it and builds on it.'),
    ).toBeInTheDocument();
    // The figures quote every run the button queues: the earlier book's audio
    // and both agent runs.
    expect(within(dialog).getByText('About 2h for 2 books')).toBeInTheDocument();
    expect(within(dialog).getByText('About $7.00 for 2 books')).toBeInTheDocument();
    // This book alone: the ebook needs no transcription, and it starts without the book before.
    await user.click(within(series).getByRole('radio', { name: /just this book/i }));
    expect(within(dialog).getByText('None needed')).toBeInTheDocument();
    expect(within(dialog).getByText('About $4.00')).toBeInTheDocument();
    expect(
      within(series).getByText(
        "Book 1 starts without book 0.5, so its recaps won't know what happened there.",
      ),
    ).toBeInTheDocument();
    // The whole series: every missing book, in reading order.
    await user.click(within(series).getByRole('radio', { name: /the whole series/i }));
    expect(within(dialog).getByText('About 5h for 3 books')).toBeInTheDocument();
    expect(within(dialog).getByText('About $12.00 for 3 books')).toBeInTheDocument();
    // The card asked for the brief estimate; the dialog for the full one, once.
    expect(estimates(calls, true).length).toBeGreaterThan(0);
    expect(estimates(calls, false)).toHaveLength(1);

    await user.click(within(dialog).getByRole('button', { name: 'Generate for 3 books' }));
    await waitFor(() => expect(queued(calls)).toHaveLength(3));
    const params = { source: 'auto', contribute: 'issue' };
    expect(queued(calls).map((c) => c.body)).toEqual([
      { kind: 'sidecars.generate', library_id: 1, path: 'B/Prequel 0', params },
      { kind: 'sidecars.generate', library_id: 1, path: BOOK_PATH, params },
      { kind: 'sidecars.generate', library_id: 1, path: 'B/2', params },
    ]);
  });

  it('never queues a book of the series that is done, open or unchecked, and words what the run builds on', async () => {
    const user = userEvent.setup();
    const books = [
      seriesBook('0.5', { state: 'unknown' }),
      // A state from a newer server is labelled as unchecked and never queued.
      seriesBook('0.6', { state: 'archived' as SeriesBook['state'] }),
      seriesBook('0.7', { state: 'done', recaps_from: 'generated', description: false }),
      seriesBook('0.8', { state: 'queued', job_id: 7 }),
      seriesBook('0.9', { state: 'done', recaps_from: 'community' }),
      thisBook(),
    ];
    const body = estimate({
      can_describe: true,
      has: {
        community: { characters: false, recaps: false, description: false },
        local: { characters: false, recaps: false, description: false },
        // A hand-placed recaps.json with a summary alone (server#616).
        files: { characters: false, recaps: true, description: false },
      },
      series: { name: 'Stormlight', more_before: false, more_after: false, books },
    });
    const calls = mockFetch(
      routes({
        'GET /admin/bridge/estimate': { body },
        'POST /admin/bridge/jobs': (req) => ({
          status: 201,
          body: job({ ...(req.body as Partial<BridgeJob>), state: 'queued' }),
        }),
      }),
    );
    renderApp(URL);
    await user.click(await screen.findByRole('button', { name: 'Generate characters and recaps' }));
    const dialog = await screen.findByRole('dialog');
    const series = await within(dialog).findByRole('region', { name: 'Series: Stormlight' });
    expect(within(series).getAllByText("Couldn't check")).toHaveLength(2);
    for (const label of ['Done', 'Queued', 'Done (community)', 'Not yet']) {
      expect(within(series).getByText(label)).toBeInTheDocument();
    }
    // Nothing else is missing: no choice to make.
    expect(within(series).queryByRole('radio')).toBeNull();
    // The book before has community recaps only, and this Bridge can't build on those.
    expect(
      within(series).getByText(
        "Book 1 starts fresh: book 0.9's recaps are the community's, and the Bridge has no notes of it to build on.",
      ),
    ).toBeInTheDocument();
    expect(
      within(dialog).getByText("This replaces the book's recaps.json, which holds a summary only."),
    ).toBeInTheDocument();
    // The done book with no description is offered one, after the run.
    const describe = within(dialog).getByRole('checkbox', {
      name: /also write the missing description for 1 book/i,
    });
    expect(describe).not.toBeChecked();
    await user.click(describe);
    await user.click(within(dialog).getByRole('button', { name: 'Generate' }));
    await waitFor(() => expect(queued(calls)).toHaveLength(2));
    expect(
      queued(calls).map((c) => [(c.body as BridgeJob).kind, (c.body as BridgeJob).path]),
    ).toEqual([
      ['sidecars.generate', BOOK_PATH],
      ['sidecars.describe', 'B/0.7'],
    ]);
  });

  it('says the run builds on community recaps once the Bridge can', async () => {
    const user = userEvent.setup();
    mockFetch(
      routes({
        'GET /admin/bridge/estimate': {
          body: estimate({
            can_carryover: true,
            series: {
              name: 'Stormlight',
              more_before: false,
              more_after: false,
              books: [seriesBook('0.9', { state: 'done', recaps_from: 'community' }), thisBook()],
            },
          }),
        },
      }),
    );
    renderApp(URL);
    await user.click(await screen.findByRole('button', { name: 'Generate characters and recaps' }));
    const dialog = await screen.findByRole('dialog');
    expect(await within(dialog).findByText('Book 1 builds on book 0.9.')).toBeInTheDocument();
    expect(within(dialog).queryByText(/starts fresh/)).toBeNull();
  });

  it('shows a book busy with another job, counts it apart, and never queues it', async () => {
    const user = userEvent.setup();
    const calls = mockFetch(
      routes({
        'GET /admin/bridge/estimate': {
          body: estimate({
            series: {
              name: 'Stormlight',
              more_before: false,
              more_after: false,
              books: [
                seriesBook('0.5'),
                seriesBook('0.7', { state: 'busy' }),
                thisBook(),
                seriesBook('2', { state: 'busy' }),
                seriesBook('3'),
              ],
            },
          }),
        },
        'POST /admin/bridge/jobs': (req) => ({
          status: 201,
          body: job({ ...(req.body as Partial<BridgeJob>), state: 'queued' }),
        }),
      }),
    );
    renderApp(URL);
    await user.click(await screen.findByRole('button', { name: 'Generate characters and recaps' }));
    const dialog = await screen.findByRole('dialog');
    const series = await within(dialog).findByRole('region', { name: 'Series: Stormlight' });
    expect(within(series).getAllByText('Busy with another job')).toHaveLength(2);
    // Up to here: the busy book before is passed over, and never goes first.
    expect(
      within(series).getByText('1 book busy with another job is skipped this time.'),
    ).toBeInTheDocument();
    expect(
      within(series).getByText(
        "Book 0.7 is busy with another job and isn't generated now, so book 1 may start without it.",
      ),
    ).toBeInTheDocument();
    // This book alone passes over nothing.
    await user.click(within(series).getByRole('radio', { name: /just this book/i }));
    expect(within(series).queryByText(/skipped this time/)).toBeNull();
    // The whole series: both busy books passed over, the missing ones queued.
    await user.click(within(series).getByRole('radio', { name: /the whole series/i }));
    expect(
      within(series).getByText('2 books busy with another job are skipped this time.'),
    ).toBeInTheDocument();
    await user.click(within(dialog).getByRole('button', { name: 'Generate for 3 books' }));
    await waitFor(() => expect(queued(calls)).toHaveLength(3));
    expect(queued(calls).map((c) => (c.body as { path: string }).path)).toEqual([
      'B/0.5',
      BOOK_PATH,
      'B/3',
    ]);
  });

  it("won't queue while the Bridge can't write to the library", async () => {
    const user = userEvent.setup();
    mockFetch(routes({ 'GET /admin/bridge/estimate': { body: estimate({ writable: false }) } }));
    renderApp(URL);
    await user.click(await screen.findByRole('button', { name: 'Generate characters and recaps' }));
    const dialog = await screen.findByRole('dialog');
    expect(
      await within(dialog).findByText("The Bridge can't write to this library"),
    ).toBeInTheDocument();
    expect(within(dialog).getByRole('button', { name: 'Generate' })).toBeDisabled();
  });

  it('says why a queue was refused, inline', async () => {
    const user = userEvent.setup();
    mockFetch(
      routes({
        'POST /admin/bridge/jobs': {
          status: 409,
          body: { error: 'library not writable', code: 'library_not_writable' },
        },
      }),
    );
    renderApp(URL);
    await user.click(await screen.findByRole('button', { name: 'Generate characters and recaps' }));
    const dialog = await screen.findByRole('dialog');
    await user.click(await within(dialog).findByRole('button', { name: 'Generate' }));
    expect(
      await within(dialog).findByText(/The Bridge can't write to this library\. Check its mapping/),
    ).toBeInTheDocument();
  });

  it('offers contributing only when the Bridge can, and then queues for this server only', async () => {
    const user = userEvent.setup();
    const calls = mockFetch(
      routes({
        'GET /server': { body: contributionsOn },
        'GET /admin/bridge/estimate': { body: estimate({ can_contribute: false }) },
        'POST /admin/bridge/jobs': { status: 201, body: job({ state: 'queued' }) },
      }),
    );
    renderApp(URL);
    await user.click(await screen.findByRole('button', { name: 'Generate characters and recaps' }));
    const dialog = await screen.findByRole('dialog', { name: 'Generate characters and recaps' });
    expect(await within(dialog).findByText('On this server only')).toBeInTheDocument();
    expect(within(dialog).queryByRole('switch')).toBeNull();
    expect(within(dialog).queryByText('Also contribute to the community')).toBeNull();
    await user.click(within(dialog).getByRole('button', { name: 'Generate' }));
    await waitFor(() => expect(queued(calls)).toHaveLength(1));
    expect(queued(calls)[0].body).toMatchObject({ params: { contribute: 'local' } });
  });

  it('offers no contribute switch while the contributions module is off, even when the Bridge can', async () => {
    const user = userEvent.setup();
    const calls = mockFetch(
      routes({
        'GET /admin/bridge/estimate': { body: estimate({ can_contribute: true }) },
        'POST /admin/bridge/jobs': { status: 201, body: job({ state: 'queued' }) },
      }),
    );
    renderApp(URL);
    await user.click(await screen.findByRole('button', { name: 'Generate characters and recaps' }));
    const dialog = await screen.findByRole('dialog', { name: 'Generate characters and recaps' });
    expect(await within(dialog).findByText('On this server only')).toBeInTheDocument();
    expect(within(dialog).queryByRole('switch')).toBeNull();
    await user.click(within(dialog).getByRole('button', { name: 'Generate' }));
    await waitFor(() => expect(queued(calls)).toHaveLength(1));
    expect(queued(calls)[0].body).toMatchObject({ params: { contribute: 'local' } });
  });

  it('keeps the results on this server when the switch is turned off', async () => {
    const user = userEvent.setup();
    const calls = mockFetch(
      routes({
        'GET /server': { body: contributionsOn },
        'POST /admin/bridge/jobs': { status: 201, body: job({ state: 'queued' }) },
      }),
    );
    renderApp(URL);
    await user.click(await screen.findByRole('button', { name: 'Generate characters and recaps' }));
    const dialog = await screen.findByRole('dialog', { name: 'Generate characters and recaps' });
    const toggle = await within(dialog).findByRole('switch', {
      name: 'Also contribute to the community',
    });
    expect(toggle).toBeChecked();
    await user.click(toggle);
    expect(within(dialog).getByText('On this server only')).toBeInTheDocument();
    await user.click(within(dialog).getByRole('button', { name: 'Generate' }));
    await waitFor(() => expect(queued(calls)).toHaveLength(1));
    expect(queued(calls)[0].body).toMatchObject({ params: { contribute: 'local' } });
  });

  it("tells a Bridge that hasn't sent its figures from an agent that isn't ready", async () => {
    const user = userEvent.setup();
    mockFetch(
      routes({
        'GET /admin/bridge/estimate': {
          body: estimate({
            figures: false,
            agent_ready: false,
            can_contribute: false,
            asr_hours: 0,
            agent_cost_usd: null,
          }),
        },
      }),
    );
    renderApp(URL);
    await user.click(await screen.findByRole('button', { name: 'Generate characters and recaps' }));
    const dialog = await screen.findByRole('dialog', { name: 'Generate characters and recaps' });
    expect(
      await within(dialog).findByText("The Bridge hasn't reported on its agent yet"),
    ).toBeInTheDocument();
    expect(within(dialog).queryByText("The Bridge's agent isn't ready")).toBeNull();
  });

  it('keeps the open dialog when the Bridge goes offline, and says so', async () => {
    const user = userEvent.setup();
    const calls = mockFetch(
      routes({ 'POST /admin/bridge/jobs': { status: 201, body: job({ state: 'queued' }) } }),
    );
    const { queryClient } = renderApp(URL);
    await user.click(await screen.findByRole('button', { name: 'Generate characters and recaps' }));
    const dialog = await screen.findByRole('dialog', { name: 'Generate characters and recaps' });
    await within(dialog).findByText('On this server only');
    // The next GET /server says the Bridge is away.
    act(() => queryClient.setQueryData(keys.server, serverInfo));
    expect(await within(dialog).findByText('The Bridge is offline')).toBeInTheDocument();
    expect(screen.getByRole('dialog', { name: 'Generate characters and recaps' })).toBe(dialog);
    // What is queued waits for it.
    await user.click(within(dialog).getByRole('button', { name: 'Generate' }));
    await waitFor(() => expect(queued(calls)).toHaveLength(1));
  });

  it("words a book that isn't indexed any more", async () => {
    const user = userEvent.setup();
    mockFetch(
      routes({
        'GET /admin/bridge/estimate': (req) =>
          req.query.get('brief') === '1'
            ? { body: estimate() }
            : { status: 404, body: { error: 'no book', code: 'book_not_found' } },
      }),
    );
    renderApp(URL);
    await user.click(await screen.findByRole('button', { name: 'Generate characters and recaps' }));
    const dialog = await screen.findByRole('dialog', { name: 'Generate characters and recaps' });
    expect(
      await within(dialog).findByText(
        "That book isn't in the library any more. It may have moved or been removed.",
      ),
    ).toBeInTheDocument();
  });

  it('shows a running job live: stage, count, ETA, cost, and Cancel', async () => {
    mockFetch(
      routes({
        'GET /admin/bridge/jobs': {
          body: {
            jobs: [
              job({
                progress: {
                  step: 'asr',
                  stage: 'asr',
                  // The Bridge's own English wording of the stage: not shown.
                  message: 'Transcribing (12 of 40)',
                  done: 12,
                  total: 40,
                  eta_seconds: 5400,
                  cost_usd: 3.42,
                },
              }),
            ],
          },
        },
      }),
    );
    renderApp(URL);
    const line = await screen.findByText('Transcribing');
    expect(line.closest('p')).toHaveTextContent(
      'Transcribing · 12 of 40 · about 1h 30m left · $3.42 so far',
    );
    expect(screen.queryByText('Transcribing (12 of 40)')).toBeNull();
    expect(
      screen.getByRole('button', { name: 'Cancel generating characters and recaps' }),
    ).toBeInTheDocument();
    // No second job while one is open.
    expect(screen.queryByRole('button', { name: 'Generate characters and recaps' })).toBeNull();
  });

  it("shows the book's chapter detection instead of Generate while it runs, and offers Generate once it is parked", async () => {
    let state: BridgeJob['state'] = 'running';
    const detect = () =>
      job({ id: 44, kind: 'chapters.detect', params: {}, state, progress: { stage: 'asr' } });
    mockFetch(
      routes({
        'GET /admin/bridge/jobs': () => ({ body: { jobs: [detect()] } }),
        // The estimate names the detect job while it refuses a generate job.
        'GET /admin/bridge/estimate': () => ({
          body: estimate({ open_job: state === 'running' ? detect() : undefined }),
        }),
      }),
    );
    const { queryClient } = renderApp(URL);
    expect(
      await screen.findByText(
        'The book’s chapters are being found. Generate once that has finished: it reuses the transcription.',
      ),
    ).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Generate characters and recaps' })).toBeNull();
    // Parked (no chapters heard), it gives way: a generate job cancels it.
    state = 'needs_attention';
    await act(() => queryClient.invalidateQueries());
    expect(
      await screen.findByRole('button', { name: 'Generate characters and recaps' }),
    ).toBeInTheDocument();
    expect(screen.queryByText(/chapters are being found/)).toBeNull();
  });

  it('says in the Chapters card why a parked detection waits, with a link into the Bridge (BRIDGE-10)', async () => {
    mockFetch(
      routes({
        'GET /admin/bridge': {
          body: {
            paired: true,
            online: true,
            kinds: [],
            features: [],
            libraries: [],
            workers: [],
            ui_url: 'http://192.168.1.20:8090/',
          },
        },
        'GET /admin/bridge/jobs': {
          body: {
            jobs: [
              job({
                id: 44,
                kind: 'chapters.detect',
                params: {},
                state: 'needs_attention',
                progress: { stage: 'asr', park: { code: 'asr_worker_waiting' } },
              }),
            ],
          },
        },
      }),
    );
    renderApp(URL);
    const card = (await screen.findByRole('heading', { name: 'Chapters' })).closest('section')!;
    expect(
      await within(card).findByText(
        'Waiting for an ASR worker. The job carries on once one connects.',
      ),
    ).toBeInTheDocument();
    expect(within(card).getByText('Chapter detection')).toBeInTheDocument();
    expect(await within(card).findByRole('link', { name: /Open in the Bridge/ })).toHaveAttribute(
      'href',
      'http://192.168.1.20:8090/#/jobs/44',
    );
  });

  it('shows a parked job with its reason, hint, and a link into the Bridge', async () => {
    const status: Partial<BridgeStatus> = {
      paired: true,
      online: true,
      kinds: [],
      features: [],
      libraries: [],
      workers: [],
      pairing: null,
      paired_by: null,
      ui_url: 'http://192.168.1.20:8090/',
    };
    mockFetch(
      routes({
        'GET /admin/bridge': { body: status },
        'GET /admin/bridge/jobs': {
          body: {
            jobs: [
              job({
                state: 'needs_attention',
                error: 'parked',
                progress: {
                  step: 'fact_pass',
                  park: { code: 'budget_exceeded', hint: 'Raise agent.book_budget_usd' },
                },
              }),
            ],
          },
        },
      }),
    );
    renderApp(URL);
    expect(await screen.findByText('The job reached its spending limit.')).toBeInTheDocument();
    expect(screen.getByText('Raise agent.book_budget_usd')).toBeInTheDocument();
    expect(await screen.findByRole('link', { name: 'Open in the Bridge' })).toHaveAttribute(
      'href',
      'http://192.168.1.20:8090/#/jobs/31',
    );
  });

  it("says the Bridge is retrying once a park's retry time has passed, and words a refused credential", async () => {
    mockFetch(
      routes({
        'GET /admin/bridge/jobs': {
          body: {
            jobs: [
              job({
                state: 'needs_attention',
                progress: {
                  step: 'fact_pass',
                  park: { code: 'agent_credential_refused', retry_at: '2026-01-01T00:00:00Z' },
                },
              }),
            ],
          },
        },
      }),
    );
    renderApp(URL);
    expect(
      await screen.findByText(
        "The agent's credential was refused. Replace it on the Bridge's Accounts tab, or in the agent container if it has one of its own, which it uses first; the job then carries on by itself.",
      ),
    ).toBeInTheDocument();
    expect(screen.getByText('Trying again now.')).toBeInTheDocument();
    expect(screen.queryByText(/Tries again/)).toBeNull();
  });

  it("ends a park's retry time with one full stop, not two (server#218)", async () => {
    const soon = new Date(Date.now() + 29.2 * 60_000).toISOString();
    mockFetch(
      routes({
        'GET /admin/bridge/jobs': {
          body: {
            jobs: [
              job({
                state: 'needs_attention',
                progress: { park: { code: 'agent_rate_limited', retry_at: soon } },
              }),
            ],
          },
        },
      }),
    );
    renderApp(URL);
    expect((await screen.findAllByText('Tries again in 29 min.'))[0]).toBeInTheDocument();
  });

  it('heads a share the server could not confirm with its own sentence, not as waiting for the admin', async () => {
    const soon = new Date(Date.now() + 60_000).toISOString();
    mockFetch(
      routes({
        'GET /admin/bridge/jobs': {
          body: {
            jobs: [
              job({
                state: 'needs_attention',
                progress: {
                  step: 'contributing',
                  park: { code: 'share_unconfirmed', retry_at: soon },
                },
              }),
            ],
          },
        },
      }),
    );
    renderApp(URL);
    expect(
      await screen.findByText(
        'Waiting to confirm this book is still to be shared. Nothing more is shared until then. The job carries on by itself once it can.',
      ),
    ).toBeInTheDocument();
    expect(screen.queryByText(/waiting for you/)).toBeNull();
  });

  it('says what a finished job made', async () => {
    mockFetch(
      routes({
        'GET /admin/bridge/jobs': {
          body: {
            jobs: [
              job({
                state: 'done',
                finished_at: '2026-10-15T14:00:00Z',
                result: { characters: 41, recaps: 38, cost_usd: 12.5 },
              }),
            ],
          },
        },
        'GET /admin/bridge/estimate': {
          body: estimate({
            has: {
              community: { characters: false, recaps: false, description: false },
              local: { characters: true, recaps: true, description: false },
            },
          }),
        },
      }),
    );
    renderApp(URL);
    expect(
      await screen.findByText(/41 characters and 38 recaps · cost \$12\.50/),
    ).toBeInTheDocument();
    expect(await screen.findByRole('button', { name: 'Regenerate' })).toBeInTheDocument();
  });
});

describe('the Bridge page', () => {
  it('shows why a generate job was cancelled', async () => {
    mockFetch(
      signedInRoutes({
        'GET /admin/bridge': {
          body: {
            paired: true,
            paired_by: null,
            pairing: null,
            online: true,
            kinds: [],
            features: [],
            libraries: [],
            workers: [],
          },
        },
        'GET /admin/bridge/jobs': {
          body: {
            jobs: [
              job({
                state: 'cancelled',
                cancel_requested: true,
                error: 'the book moved onto another job of this kind',
                error_code: 'server_cancelled',
              }),
            ],
          },
        },
      }),
    );
    renderApp('/server?topic=bridge');
    const jobs = await screen.findByRole('list', { name: 'Jobs' });
    expect(
      within(jobs).getByText('The book moved onto another job of this kind.'),
    ).toBeInTheDocument();
  });

  it("words an admin's cancel, with and without a park, never the raw error (BRIDGE-02)", async () => {
    const supervisor =
      'supervisor: parked book requires a bounded recovery plan: park code chapters_not_detected';
    mockFetch(
      signedInRoutes({
        'GET /admin/bridge': {
          body: {
            paired: true,
            paired_by: null,
            pairing: null,
            online: true,
            kinds: [],
            features: [],
            libraries: [],
            workers: [],
          },
        },
        'GET /admin/bridge/jobs': {
          body: {
            jobs: [
              // Cancelled while parked: the park's wording, as the parked row read.
              job({
                id: 11,
                kind: 'chapters.detect',
                state: 'cancelled',
                cancel_requested: true,
                error: supervisor,
                progress: { stage: 'markers', park: { code: 'chapters_not_detected' } },
              }),
              // A park with the Bridge's own hint keeps that hint.
              job({
                id: 12,
                state: 'cancelled',
                cancel_requested: true,
                error: 'supervisor: escalated',
                progress: { park: { code: 'supervisor_escalated', hint: 'Check the transcript.' } },
              }),
              // No park (cancelled while it ran), another kind: only who cancelled it.
              job({
                id: 13,
                kind: 'bridge.verify',
                path: null,
                state: 'cancelled',
                cancel_requested: true,
                error: 'supervisor: stopped mid-run',
                progress: {},
              }),
            ],
          },
        },
      }),
    );
    renderApp('/server?topic=bridge');
    const jobs = await screen.findByRole('list', { name: 'Jobs' });
    const rows = within(jobs).getAllByRole('listitem');
    expect(rows).toHaveLength(3);
    for (const row of rows) {
      expect(within(row).getByText('Cancelled by an admin.')).toBeInTheDocument();
      expect(row.textContent).not.toContain('supervisor:');
    }
    expect(rows[0]).toHaveTextContent(
      "It was waiting for attention: The chapters couldn't be found in the narration.",
    );
    expect(rows[1]).toHaveTextContent(
      'It was waiting for attention: The Bridge stopped the job for a person to look at.',
    );
    expect(within(rows[1]).getByText('Check the transcript.')).toBeInTheDocument();
    expect(rows[2]).not.toHaveTextContent('It was waiting');
  });

  it('says an admin cancelled a job only when one did (BRIDGE-02)', async () => {
    const reason = 'a generate job for the book replaced it';
    mockFetch(
      signedInRoutes({
        'GET /admin/bridge': {
          body: {
            paired: true,
            paired_by: null,
            pairing: null,
            online: true,
            kinds: [],
            features: [],
            libraries: [],
            workers: [],
          },
        },
        'GET /admin/bridge/jobs': {
          body: {
            jobs: [
              // The server stopped a working job: its reason, kept through the Bridge's reports.
              job({
                id: 21,
                kind: 'bridge.verify',
                path: null,
                state: 'cancelled',
                cancel_requested: true,
                error: reason,
                error_code: 'server_cancelled',
              }),
              // The Bridge ended a parked job itself: a plain "Cancelled" and the park.
              job({
                id: 22,
                kind: 'bridge.verify',
                path: null,
                state: 'cancelled',
                cancel_requested: false,
                error: 'supervisor: gave up',
                progress: { park: { code: 'supervisor_escalated', hint: 'Check the transcript.' } },
              }),
              // Still working, asked to stop by the server: the reason, not an error.
              job({
                id: 23,
                kind: 'bridge.verify',
                path: null,
                state: 'running',
                cancel_requested: true,
                error: reason,
                error_code: 'server_cancelled',
              }),
            ],
          },
        },
      }),
    );
    renderApp('/server?topic=bridge');
    const jobs = await screen.findByRole('list', { name: 'Jobs' });
    const rows = within(jobs).getAllByRole('listitem');
    expect(rows).toHaveLength(3);
    for (const row of rows) {
      expect(row.textContent).not.toContain('Cancelled by an admin.');
      expect(row.textContent).not.toContain('supervisor:');
    }
    const shown = 'A generate job for the book replaced it.';
    expect(within(rows[0]).getByText(shown)).toBeInTheDocument();
    expect(within(rows[1]).getByText('Cancelled.')).toBeInTheDocument();
    expect(rows[1]).toHaveTextContent(
      'It was waiting for attention: The Bridge stopped the job for a person to look at.',
    );
    expect(within(rows[2]).getByText(shown)).not.toHaveClass('text-destructive');
  });

  it('words a chapter detection job: its stage, what it found, and why it stopped', async () => {
    mockFetch(
      signedInRoutes({
        'GET /admin/bridge': {
          body: {
            paired: true,
            paired_by: null,
            pairing: null,
            online: true,
            kinds: ['chapters.detect'],
            features: ['chapters'],
            libraries: [],
            workers: [],
          },
        },
        'GET /admin/bridge/jobs': {
          body: {
            jobs: [
              job({ id: 41, kind: 'chapters.detect', progress: { stage: 'chapter_detecting' } }),
              job({
                id: 42,
                kind: 'chapters.detect',
                state: 'done',
                finished_at: '2026-10-15T14:00:00Z',
                result: { chapters: 24, files: ['x'], source: 'audio' },
              }),
              job({
                id: 43,
                kind: 'chapters.detect',
                state: 'needs_attention',
                progress: { park: { code: 'chapters_not_detected' } },
              }),
            ],
          },
        },
      }),
    );
    renderApp('/server?topic=bridge');
    const jobs = await screen.findByRole('list', { name: 'Jobs' });
    expect(within(jobs).getAllByText('Chapters')).toHaveLength(3);
    expect(within(jobs).getByText('Finding the chapters in the narration')).toBeInTheDocument();
    expect(within(jobs).getByText(/^24 chapters found/)).toBeInTheDocument();
    expect(
      within(jobs).getByText(/^The chapters couldn't be found in the narration\./),
    ).toBeInTheDocument();
  });

  it('words a generate job: its book, its park, and a link into the Bridge; and the estimates', async () => {
    const status: BridgeStatus = {
      paired: true,
      paired_at: '2026-10-15T09:00:00Z',
      paired_by: { id: 1, username: 'chris' },
      pairing: null,
      online: true,
      heartbeat_at: new Date().toISOString(),
      version: '0.2.0',
      kinds: ['bridge.verify', 'sidecars.generate'],
      features: ['bridge', 'sidecars'],
      libraries: [{ id: 1, name: 'Fiction', root: '/books/fiction', mapping: null }],
      workers: [],
      ui_url: 'http://192.168.1.20:8090/',
      estimates: {
        sidecars: {
          asr_seconds_per_audio_hour: 900,
          agent_usd_per_audio_hour: 1.6,
          agent_usd_per_ebook: null,
          samples: 12,
          agent_backend: 'claude',
          agent_ready: true,
          subscription: true,
          monthly_budget_usd: 100,
          month_spent_usd: 12.3,
        },
      },
    };
    mockFetch(
      signedInRoutes({
        'GET /admin/bridge': { body: status },
        'GET /admin/bridge/jobs': {
          body: {
            jobs: [
              job({
                state: 'needs_attention',
                progress: { step: 'fact_pass', park: { code: 'core_needed' } },
              }),
            ],
          },
        },
      }),
    );
    renderApp('/server?topic=bridge');
    const jobs = await screen.findByRole('list', { name: 'Jobs' });
    expect(within(jobs).getByText('Characters and recaps')).toBeInTheDocument();
    expect(within(jobs).getByRole('link', { name: BOOK_PATH })).toHaveAttribute(
      'href',
      `/admin/library/book?library=1&path=${encodeURIComponent(BOOK_PATH).replace(/%20/g, '+')}`,
    );
    expect(
      within(jobs).getByText(
        'The community has no entry for this book yet. Add one on the Bridge to contribute.',
      ),
    ).toBeInTheDocument();
    expect(within(jobs).getByRole('link', { name: 'Open in the Bridge' })).toHaveAttribute(
      'href',
      'http://192.168.1.20:8090/#/jobs/31',
    );
    expect(screen.getByText('$12.30 of $100')).toBeInTheDocument();
    expect(screen.getByText('Subscription')).toBeInTheDocument();
    expect(screen.getByText('12 finished books')).toBeInTheDocument();
    expect(screen.getByText('claude')).toBeInTheDocument();
  });
});
