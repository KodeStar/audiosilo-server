import { act, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { keys } from '@/api/hooks';
import { setToken } from '@/api/token';
import type { PersonPortraits } from '@/api/types';
import { mockFetch, type MockRequest, type MockRoute } from '@/test/fetch-mock';
import { serverInfo } from '@/test/fixtures';
import { authors, narrators } from '@/test/library-fixtures';
import { renderApp } from '@/test/render-app';
import { signedInRoutes } from '@/test/routes';

const people: PersonPortraits[] = [
  {
    name: 'Martha Wells',
    role: 'author',
    person_id: 'p-wells',
    portraits: { painted: 'aaaa0001', engraved: 'aaaa0002', flat: 'aaaa0003' },
  },
  // A narrator's portrait only: never on the author of the same name.
  {
    name: 'Brandon Sanderson',
    role: 'narrator',
    person_id: 'p-sanderson',
    portraits: { painted: 'bbbb0001' },
  },
  { name: 'Kevin R. Free', role: 'narrator', person_id: 'p-free', portraits: { flat: 'cccc0001' } },
];

const portraitsOn = {
  body: { ...serverInfo, capabilities: { ...serverInfo.capabilities, person_portraits: true } },
};

/** An image whose bytes name its style, so the data: URL says which one showed. */
function image(req: MockRequest) {
  return {
    raw: new TextEncoder().encode(req.query.get('style') ?? ''),
    headers: { 'Content-Type': 'image/jpeg' },
  };
}
const shown = (style: string) => `data:image/jpeg;base64,${btoa(style)}`;

function routes(over: Record<string, MockRoute> = {}) {
  return signedInRoutes({
    'GET /server': portraitsOn,
    'GET /admin/authors': { body: authors },
    'GET /admin/narrators': { body: narrators },
    'GET /people/portraits': { body: { people } },
    'GET /meta/portrait': image,
    ...over,
  });
}

const tile = (grid: HTMLElement, name: RegExp) => within(grid).getByRole('link', { name });
const portraitOf = (el: HTMLElement) => within(el).queryByRole('presentation');

beforeEach(() => setToken('stored'));

describe('person portraits', () => {
  it('shows an author their portrait by name and role, painted first, with the session header', async () => {
    const calls = mockFetch(routes());
    renderApp('/library/authors');
    const grid = await screen.findByRole('list', { name: 'Authors' });
    const wells = tile(grid, /^Martha Wells/);
    await waitFor(() => expect(portraitOf(wells)).toHaveAttribute('src', shown('painted')));
    const req = calls.find((c) => c.path === '/meta/portrait');
    expect(Object.fromEntries(req?.query ?? [])).toEqual({
      person: 'p-wells',
      style: 'painted',
      size: '160', // a 148px circle at one device pixel per CSS pixel
      v: 'aaaa0001',
    });
    expect(req?.headers.Authorization).toBe('Bearer stored');
    // The others keep their monograms: none, and a narrator-only portrait.
    expect(portraitOf(tile(grid, /^Brandon Sanderson/))).toBeNull();
    expect(portraitOf(tile(grid, /^Adrian Tchaikovsky/))).toBeNull();
    expect(calls.filter((c) => c.path === '/people/portraits')).toHaveLength(1);
  });

  it('shows a narrator their portrait on the narrator card', async () => {
    mockFetch(routes());
    renderApp('/library/narrators');
    const grid = await screen.findByRole('list', { name: 'Narrators' });
    const free = tile(grid, /^Kevin R\. Free/);
    await waitFor(() => expect(portraitOf(free)).toHaveAttribute('src', shown('flat')));
    expect(portraitOf(tile(grid, /^Mel Hudson/))).toBeNull();
  });

  it('moves to the next style when the server cannot fetch one', async () => {
    const calls = mockFetch(
      routes({
        'GET /meta/portrait': (req) =>
          req.query.get('style') === 'painted'
            ? { status: 502, body: { code: 'cover_unavailable', error: 'unavailable' } }
            : image(req),
      }),
    );
    renderApp('/library/authors');
    const wells = tile(await screen.findByRole('list', { name: 'Authors' }), /^Martha Wells/);
    await waitFor(() => expect(portraitOf(wells)).toHaveAttribute('src', shown('engraved')));
    expect(
      calls.filter((c) => c.path === '/meta/portrait').map((c) => c.query.get('style')),
    ).toEqual(['painted', 'engraved']);
  });

  it('moves past an image that fails to load, and keeps the monogram after the last', async () => {
    mockFetch(routes());
    renderApp('/library/authors');
    const wells = tile(await screen.findByRole('list', { name: 'Authors' }), /^Martha Wells/);
    for (const style of ['painted', 'engraved', 'flat']) {
      await waitFor(() => expect(portraitOf(wells)).toHaveAttribute('src', shown(style)));
      fireEvent.error(portraitOf(wells)!);
    }
    await waitFor(() => expect(portraitOf(wells)).toBeNull());
    expect(within(wells).getByText('MW')).toBeInTheDocument();
  });

  it('drops the portraits and asks for no more once the server stops offering them', async () => {
    const calls = mockFetch(routes());
    const { queryClient } = renderApp('/library/authors');
    const wells = tile(await screen.findByRole('list', { name: 'Authors' }), /^Martha Wells/);
    await waitFor(() => expect(portraitOf(wells)).toHaveAttribute('src', shown('painted')));
    const asked = calls.filter((c) => c.path === '/meta/portrait').length;
    // Metadata switched off: the index already held must not be used.
    act(() => queryClient.setQueryData(keys.server, serverInfo));
    await waitFor(() => expect(portraitOf(wells)).toBeNull());
    expect(within(wells).getByText('MW')).toBeInTheDocument();
    expect(calls.filter((c) => c.path === '/meta/portrait')).toHaveLength(asked);
  });

  it('asks for nothing while the server offers no portraits', async () => {
    const calls = mockFetch(routes({ 'GET /server': { body: serverInfo } }));
    const { queryClient } = renderApp('/library/authors');
    const grid = await screen.findByRole('list', { name: 'Authors' });
    // Once the server's answer is in, a portraits request would be out.
    await waitFor(() => expect(queryClient.getQueryData(keys.server)).toBeDefined());
    expect(portraitOf(tile(grid, /^Martha Wells/))).toBeNull();
    expect(calls.some((c) => c.path === '/people/portraits' || c.path === '/meta/portrait')).toBe(
      false,
    );
  });
});
