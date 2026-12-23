import { act, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { keys } from '@/api/hooks';
import { setToken } from '@/api/token';
import type { PersonProfile } from '@/api/types';
import { mockFetch, type MockReply, type MockRoute } from '@/test/fetch-mock';
import { serverInfo } from '@/test/fixtures';
import {
  authors,
  books,
  facets,
  narrators,
  portraitImage,
  portraitSrc,
} from '@/test/library-fixtures';
import { renderApp } from '@/test/render-app';
import { signedInRoutes } from '@/test/routes';
import { HOLD_LIST_MS } from './use-person-about';

// The header over the Books list filtered to one author or narrator: what it
// shows in each state, when it is asked for, and the books waiting for it.

const wells: PersonProfile = {
  person_id: 'p-wells',
  name: 'Martha Wells',
  role: 'author',
  description: 'Martha Wells writes the <b>Murderbot</b> books. She lives in Texas.',
  portraits: { painted: 'aaaa0001' },
};
const free: PersonProfile = {
  person_id: 'p-free',
  name: 'Kevin R. Free',
  role: 'narrator',
  description: 'Kevin R. Free is an actor.',
};
const notFound: MockReply = { status: 404, body: { error: 'no such person' } };
const PORTRAIT = portraitSrc('painted');

const withCapabilities = (over: Partial<typeof serverInfo.capabilities>) => ({
  ...serverInfo,
  capabilities: { ...serverInfo.capabilities, ...over },
});
const on = withCapabilities({ person_portraits: true, person_descriptions: true });

function routes(profile: MockRoute, over: Record<string, MockRoute> = {}) {
  return signedInRoutes({
    'GET /server': { body: on },
    'GET /admin/books': { body: { books } },
    'GET /admin/books/facets': { body: facets({ total: books.length }) },
    'GET /admin/authors': { body: authors },
    'GET /admin/narrators': { body: narrators },
    'GET /people/portraits': {
      body: { people: [{ ...wells, description: undefined }] },
    },
    'GET /people/profile': profile,
    'GET /meta/portrait': portraitImage,
    ...over,
  });
}

const header = (name: string) => screen.queryByRole('region', { name });
const list = () => screen.queryByRole('list', { name: 'All books' });
const WELLS = '/library?author=Martha%20Wells';
const FREE = '/library?narrator=Kevin%20R.%20Free';

/** A profile that answers when told to. */
function later() {
  let answer!: (r: MockReply) => void;
  const reply = new Promise<MockReply>((resolve) => (answer = resolve));
  return { route: () => reply, answer };
}

beforeEach(() => setToken('stored'));
afterEach(() => vi.useRealTimers());

describe('person header', () => {
  it('shows an author with their portrait, name, role and description as plain text', async () => {
    const calls = mockFetch(routes({ body: wells }));
    renderApp(WELLS);
    const region = await screen.findByRole('region', { name: 'Martha Wells' });
    expect(within(region).getByRole('heading', { name: 'Martha Wells' })).toBeInTheDocument();
    expect(within(region).getByText('Author')).toBeInTheDocument();
    const text = within(region).getByText(/writes the <b>Murderbot<\/b> books\./);
    expect(text.textContent).toBe(wells.description);
    expect(text.querySelector('b')).toBeNull();
    await waitFor(() =>
      expect(within(region).getByRole('presentation')).toHaveAttribute('src', PORTRAIT),
    );
    const asked = calls.filter((c) => c.path === '/people/profile');
    expect(asked).toHaveLength(1);
    expect(Object.fromEntries(asked[0].query)).toEqual({ name: 'Martha Wells', role: 'author' });
    // The profile carries the portraits: the whole list of them isn't asked for.
    expect(calls.some((c) => c.path === '/people/portraits')).toBe(false);
  });

  it('shows a narrator with no portrait over the mic', async () => {
    const calls = mockFetch(routes({ body: free }));
    renderApp(FREE);
    const region = await screen.findByRole('region', { name: 'Kevin R. Free' });
    expect(within(region).getByText('Narrator')).toBeInTheDocument();
    expect(within(region).getByText('Kevin R. Free is an actor.')).toBeInTheDocument();
    expect(within(region).queryByRole('presentation')).toBeNull();
    expect(calls.find((c) => c.path === '/people/profile')?.query.get('role')).toBe('narrator');
  });

  it('shows the portrait and name alone without a description', async () => {
    mockFetch(routes({ body: { ...wells, description: undefined } }));
    renderApp(WELLS);
    const region = await screen.findByRole('region', { name: 'Martha Wells' });
    expect(await within(region).findByRole('presentation')).toHaveAttribute('src', PORTRAIT);
    expect(region).toHaveTextContent(/^MWMartha WellsAuthor$/);
  });

  it('leaves the list as it was for a person with neither', async () => {
    const calls = mockFetch(routes(notFound));
    renderApp(WELLS);
    await waitFor(() => expect(list()).toBeInTheDocument());
    expect(calls.some((c) => c.path === '/people/profile')).toBe(true);
    expect(header('Martha Wells')).toBeNull();
  });

  it('asks for nobody while browsing, or with an author and a narrator filter', async () => {
    const calls = mockFetch(routes({ body: wells }));
    const { router } = renderApp('/library');
    await waitFor(() => expect(list()).toBeInTheDocument());
    await act(() =>
      router.navigate({
        to: '/library',
        search: { author: 'Martha Wells', narrator: 'Kevin R. Free' },
      } as never),
    );
    expect(await screen.findByText('Narrator: Kevin R. Free')).toBeInTheDocument();
    await waitFor(() => expect(list()).toBeInTheDocument());
    expect(header('Martha Wells')).toBeNull();
    expect(calls.some((c) => c.path === '/people/profile')).toBe(false);
  });

  it('goes with the filter', async () => {
    mockFetch(routes({ body: wells }));
    renderApp(WELLS);
    await screen.findByRole('region', { name: 'Martha Wells' });
    await userEvent
      .setup()
      .click(screen.getByRole('button', { name: 'Remove Author: Martha Wells' }));
    await waitFor(() => expect(header('Martha Wells')).toBeNull());
  });

  it('follows a quick change of person, whichever answer comes first', async () => {
    const asked = { author: later(), narrator: later() };
    const calls = mockFetch(
      routes((req) => asked[req.query.get('role') as 'author' | 'narrator'].route()),
    );
    const { router } = renderApp(WELLS);
    const askedFor = (n: number) =>
      waitFor(() => expect(calls.filter((c) => c.path === '/people/profile')).toHaveLength(n));
    const filter = (search: object) =>
      act(() => router.navigate({ to: '/library', search } as never));
    await askedFor(1);
    await filter({ narrator: 'Kevin R. Free' });
    await askedFor(2);
    // The answer for the person left behind shows nothing over the next one's books.
    await act(async () => asked.author.answer({ body: wells }));
    expect(screen.queryByText(/Murderbot/)).toBeNull();
    expect(header('Martha Wells')).toBeNull();
    expect(header('Kevin R. Free')).toBeNull();
    await act(async () => asked.narrator.answer({ body: free }));
    let region = await screen.findByRole('region', { name: 'Kevin R. Free' });
    expect(within(region).getByText('Kevin R. Free is an actor.')).toBeInTheDocument();
    expect(within(region).queryByRole('presentation')).toBeNull();
    // Back again: theirs is held, and nothing of the narrator's stays.
    await filter({ author: 'Martha Wells' });
    region = await screen.findByRole('region', { name: 'Martha Wells' });
    expect(within(region).getByText(/Murderbot/)).toBeInTheDocument();
    expect(await within(region).findByRole('presentation')).toHaveAttribute('src', PORTRAIT);
    expect(screen.queryByText('Kevin R. Free is an actor.')).toBeNull();
    await askedFor(2);
  });

  it('asks for nothing while the server offers no descriptions', async () => {
    const calls = mockFetch(
      routes({ body: wells }, { 'GET /server': { body: withCapabilities({}) } }),
    );
    renderApp(WELLS);
    await waitFor(() => expect(list()).toBeInTheDocument());
    expect(header('Martha Wells')).toBeNull();
    expect(calls.some((c) => c.path.startsWith('/people/'))).toBe(false);
  });

  it('goes once the server stops offering descriptions', async () => {
    mockFetch(routes({ body: wells }));
    const { queryClient } = renderApp(WELLS);
    await screen.findByRole('region', { name: 'Martha Wells' });
    act(() => queryClient.setQueryData(keys.server, serverInfo));
    await waitFor(() => expect(header('Martha Wells')).toBeNull());
    expect(list()).toBeInTheDocument();
  });

  it('opens from an author tile with the portrait at once, and keeps it if the profile fails', async () => {
    const profile = later();
    mockFetch(routes(profile.route));
    renderApp('/library/authors');
    const grid = await screen.findByRole('list', { name: 'Authors' });
    const tile = within(grid).getByRole('link', { name: /^Martha Wells/ });
    await within(tile).findByRole('presentation');
    await userEvent.setup().click(tile);
    // Before the profile's answer: the listed portrait, and a place for the text.
    const region = await screen.findByRole('region', { name: 'Martha Wells' });
    expect(region.querySelectorAll('.skel')).toHaveLength(3);
    expect(await within(region).findByRole('presentation')).toHaveAttribute('src', PORTRAIT);
    await act(async () => profile.answer({ status: 500, body: { error: 'boom' } }));
    await waitFor(() => expect(region.querySelectorAll('.skel')).toHaveLength(0));
    expect(header('Martha Wells')).toBe(region);
    await waitFor(() => expect(list()).toBeInTheDocument());
  });
});

describe('the books under a person header', () => {
  it('wait for it, so it never pushes them down', async () => {
    const profile = later();
    mockFetch(routes(profile.route));
    const { queryClient } = renderApp(WELLS);
    await waitFor(() =>
      expect(queryClient.getQueriesData({ queryKey: keys.bookLists })[0]?.[1]).toBeDefined(),
    );
    expect(list()).toBeNull();
    await act(async () => profile.answer({ body: wells }));
    await waitFor(() => expect(list()).toBeInTheDocument());
    expect(header('Martha Wells')).toBeInTheDocument();
  });

  it('stay while a profile that failed is asked for again', async () => {
    const again = later();
    let asked = 0;
    mockFetch(
      routes(() => (++asked === 1 ? { status: 500, body: { error: 'boom' } } : again.route())),
    );
    const { queryClient } = renderApp(WELLS);
    await waitFor(() => expect(list()).toBeInTheDocument());
    const shown = list();
    // A focus, or a book edit anywhere, asks again.
    act(() => void queryClient.invalidateQueries({ queryKey: keys.books }));
    await waitFor(() => expect(asked).toBe(2));
    expect(list()).toBe(shown);
    await act(async () => again.answer({ body: wells }));
    await waitFor(() => expect(header('Martha Wells')).toBeInTheDocument());
    expect(list()).toBe(shown);
  });

  it('show anyway once it takes too long', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const profile = later();
    mockFetch(routes(profile.route));
    const { queryClient } = renderApp(WELLS);
    await waitFor(() =>
      expect(queryClient.getQueriesData({ queryKey: keys.bookLists })[0]?.[1]).toBeDefined(),
    );
    await act(() => vi.advanceTimersByTimeAsync(HOLD_LIST_MS));
    await waitFor(() => expect(list()).toBeInTheDocument());
    expect(header('Martha Wells')).toBeNull();
    // A late answer still shows.
    await act(async () => profile.answer({ body: wells }));
    await waitFor(() => expect(header('Martha Wells')).toBeInTheDocument());
  });
});
