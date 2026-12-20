import { act, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { focusManager } from '@tanstack/react-query';
import { keys } from '@/api/hooks';
import { setToken } from '@/api/token';
import type {
  AdminBookDetail,
  BookEditRequest,
  BookMatch,
  BookMatchProposal,
  MatchCandidate,
  PairToken,
} from '@/api/types';
import { mockFetch, type MockReply, type MockRequest, type MockRoute } from '@/test/fetch-mock';
import { serverInfo } from '@/test/fixtures';
import { stubExecCommand, unstubExecCommand } from '@/test/clipboard';
import { adminBook, bookDetail } from '@/test/library-fixtures';
import { renderApp } from '@/test/render-app';
import { signedInRoutes } from '@/test/routes';

const BOOK_PATH = 'Brandon Sanderson/The Stormlight Archive/01 - The Way of Kings';
const URL = `/library/book?library=1&path=${encodeURIComponent(BOOK_PATH)}`;

/** A detail with some fields changed (the PATCH answer). */
function withFields(base: AdminBookDetail, set: Partial<Record<string, string>>): AdminBookDetail {
  const next = structuredClone(base);
  for (const [f, v] of Object.entries(set)) {
    const field = next.fields[f as keyof typeof next.fields];
    field.value = v ?? '';
    field.source = 'edited';
    field.locked = true;
    if (f === 'title') next.book.title = v ?? '';
  }
  return next;
}

function routes(detail: AdminBookDetail, over: Record<string, MockRoute> = {}) {
  return signedInRoutes({
    'GET /admin/libraries/1/book': { body: detail },
    'PATCH /admin/libraries/1/book': (req) => ({
      body: withFields(detail, (req.body as BookEditRequest).set ?? {}),
    }),
    ...over,
  });
}

/** A link's path and search params. */
function linkTarget(link: HTMLElement) {
  const url = new window.URL(link.getAttribute('href') ?? '', 'http://admin.test');
  return [url.pathname, Object.fromEntries(url.searchParams)];
}

const patches = (calls: MockRequest[]) =>
  calls.filter((c) => c.method === 'PATCH' && c.path === '/admin/libraries/1/book');

const row = (name: string) => screen.getByRole('group', { name });

beforeEach(() => setToken('stored'));
afterEach(() => vi.unstubAllGlobals());

describe('book page', () => {
  it('refreshes Health when an explicit re-read records a problem and returns 503', async () => {
    const calls = mockFetch(
      routes(bookDetail(), {
        'POST /admin/libraries/1/book/rescan': {
          status: 503,
          body: { code: 'share_not_answering', error: 'share unavailable' },
        },
      }),
    );
    const { queryClient } = renderApp(URL);
    queryClient.setQueryData(keys.bookList({ issue: 'scan_error' }), { pages: [] });
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'More book actions' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Read the files again' }));
    await screen.findByText("Couldn't read the files");
    expect(calls.find((r) => r.path.endsWith('/book/rescan'))?.query.get('path')).toBe(BOOK_PATH);
    expect(queryClient.getQueryState(keys.bookList({ issue: 'scan_error' }))?.isInvalidated).toBe(
      true,
    );
  });

  it('says a re-read still going goes on, and leaves the page as it is (server#224)', async () => {
    mockFetch(
      routes(bookDetail(), {
        'POST /admin/libraries/1/book/rescan': { status: 202, body: { still_reading: true } },
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'More book actions' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Read the files again' }));
    expect(
      await screen.findByText(
        'Still reading “The Way of Kings”. The server goes on, and the book shows the result once its files are read.',
      ),
    ).toBeInTheDocument();
    expect(screen.queryByText("Read the book's files again")).toBeNull();
    expect(screen.getByRole('heading', { level: 1, name: 'The Way of Kings' })).toBeInTheDocument();
  });

  it('leaves a credit naming nobody out of the byline', async () => {
    const detail = bookDetail();
    detail.book = { ...detail.book, narrator: ',', narrators: [] };
    mockFetch(routes(detail));
    renderApp(URL);
    expect(
      await screen.findByRole('heading', { level: 1, name: 'The Way of Kings' }),
    ).toBeInTheDocument();
    expect(
      screen.getByRole('link', { name: 'The Stormlight Archive' }).closest('p'),
    ).toHaveTextContent(/^by Brandon Sanderson · book 1 in The Stormlight Archive$/);
  });

  it("shows the book's ebook in Files and as a hero chip", async () => {
    const detail = bookDetail();
    detail.book = {
      ...detail.book,
      ebook: { path: `${detail.book.path}/The Way of Kings.epub`, size: 2_400_000 },
    };
    mockFetch(routes(detail));
    renderApp(URL);
    const line = await screen.findByRole('group', { name: 'Ebook' });
    expect(line).toHaveTextContent('The Way of Kings.epub');
    expect(line).toHaveTextContent(/2\.4 MB/);
    expect(screen.getByRole('heading', { level: 1 }).parentElement).toHaveTextContent('Ebook');
  });

  it('shows no ebook line or chip for a book without one', async () => {
    mockFetch(routes(bookDetail()));
    renderApp(URL);
    await screen.findByRole('heading', { level: 1, name: 'The Way of Kings' });
    expect(screen.queryByRole('group', { name: 'Ebook' })).not.toBeInTheDocument();
    expect(screen.getByRole('heading', { level: 1 }).parentElement).not.toHaveTextContent('Ebook');
  });

  it('names whole-library access only for a grant that still holds the library (server#230)', async () => {
    const detail = bookDetail();
    detail.shares = [
      { share_id: 8, name: 'Library: Fiction', path: '', whole_library_id: 1 },
      // A marked grant narrowed to a folder reads as that folder.
      { share_id: 9, name: 'Library: Fiction (9)', path: 'Brandon Sanderson', whole_library_id: 1 },
    ];
    mockFetch(routes(detail));
    renderApp(URL);
    const access = await screen.findByRole('region', { name: 'Who can see this' });
    expect(within(access).getByText('Fiction library')).toBeInTheDocument();
    expect(within(access).getAllByText('Whole-library access')).toHaveLength(1);
    expect(within(access).getByText('Library: Fiction (9)')).toBeInTheDocument();
    expect(within(access).getByText('via Brandon Sanderson')).toBeInTheDocument();
  });

  it('lists every series the book is in, each a link', async () => {
    const detail = bookDetail();
    detail.book = {
      ...detail.book,
      series_list: [
        { name: 'The Stormlight Archive', position: 1 },
        { name: 'The Cosmere', position: 0 },
      ],
    };
    mockFetch(routes(detail));
    renderApp(URL);
    const cosmere = await screen.findByRole('link', { name: 'The Cosmere' });
    expect(linkTarget(cosmere)).toEqual([
      '/admin/library',
      { library: '1', series: 'The Cosmere' },
    ]);
    expect(cosmere.closest('p')).toHaveTextContent(
      /· book 1 in The Stormlight Archive and in The Cosmere$/,
    );
  });

  it('numbers an omnibus by its range', async () => {
    const detail = bookDetail();
    detail.book = {
      ...detail.book,
      series_index_end: 3,
      series_list: [{ name: 'The Stormlight Archive', position: 1, position_end: 3 }],
    };
    mockFetch(routes(detail));
    renderApp(URL);
    expect(
      (await screen.findByRole('link', { name: 'The Stormlight Archive' })).closest('p'),
    ).toHaveTextContent(/· book 1-3 in The Stormlight Archive$/);
  });

  it('shows the book with where each value came from', async () => {
    mockFetch(routes(bookDetail()));
    renderApp(URL);
    expect(
      await screen.findByRole('heading', { level: 1, name: 'The Way of Kings' }),
    ).toBeInTheDocument();
    // The byline: each person (a co-credit's each) and the series link to their
    // books, in this library.
    const byline = (name: string) => linkTarget(screen.getByRole('link', { name }));
    expect(byline('Michael Kramer')).toEqual([
      '/admin/library',
      { library: '1', narrator: 'Michael Kramer' },
    ]);
    expect(byline('Kate Reading')).toEqual([
      '/admin/library',
      { library: '1', narrator: 'Kate Reading' },
    ]);
    expect(byline('The Stormlight Archive')).toEqual([
      '/admin/library',
      { library: '1', series: 'The Stormlight Archive' },
    ]);
    expect(
      screen.getByRole('link', { name: 'The Stormlight Archive' }).closest('p'),
    ).toHaveTextContent(
      'by Brandon Sanderson · read by Michael Kramer and Kate Reading · book 1 in The Stormlight Archive',
    );
    expect(within(row('Title')).getByText('File tag')).toBeInTheDocument();
    expect(within(row('Series')).getByText('Path')).toBeInTheDocument();
    expect(within(row('ASIN')).getByText('Community')).toBeInTheDocument();
    expect(within(row('Published')).getByText('Not set. Click to add')).toBeInTheDocument();
    // Breadcrumb, chapters, listeners, access and the disk section.
    const crumbs = screen.getByRole('navigation', { name: 'Breadcrumb' });
    expect(within(crumbs).getByText('Fiction')).toBeInTheDocument();
    expect(linkTarget(within(crumbs).getByRole('link', { name: 'Brandon Sanderson' }))).toEqual([
      '/admin/library',
      { library: '1', author: 'Brandon Sanderson' },
    ]);
    expect(screen.getByText('2 chapters across 1 file · 45h 30m')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'sam' })).toHaveAttribute(
      'href',
      '/admin/people/user/2',
    );
    expect(screen.getByText('via Brandon Sanderson')).toBeInTheDocument();
    expect(screen.getByText(`/mnt/tank/fiction/${BOOK_PATH}`)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Preview rename' })).toBeDisabled();
  });

  it('saves edits through the save bar and its diff', async () => {
    const calls = mockFetch(routes(bookDetail()));
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(
      // Named by field and value, so a list of values says which field each edits.
      await within(await screen.findByRole('group', { name: 'Title' })).findByRole('button', {
        name: 'Title The Way of Kings',
      }),
    );
    const input = within(row('Title')).getByRole('textbox', { name: 'Title' });
    await user.clear(input);
    await user.type(input, 'Kings{Enter}');
    expect(within(row('Title')).getByText('Unsaved')).toBeInTheDocument();
    // Emptying an optional field is an edit too.
    await user.click(within(row('Narrator')).getByRole('button'));
    await user.clear(within(row('Narrator')).getByRole('textbox'));
    await user.keyboard('{Enter}');

    const bar = screen.getByRole('toolbar', { name: 'Unsaved changes' });
    expect(within(bar).getByText('2 unsaved changes')).toBeInTheDocument();
    await user.click(within(bar).getByRole('button', { name: 'Review and save' }));
    const dialog = await screen.findByRole('dialog', { name: 'Save these changes?' });
    expect(within(dialog).getByText('The Way of Kings')).toBeInTheDocument();
    expect(within(dialog).getByText('Kings')).toBeInTheDocument();
    expect(patches(calls)).toHaveLength(0);
    await user.click(within(dialog).getByRole('button', { name: 'Save 2 changes' }));

    expect(await screen.findByText('Saved 2 changes to Kings')).toBeInTheDocument();
    expect(patches(calls).map((c) => c.body)).toEqual([{ set: { title: 'Kings', narrator: '' } }]);
    expect(screen.queryByRole('toolbar', { name: 'Unsaved changes' })).not.toBeInTheDocument();
    expect(within(row('Title')).getByText('Edited')).toBeInTheDocument();
  });

  it('shows making an other series the main one as a swap before saving', async () => {
    const detail = bookDetail();
    detail.fields.more_series = {
      value: '[{"name":"The Cosmere","position":3}]',
      source: 'edited',
      scanned: '',
      locked: true,
    };
    const calls = mockFetch(routes(detail));
    renderApp(URL);
    const user = userEvent.setup();
    // Opens the Series field and commits name in it.
    const setSeries = async (name: string) => {
      await user.click(
        await within(await screen.findByRole('group', { name: 'Series' })).findByRole('button'),
      );
      const input = within(row('Series')).getByRole('textbox');
      await user.clear(input);
      await user.type(input, `${name}{Enter}`);
    };
    await setSeries('The Cosmere');
    // The old main series takes its place among the others, at its number.
    expect(within(row('Other series')).getByText('The Stormlight Archive #1')).toBeInTheDocument();
    expect(within(row('Series number')).getByText('3')).toBeInTheDocument();
    expect(within(row('Other series')).getByText('Unsaved')).toBeInTheDocument();
    expect(screen.getByText('3 unsaved changes')).toBeInTheDocument();

    // Back to the old name: nothing left to save.
    await setSeries('The Stormlight Archive');
    expect(screen.queryByRole('toolbar', { name: 'Unsaved changes' })).not.toBeInTheDocument();
    expect(within(row('Other series')).getByText('The Cosmere #3')).toBeInTheDocument();

    await setSeries('The Cosmere');
    await user.click(screen.getByRole('button', { name: 'Review and save' }));
    const dialog = await screen.findByRole('dialog', { name: 'Save these changes?' });
    expect(within(dialog).getByText('The Stormlight Archive #1')).toBeInTheDocument();
    await user.click(within(dialog).getByRole('button', { name: 'Save 3 changes' }));
    await screen.findByText('Saved 3 changes to The Way of Kings');
    expect(patches(calls).map((c) => c.body)).toEqual([
      {
        set: {
          series: 'The Cosmere',
          series_index: '3',
          more_series: '[{"name":"The Stormlight Archive","position":1}]',
        },
      },
    ]);
  });

  it('says how to fix a value before saving, and maps a refusal onto its field', async () => {
    const calls = mockFetch(
      routes(bookDetail(), {
        'PATCH /admin/libraries/1/book': {
          status: 400,
          body: { error: 'isbn: checksum mismatch', code: 'invalid_override', field: 'isbn' },
        },
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(
      await within(await screen.findByRole('group', { name: 'Published' })).findByRole('button'),
    );
    await user.type(within(row('Published')).getByRole('textbox'), 'soon{Enter}');
    expect(within(row('Published')).getByRole('alert')).toHaveTextContent(
      'Use a year, like 2010, or 2010-08 or 2010-08-31.',
    );
    expect(screen.getByRole('button', { name: 'Review and save' })).toBeDisabled();

    // Fixed; the server then refuses another field.
    await user.click(within(row('Published')).getByRole('button'));
    const published = within(row('Published')).getByRole('textbox');
    await user.clear(published);
    await user.type(published, '2010{Enter}');
    await user.click(within(row('ISBN')).getByRole('button'));
    await user.type(within(row('ISBN')).getByRole('textbox'), '0765326353{Enter}');
    await user.click(screen.getByRole('button', { name: 'Review and save' }));
    await user.click(
      within(await screen.findByRole('dialog')).getByRole('button', { name: 'Save 2 changes' }),
    );
    expect(await within(row('ISBN')).findByRole('alert')).toHaveTextContent(
      'isbn: checksum mismatch',
    );
    expect(patches(calls)[0].body).toEqual({ set: { published: '2010', isbn: '0765326353' } });
    // The edits are kept, still unsaved.
    expect(screen.getByText('2 unsaved changes')).toBeInTheDocument();
  });

  it('edits tags as chips and abridged as a choice, saved as edits', async () => {
    const detail = bookDetail();
    detail.fields.tags = { value: '["Owned"]', source: 'abs', scanned: '["Owned"]', locked: false };
    const calls = mockFetch(routes(detail));
    renderApp(URL);
    const user = userEvent.setup();
    const tags = await screen.findByRole('group', { name: 'Tags' });
    expect(within(tags).getByText('Owned')).toBeInTheDocument();
    await user.click(within(tags).getByRole('button'));
    const box = within(row('Tags')).getByRole('textbox', { name: 'Tags' });
    expect(box).toHaveFocus();
    // A label already there (any case) isn't added twice; a comma ends a label.
    await user.type(box, 'owned, Favourite,');
    await user.click(within(row('Tags')).getByRole('button', { name: 'Remove Owned' }));
    await user.type(within(row('Tags')).getByRole('textbox'), '{Enter}');
    expect(within(row('Tags')).getByText('Favourite')).toBeInTheDocument();
    expect(within(row('Tags')).queryByText('Owned')).toBeNull();

    await user.selectOptions(within(row('Abridged')).getByRole('combobox'), 'Unabridged');
    await user.click(screen.getByRole('button', { name: 'Review and save' }));
    const save = await screen.findByRole('dialog');
    expect(within(save).getByText('Unabridged')).toBeInTheDocument();
    await user.click(within(save).getByRole('button', { name: 'Save 2 changes' }));
    await waitFor(() => expect(patches(calls)).toHaveLength(1));
    expect(patches(calls)[0].body).toEqual({ set: { abridged: 'false', tags: '["Favourite"]' } });
  });

  it("names the revert's source: an Audiobookshelf file, the path, else a tag", async () => {
    const detail = bookDetail();
    detail.fields.title = {
      value: 'Kings',
      source: 'edited',
      scanned: 'The Way of Kings',
      scanned_source: 'abs',
      locked: true,
    };
    detail.fields.author = {
      value: 'B. Sanderson',
      source: 'edited',
      scanned: 'Brandon Sanderson',
      scanned_source: 'path',
      locked: true,
    };
    detail.fields.narrator = {
      value: 'Someone',
      source: 'edited',
      scanned: 'Michael Kramer',
      locked: true,
    };
    // An edit over the Bridge's enrichment goes back to it, not the scan.
    detail.fields.asin = {
      value: 'B000000002',
      source: 'edited',
      scanned: '',
      enrichment: 'B000000001',
      locked: true,
    };
    mockFetch(routes(detail));
    renderApp(URL);
    expect(await screen.findByRole('button', { name: 'Revert Title' })).toHaveAccessibleDescription(
      'Audiobookshelf file: The Way of Kings',
    );
    expect(screen.getByRole('button', { name: 'Revert Author' })).toHaveAccessibleDescription(
      'Folder and file names: Brandon Sanderson',
    );
    expect(screen.getByRole('button', { name: 'Revert Narrator' })).toHaveAccessibleDescription(
      'File tag: Michael Kramer',
    );
    expect(screen.getByRole('button', { name: 'Revert ASIN' })).toHaveAccessibleDescription(
      'Community: B000000001',
    );
  });

  it('reverts a locked field to the scanned value, with an undo', async () => {
    const detail = bookDetail();
    detail.fields.title = {
      value: 'Kings',
      source: 'edited',
      scanned: 'The Way of Kings',
      locked: true,
    };
    const reverted = structuredClone(detail);
    reverted.fields.title = {
      ...detail.fields.title,
      value: 'The Way of Kings',
      source: 'tag',
      locked: false,
    };
    let saved = detail;
    const calls = mockFetch(
      routes(detail, {
        'GET /admin/libraries/1/book': () => ({ body: saved }),
        'PATCH /admin/libraries/1/book': (req) => ({
          body: (saved = (req.body as BookEditRequest).revert ? reverted : detail),
        }),
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    const revert = await screen.findByRole('button', { name: 'Revert Title' });
    expect(revert).toHaveAccessibleDescription('File tag: The Way of Kings');
    await user.click(revert);
    expect(await screen.findByText('Title reverted')).toBeInTheDocument();
    expect(
      screen.getByText('Now “The Way of Kings”, no longer locked against rescans.'),
    ).toBeInTheDocument();
    await waitFor(() => expect(within(row('Title')).getByText('File tag')).toBeInTheDocument());
    await user.click(screen.getByRole('button', { name: 'Undo' }));
    expect(await screen.findByText('Title restored')).toBeInTheDocument();
    expect(patches(calls).map((c) => c.body)).toEqual([
      { revert: ['title'] },
      { set: { title: 'Kings' }, source: 'edited' },
    ]);
  });

  it('clears a series number players read from the title, with an undo', async () => {
    const detail = bookDetail();
    const empty = { value: '', source: '', scanned: '', locked: false } as const;
    detail.fields.series_index = { ...empty };
    detail.title_position = 8;
    const cleared = structuredClone(detail);
    cleared.fields.series_index = { ...empty, source: 'edited', locked: true };
    delete cleared.title_position;
    let saved = detail;
    const calls = mockFetch(
      routes(detail, {
        'GET /admin/libraries/1/book': () => ({ body: saved }),
        'PATCH /admin/libraries/1/book': (req) => ({
          body: (saved = (req.body as BookEditRequest).revert ? detail : cleared),
        }),
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    const hint = 'Players show this as book 8, from its title.';
    await waitFor(() => expect(row('Series number')).toHaveTextContent(hint));
    await user.click(screen.getByRole('button', { name: 'No number' }));
    expect(await screen.findByText('Series number cleared')).toBeInTheDocument();
    await waitFor(() => expect(row('Series number')).not.toHaveTextContent(hint));
    expect(screen.queryByRole('button', { name: 'No number' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Revert Series number' })).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Undo' }));
    await waitFor(() => expect(row('Series number')).toHaveTextContent(hint));
    expect(patches(calls).map((c) => c.body)).toEqual([
      { set: { series_index: '' } },
      { revert: ['series_index'] },
    ]);
  });

  it('undoes nothing of a series number edited again since it was cleared', async () => {
    const detail = bookDetail();
    const empty = { value: '', source: '', scanned: '', locked: false } as const;
    detail.fields.series_index = { ...empty };
    detail.title_position = 8;
    const at = (value: string) => {
      const d = structuredClone(detail);
      d.fields.series_index = { ...empty, value, source: 'edited', locked: true };
      delete d.title_position;
      return d;
    };
    let saved = detail;
    const calls = mockFetch(
      routes(detail, {
        'GET /admin/libraries/1/book': () => ({ body: saved }),
        'PATCH /admin/libraries/1/book': () => ({ body: (saved = at('')) }),
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'No number' }));
    expect(await screen.findByText('Series number cleared')).toBeInTheDocument();
    saved = at('3'); // another admin's
    await user.click(screen.getByRole('button', { name: 'Undo' }));
    expect(await screen.findByText("Series number wasn't restored")).toBeInTheDocument();
    await waitFor(() => expect(row('Series number')).toHaveTextContent('3'));
    expect(patches(calls).map((c) => c.body)).toEqual([{ set: { series_index: '' } }]);
  });

  it('says nothing of the title while the series number is being changed', async () => {
    const detail = bookDetail();
    detail.fields.series_index = { value: '', source: '', scanned: '', locked: false };
    detail.title_position = 8;
    mockFetch(routes(detail));
    renderApp(URL);
    const user = userEvent.setup();
    await waitFor(() => expect(row('Series number')).toHaveTextContent('from its title'));
    await user.click(within(row('Series number')).getByRole('button', { name: /^Series number/ }));
    await user.type(screen.getByRole('textbox', { name: 'Series number' }), '3{Enter}');
    expect(row('Series number')).not.toHaveTextContent('from its title');
  });

  it('renames a chapter in place and saves it at once', async () => {
    const calls = mockFetch(routes(bookDetail()));
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(
      await screen.findByRole('button', {
        name: 'Rename chapter Prelude to the Stormlight Archive',
      }),
    );
    const input = screen.getByRole('textbox', { name: 'Chapter title' });
    await user.clear(input);
    await user.type(input, 'Prelude{Enter}');
    expect(await screen.findByText('Chapter renamed')).toBeInTheDocument();
    // The edited chapter can go back to its file title.
    await user.click(
      screen.getByRole('button', { name: 'Revert chapter Prologue: To Kill to the file' }),
    );
    await waitFor(() => expect(patches(calls)).toHaveLength(2));
    expect(patches(calls).map((c) => c.body)).toEqual([
      { chapters: { set: { 0: 'Prelude' } } },
      { chapters: { revert: [1] } },
    ]);
  });

  it('uploads a custom cover as the file itself', async () => {
    const calls = mockFetch(
      routes(bookDetail(), { 'PUT /admin/libraries/1/cover': { body: { status: 'cover set' } } }),
    );
    const { queryClient } = renderApp(URL);
    // A book list cached from the Library screen (it carries has_cover).
    queryClient.setQueryData(keys.bookList({ sort: 'title' }), { pages: [], pageParams: [] });
    const user = userEvent.setup();
    await screen.findByRole('heading', { level: 1, name: 'The Way of Kings' });
    const image = new File([new Uint8Array([0xff, 0xd8, 0xff])], 'cover.jpg', {
      type: 'image/jpeg',
    });
    await user.upload(screen.getByLabelText('Upload an image...'), image);
    expect(await screen.findByText('Cover saved')).toBeInTheDocument();
    const put = calls.find((c) => c.method === 'PUT');
    expect(put?.path).toBe('/admin/libraries/1/cover');
    expect(put?.query.get('path')).toBe(BOOK_PATH);
    expect(put?.headers['Content-Type']).toBe('image/jpeg');
    const init = vi
      .mocked(fetch)
      .mock.calls.find(([, i]) => i?.method === 'PUT')?.[1] as RequestInit;
    expect(init.body).toBe(image);
    // The lists and counts that say whether the book has a cover refresh too.
    expect(queryClient.getQueryState(keys.bookList({ sort: 'title' }))?.isInvalidated).toBe(true);
  });

  it('refuses an oversized cover before uploading', async () => {
    const calls = mockFetch(routes(bookDetail()));
    renderApp(URL);
    const user = userEvent.setup();
    await screen.findByRole('heading', { level: 1, name: 'The Way of Kings' });
    const big = new File([new Uint8Array(5 * 1024 * 1024 + 1)], 'big.png', { type: 'image/png' });
    await user.upload(screen.getByLabelText('Upload an image...'), big);
    expect(
      await screen.findByText('That image is larger than 5 MB. Pick a smaller one.'),
    ).toBeInTheDocument();
    expect(calls.some((c) => c.method === 'PUT')).toBe(false);
  });

  it("names the image when the server refuses a cover for its size (the general too_large doesn't)", async () => {
    mockFetch(
      routes(bookDetail(), {
        'PUT /admin/libraries/1/cover': {
          status: 413,
          body: { error: 'the image is larger than 5 MB', code: 'too_large' },
        },
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    await screen.findByRole('heading', { level: 1, name: 'The Way of Kings' });
    const image = new File([new Uint8Array([0xff, 0xd8, 0xff])], 'cover.jpg', {
      type: 'image/jpeg',
    });
    await user.upload(screen.getByLabelText('Upload an image...'), image);
    expect(
      await screen.findByText('That image is larger than 5 MB. Pick a smaller one.'),
    ).toBeInTheDocument();
  });

  it('hides matching when community metadata is off, and says where to turn it on', async () => {
    mockFetch(
      routes(bookDetail(), {
        'GET /server': {
          body: { ...serverInfo, capabilities: { ...serverInfo.capabilities, metadata: false } },
        },
      }),
    );
    renderApp(URL);
    expect(
      await screen.findByText('Community metadata is off on this server.'),
    ).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /community/i })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Compare fields' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Unlink' })).not.toBeInTheDocument();
  });

  it('still offers Unlink for a recorded match when community metadata is off (server#350)', async () => {
    const detail = bookDetail();
    detail.community_match = {
      work_id: 'a-guild-book',
      recording_id: 'r1',
      how: 'auto',
      matched_at: new Date(Date.now() - 86400_000).toISOString(),
    };
    const unlinked = structuredClone(detail);
    delete unlinked.community_match;
    const calls = mockFetch(
      routes(detail, {
        'GET /server': {
          body: { ...serverInfo, capabilities: { ...serverInfo.capabilities, metadata: false } },
        },
        'PATCH /admin/libraries/1/book': { body: unlinked },
      }),
    );
    renderApp(URL);
    expect(
      await screen.findByText('Community metadata is off on this server.'),
    ).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: 'Unlink' }));
    const dialog = await screen.findByRole('dialog', { name: 'Unlink from the community work?' });
    await user.click(within(dialog).getByRole('button', { name: 'Unlink' }));
    await waitFor(() => expect(patches(calls)).toHaveLength(1));
    expect(patches(calls)[0].body).toEqual({ match: { work_id: '' } });
    expect(await screen.findByText('Unlinked from the community work')).toBeInTheDocument();
    await waitFor(() =>
      expect(screen.queryByRole('button', { name: 'Unlink' })).not.toBeInTheDocument(),
    );
  });

  it("says plainly when the book isn't in the library", async () => {
    mockFetch(
      signedInRoutes({
        'GET /admin/libraries/1/book': {
          status: 404,
          body: { error: 'no book at that path', code: 'book_not_found' },
        },
      }),
    );
    renderApp(URL);
    expect(await screen.findByText("This book isn't in the library")).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Back to the library' })).toHaveAttribute(
      'href',
      '/admin/library',
    );
  });

  it('treats a link that names no book as not found', async () => {
    const calls = mockFetch(signedInRoutes());
    renderApp('/library/book');
    expect(await screen.findByText("This book isn't in the library")).toBeInTheDocument();
    expect(calls.some((c) => c.path.endsWith('/book'))).toBe(false);
  });
});

describe('a book matched to a store listing (server#320)', () => {
  /** A matched book with no ASIN or ISBN: its recorded community work matches it. */
  function listingDetail(how: 'auto' | 'accepted'): AdminBookDetail {
    const detail = bookDetail();
    detail.book = { ...detail.book, asin: '', isbn: '', matched: true };
    detail.fields.asin = { ...detail.fields.asin, value: '', source: '' };
    detail.community_match = {
      work_id: 'a-guild-book',
      recording_id: 'r1',
      how,
      matched_at: new Date(Date.now() - 2 * 86400_000).toISOString(),
      web_url: 'https://meta.audiosilo.app/work?id=a-guild-book',
    };
    return detail;
  }

  it('shows the community work, how it was matched, and unlinks it after a confirm', async () => {
    const detail = listingDetail('auto');
    const unlinked = structuredClone(detail);
    unlinked.book.matched = false;
    delete unlinked.community_match;
    const calls = mockFetch(
      routes(detail, { 'PATCH /admin/libraries/1/book': { body: unlinked } }),
    );
    renderApp(URL);
    expect(await screen.findByText('Matched')).toBeInTheDocument();
    const link = screen.getByRole('link', { name: /a-guild-book/ });
    expect(link).toHaveAttribute('href', 'https://meta.audiosilo.app/work?id=a-guild-book');
    // Once its /meta answer shows the recording is no LibriVox one.
    expect(
      await screen.findByText(/No ASIN or ISBN\. Matched automatically to its store listing \d/),
    ).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: 'Unlink' }));
    // It asks first, saying the community values go too and there is no undo.
    const dialog = await screen.findByRole('dialog', { name: 'Unlink from the community work?' });
    expect(within(dialog).getByText(/community’s values and cover/)).toBeInTheDocument();
    expect(within(dialog).getByText(/There is no undo/)).toBeInTheDocument();
    expect(patches(calls)).toHaveLength(0);
    await user.click(within(dialog).getByRole('button', { name: 'Unlink' }));
    await waitFor(() => expect(patches(calls)).toHaveLength(1));
    expect(patches(calls)[0].body).toEqual({ match: { work_id: '' } });
    expect(await screen.findByText('Unlinked from the community work')).toBeInTheDocument();
    expect(await screen.findByText('Not matched')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Undo' })).toBeNull();
  });

  it('sends nothing when the unlink is cancelled', async () => {
    const calls = mockFetch(routes(listingDetail('auto')));
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Unlink' }));
    const dialog = await screen.findByRole('dialog', { name: 'Unlink from the community work?' });
    await user.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(patches(calls)).toHaveLength(0);
    expect(screen.getByText('Matched')).toBeInTheDocument();
  });

  it('keeps the confirm open with the reason when the unlink fails', async () => {
    mockFetch(
      routes(listingDetail('auto'), {
        'PATCH /admin/libraries/1/book': { status: 500, body: { error: 'database locked' } },
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Unlink' }));
    const dialog = await screen.findByRole('dialog', { name: 'Unlink from the community work?' });
    await user.click(within(dialog).getByRole('button', { name: 'Unlink' }));
    expect(await within(dialog).findByText(/database locked/)).toBeInTheDocument();
    expect(screen.getByText('Matched')).toBeInTheDocument();
  });

  it('says an accepted match was accepted', async () => {
    mockFetch(routes(listingDetail('accepted')));
    renderApp(URL);
    expect(
      await screen.findByText(/No ASIN or ISBN: matched to its store listing \d/),
    ).toBeInTheDocument();
  });

  it.each([
    ['accepted', /^Matched to its LibriVox recording \d/],
    ['auto', /^Matched automatically to its LibriVox recording \d/],
  ] as const)(
    'says a %s LibriVox match is matched to its LibriVox recording',
    async (how, line) => {
      // The book's /meta answer names the recording a LibriVox one (LibriVox L6).
      mockFetch(
        routes(listingDetail(how), {
          'GET /libraries/1/meta': {
            body: { matched: true, recording: { id: 'r1', narrators: [], librivox: { id: 192 } } },
          },
        }),
      );
      renderApp(URL);
      expect(await screen.findByText(line)).toBeInTheDocument();
      expect(screen.queryByText(/store listing/)).toBeNull();
    },
  );

  it('keeps the store listing line when /meta names another recording', async () => {
    mockFetch(
      routes(listingDetail('accepted'), {
        'GET /libraries/1/meta': {
          body: { matched: true, recording: { id: 'r2', narrators: [], librivox: { id: 192 } } },
        },
      }),
    );
    renderApp(URL);
    expect(
      await screen.findByText(/No ASIN or ISBN: matched to its store listing \d/),
    ).toBeInTheDocument();
    expect(screen.queryByText(/LibriVox/)).toBeNull();
  });

  /** A matched book with the given identifiers and a recorded match (server#338). */
  function matchedDetail(ids: { asin?: string; isbn?: string }, own = false): AdminBookDetail {
    const detail = listingDetail('accepted');
    const id = (value = '') => ({
      value,
      source: value ? (own ? ('edited' as const) : ('community' as const)) : ('' as const),
      scanned: '',
      // An override, the admin's or the community's, is locked.
      locked: Boolean(value),
    });
    detail.book = { ...detail.book, asin: ids.asin ?? '', isbn: ids.isbn ?? '' };
    detail.fields.asin = id(ids.asin);
    detail.fields.isbn = id(ids.isbn);
    return detail;
  }

  it.each<[string, { asin?: string; isbn?: string }]>([
    ['an ASIN', { asin: 'B00ASIN001' }],
    ['an ISBN', { isbn: '9780000000002' }],
    ['both', { asin: 'B00ASIN001', isbn: '9780000000002' }],
    ['neither', {}],
  ])('shows the recorded work, recording, how and Unlink beside %s', async (_, ids) => {
    mockFetch(routes(matchedDetail(ids)));
    renderApp(URL);
    expect(await screen.findByText('Matched')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /a-guild-book/ })).toBeInTheDocument();
    expect(screen.getByText('Recording')).toBeInTheDocument();
    expect(screen.getByText('r1')).toBeInTheDocument();
    const identified = Boolean(ids.asin || ids.isbn);
    if (identified) {
      expect(screen.queryByText(/No ASIN or ISBN: matched to its store listing/)).toBeNull();
    } else {
      expect(
        await screen.findByText(/No ASIN or ISBN: matched to its store listing/),
      ).toBeInTheDocument();
    }
    if (identified) expect(screen.getByText(/^Matched \d/)).toBeInTheDocument();
    if (ids.asin) expect(screen.getAllByText(ids.asin).length).toBeGreaterThan(0);
    if (ids.isbn) expect(screen.getAllByText(ids.isbn).length).toBeGreaterThan(0);
    expect(screen.getByRole('button', { name: 'Unlink' })).toBeInTheDocument();
  });

  it('says a book with an ASIN was matched automatically', async () => {
    const detail = matchedDetail({ asin: 'B00ASIN001' });
    detail.community_match!.how = 'auto';
    mockFetch(routes(detail));
    renderApp(URL);
    expect(await screen.findByText(/^Matched automatically \d/)).toBeInTheDocument();
  });

  it('leaves out the recording row when the match names none', async () => {
    const detail = matchedDetail({ asin: 'B00ASIN001' });
    delete detail.community_match!.recording_id;
    mockFetch(routes(detail));
    renderApp(URL);
    expect(await screen.findByRole('link', { name: /a-guild-book/ })).toBeInTheDocument();
    expect(screen.queryByText('Recording')).toBeNull();
  });

  it.each([
    ['its own ASIN', matchedDetail({ asin: 'B00ASIN001' }, true), true],
    [
      'an ASIN its files name',
      (() => {
        const d = matchedDetail({ asin: 'B00ASIN001' });
        d.fields.asin.scanned = 'B00ASIN001';
        return d;
      })(),
      true,
    ],
    ['only the community ASIN', matchedDetail({ asin: 'B00ASIN001' }), false],
    [
      'an enrichment ASIN (community, not an override)',
      (() => {
        const d = matchedDetail({ asin: 'B00ASIN001' });
        d.fields.asin.locked = false;
        return d;
      })(),
      true,
    ],
    [
      'a Bridge enrichment ASIN under the community one (server#350)',
      (() => {
        const d = matchedDetail({ asin: 'B00ASIN001' });
        d.fields.asin.enrichment = 'B00ENRICH1';
        return d;
      })(),
      true,
    ],
    [
      'an ASIN its files name that the admin cleared',
      (() => {
        const d = matchedDetail({});
        d.fields.asin = { value: '', source: 'edited', scanned: 'B00ASIN001', locked: true };
        return d;
      })(),
      false,
    ],
  ])('words the Unlink confirm for a book with %s', async (_, detail, keeps) => {
    mockFetch(routes(detail));
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Unlink' }));
    const dialog = await screen.findByRole('dialog', { name: 'Unlink from the community work?' });
    expect(within(dialog).queryByText(/so it still shows as matched/) !== null).toBe(keeps);
    expect(within(dialog).queryByText(/The book shows as not matched/) !== null).toBe(!keeps);
  });

  it('keeps the card when a match run applying to the library refuses the Unlink', async () => {
    const calls = mockFetch(
      routes(matchedDetail({ asin: 'B00ASIN001' }), {
        'PATCH /admin/libraries/1/book': {
          status: 409,
          body: {
            error:
              'a match run is applying to this library; stop it or wait for it to finish before unlinking',
            code: 'match_run_busy',
          },
        },
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Unlink' }));
    const dialog = await screen.findByRole('dialog', { name: 'Unlink from the community work?' });
    await user.click(within(dialog).getByRole('button', { name: 'Unlink' }));
    expect(await within(dialog).findByText(/A match run is working/)).toBeInTheDocument();
    expect(patches(calls)).toHaveLength(1);
    expect(screen.queryByText('Unlinked from the community work')).toBeNull();
    // The card behind the open confirm (hidden from the accessibility tree) is as it was.
    expect(screen.getByText('Matched')).toBeInTheDocument();
    expect(screen.getByText('a-guild-book')).toBeInTheDocument();
  });
});

const COVER_DATA = 'data:image/jpeg;base64,AAAA';

const candidate: MatchCandidate = {
  work_id: 'the-way-of-kings',
  title: 'The Way of Kings',
  authors: [{ id: 'a1', name: 'Brandon Sanderson' }],
  first_published: '2010-08-31',
  description: 'Roshar is a world of stone and storms.',
  series: [{ name: 'The Stormlight Archive', position: '1' }],
  cover_url: 'https://meta.audiosilo.app/covers/wok.jpg',
  web_url: 'https://meta.audiosilo.app/works/the-way-of-kings',
  recordings: [
    {
      id: 'r1',
      narrators: [
        { id: 'n1', name: 'Michael Kramer' },
        { id: 'n2', name: 'Kate Reading' },
      ],
      runtime_min: 2730,
      publisher: 'Macmillan Audio',
      asins: ['B003P2WO5E'],
      isbns: [],
    },
  ],
  recording_id: 'r1',
  score: 100,
};

describe('match with community metadata', () => {
  function matchRoutes(detail: AdminBookDetail, over: Record<string, MockRoute> = {}) {
    return routes(detail, {
      'GET /admin/libraries/1/book/match': { body: { candidates: [candidate] } },
      'GET /admin/books/match-proposal': ({ query }) => {
        const work = query.get('work_id')!;
        const rec = query.get('recording_id') ?? '';
        const set = {
          published: '2010',
          description: candidate.description!,
          ...(rec ? { publisher: 'Macmillan Audio' } : {}),
        };
        const match =
          work !== detail.community_match?.work_id ||
          rec !== (detail.community_match?.recording_id ?? '');
        const proposal: BookMatchProposal = {
          work_id: work,
          recording_id: rec,
          cover_url: candidate.cover_url!,
          match,
          // The server's rule (matchrun.Preview), as this fixture's book has it.
          match_alone: match && !detail.fields.asin.value && !detail.fields.isbn.value,
          cover: !detail.book.has_cover,
          set,
          values: {
            ...set,
            ...(rec ? { asin: 'B003P2WO5E', narrator: 'Michael Kramer, Kate Reading' } : {}),
          },
        };
        if (work === sameWork.work_id) {
          proposal.values = {};
          proposal.set = {};
        }
        return { body: proposal };
      },
      // The server fetches community covers; the console only ever sees data: URLs.
      'POST /admin/meta/covers': (req) => ({
        body: {
          covers: (req.body as { urls: string[] }).urls.map((u) =>
            u === candidate.cover_url ? COVER_DATA : '',
          ),
        },
      }),
      'PUT /admin/libraries/1/cover/community': { body: { status: 'cover set' } },
      ...over,
    });
  }

  /**
   * Opens the dialog on the book page and goes on to compare its first candidate.
   * The hero's button says Match for a book not matched yet.
   */
  async function openCompare(hero = 'Compare with community') {
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: hero }));
    const dialog = await screen.findByRole('dialog', { name: 'Match with community metadata' });
    await within(dialog).findByRole('radio', { name: /The Way of Kings/ });
    await user.click(within(dialog).getByRole('button', { name: 'Compare fields' }));
    const compare = await screen.findByRole('dialog', { name: 'Compare with community metadata' });
    await within(compare).findByRole('table');
    return { user, compare };
  }

  /** Unticks every field, leaving the cover the only thing taken. */
  async function onlyCover(user: ReturnType<typeof userEvent.setup>, compare: HTMLElement) {
    const cover = await within(compare).findByRole('checkbox', { name: 'Accept Cover' });
    for (const box of within(compare).getAllByRole('checkbox')) {
      if (box !== cover && box.getAttribute('aria-checked') === 'true') await user.click(box);
    }
  }

  const coverPuts = (calls: MockRequest[]) =>
    calls.filter((c) => c.method === 'PUT' && c.path === '/admin/libraries/1/cover/community');

  it('preselects nothing when the work holds only a dramatization the book is not', async () => {
    const calls = mockFetch(
      matchRoutes(bookDetail(), {
        'GET /admin/libraries/1/book/match': {
          body: {
            candidates: [
              { ...candidate, dramatization_only: true, default_recording_id: undefined },
            ],
          },
        },
      }),
    );
    const { user, compare } = await openCompare();
    const edition = within(compare).getByRole('combobox', { name: /Edition/ });
    expect(edition).toHaveValue('');
    expect(within(compare).getByRole('option', { name: 'Choose an edition' })).toBeInTheDocument();
    expect(
      within(compare).getByText(/holds only a dramatization of this book/),
    ).toBeInTheDocument();
    expect(within(compare).queryByRole('checkbox', { name: 'Accept ASIN' })).toBeNull();
    // The admin may still say it is that production.
    await user.selectOptions(edition, 'r1');
    await waitFor(() =>
      expect(
        calls
          .filter((c) => c.path.endsWith('/match-proposal'))
          .map((c) => c.query.get('recording_id')),
      ).toEqual([null, 'r1']),
    );
    expect(within(compare).queryByText(/holds only a dramatization of this book/)).toBeNull();
  });

  it('accepts only the ticked fields as community values, own edits unticked', async () => {
    const detail = bookDetail();
    detail.fields.narrator = { ...detail.fields.narrator, source: 'edited', locked: true };
    const calls = mockFetch(matchRoutes(detail));
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Compare with community' }));
    const dialog = await screen.findByRole('dialog', { name: 'Match with community metadata' });
    const radio = await within(dialog).findByRole('radio', { name: /The Way of Kings/ });
    expect(radio).toBeChecked();
    expect(within(dialog).getByText('100% match')).toBeInTheDocument();
    expect(within(dialog).getByText('Length matches your files')).toBeInTheDocument();
    // Remote cover art is never loaded (the CSP blocks it): the server's thumbnail is.
    await waitFor(() =>
      expect(within(dialog).getByRole('img', { name: 'The Way of Kings' })).toHaveAttribute(
        'src',
        COVER_DATA,
      ),
    );
    expect([...dialog.querySelectorAll('img')].every((i) => i.src.startsWith('data:'))).toBe(true);
    // With no search typed, the book's own facts are searched.
    const search = calls.find((c) => c.path === '/admin/libraries/1/book/match');
    expect([...search!.query.keys()]).toEqual(['path']);

    await user.click(within(dialog).getByRole('button', { name: 'Compare fields' }));
    const compare = await screen.findByRole('dialog', {
      name: 'Compare with community metadata',
    });
    expect(
      await within(compare).findByRole('checkbox', { name: 'Accept Narrator' }),
    ).not.toBeChecked();
    // The book has art of its own: the community's cover is offered, not ticked.
    expect(within(compare).getByRole('checkbox', { name: 'Accept Cover' })).not.toBeChecked();
    expect(within(compare).getByRole('checkbox', { name: 'Accept Published' })).toBeChecked();
    const description = within(compare).getByRole('checkbox', { name: 'Accept Description' });
    expect(description).toBeChecked();
    expect(within(compare).queryByRole('checkbox', { name: 'Accept Title' })).toBeNull();
    // The recording's publisher is offered too.
    const publisher = within(compare).getByRole('checkbox', { name: 'Accept Publisher' });
    expect(publisher).toBeChecked();
    await user.click(description);
    await user.click(publisher);
    await user.click(within(compare).getByRole('button', { name: 'Accept 1 field' }));

    expect(await screen.findByText('Accepted 1 field from the community')).toBeInTheDocument();
    expect(screen.getByText('Your own edits were left alone.')).toBeInTheDocument();
    expect(patches(calls).map((c) => c.body)).toEqual([
      {
        set: { published: '2010' },
        source: 'community',
        // The match's ASIN goes with it, ticked or not (server#330).
        match: {
          work_id: candidate.work_id,
          recording_id: candidate.recordings[0].id,
          asin: 'B003P2WO5E',
          isbn: '',
        },
      },
    ]);
    expect(coverPuts(calls)).toHaveLength(0);
  });

  it('uses the server plan for an edited series and switches its dependent writes when selected', async () => {
    const detail = bookDetail();
    detail.fields.series = { ...detail.fields.series, source: 'edited', value: 'My shelf' };
    const proposal: BookMatchProposal = {
      work_id: candidate.work_id,
      recording_id: 'r1',
      cover_url: '',
      cover: false,
      match: true,
      match_alone: false,
      values: { series: 'A different series', published: '2021' },
      set: { published: '2021' },
      revert: ['more_series'],
      alternate_series: { values: { series_index: '7' }, set: { series_index: '7' } },
    };
    const calls = mockFetch(
      matchRoutes(detail, { 'GET /admin/books/match-proposal': { body: proposal } }),
    );
    const { user, compare } = await openCompare();
    expect(within(compare).queryByRole('checkbox', { name: 'Accept Series number' })).toBeNull();
    const series = within(compare).getByRole('checkbox', { name: 'Accept Series' });
    expect(series).not.toBeChecked();
    await user.click(series);
    expect(within(compare).getByText('7')).toBeInTheDocument();
    await user.click(series);
    expect(within(compare).queryByText('7')).toBeNull();
    await user.click(within(compare).getByRole('button', { name: 'Accept 2 fields' }));
    await waitFor(() =>
      expect(patches(calls)[0]?.body).toMatchObject({
        set: { published: '2021' },
        revert: ['more_series'],
      }),
    );
    expect(
      Object.fromEntries(calls.find((c) => c.path.endsWith('/match-proposal'))!.query),
    ).toEqual({
      library_id: '1',
      path: BOOK_PATH,
      work_id: candidate.work_id,
      recording_id: 'r1',
    });
  });

  describe('a series rename that splits a series (server#669)', () => {
    const renameTo = (current: string, next: string) => {
      const detail = bookDetail();
      detail.fields.series = { ...detail.fields.series, value: current };
      const proposal: BookMatchProposal = {
        work_id: candidate.work_id,
        recording_id: 'r1',
        cover_url: '',
        cover: false,
        match: true,
        match_alone: false,
        values: { series: next, series_index: '16', published: '2021' },
        set: { series: next, series_index: '16', published: '2021' },
        alternate_series: { values: {}, set: {} },
      };
      return { detail, proposal };
    };

    it('starts unticked, saying so, when other books are in the current series', async () => {
      const { detail, proposal } = renameTo('Primal Hunter', 'The Primal Hunter');
      const calls = mockFetch(
        matchRoutes(detail, {
          'GET /admin/books/match-proposal': { body: proposal },
          'GET /admin/books/facets': { body: { total: 16 } },
        }),
      );
      const { user, compare } = await openCompare();
      expect(
        await within(compare).findByText(
          '15 other books are in “Primal Hunter”. Ticking moves this one to “The Primal Hunter” on its own.',
        ),
      ).toBeInTheDocument();
      const count = calls.find((c) => c.path === '/admin/books/facets');
      expect(count?.query.get('only')).toBe('total');
      expect(count?.query.get('series')).toBe('Primal Hunter');
      expect(count?.query.get('library_id')).toBe('1');
      expect(within(compare).getByRole('checkbox', { name: 'Accept Series' })).not.toBeChecked();
      // The plan that keeps the series: no new number for the new one.
      expect(within(compare).queryByRole('checkbox', { name: 'Accept Series number' })).toBeNull();
      await user.click(within(compare).getByRole('button', { name: 'Accept 1 field' }));
      await waitFor(() =>
        expect(patches(calls)[0]?.body).toEqual(
          expect.objectContaining({ set: { published: '2021' } }),
        ),
      );
    });

    it('stays ticked when the book is alone in its series', async () => {
      const { detail, proposal } = renameTo('Primal Hunter', 'The Primal Hunter');
      mockFetch(
        matchRoutes(detail, {
          'GET /admin/books/match-proposal': { body: proposal },
          'GET /admin/books/facets': { body: { total: 1 } },
        }),
      );
      const { compare } = await openCompare();
      expect(await within(compare).findByRole('button', { name: 'Accept 3 fields' })).toBeEnabled();
      expect(within(compare).getByRole('checkbox', { name: 'Accept Series' })).toBeChecked();
      expect(within(compare).queryByText(/other books? (is|are) in/)).toBeNull();
    });

    it('starts unticked, saying it could not check, when the count fails', async () => {
      const { detail, proposal } = renameTo('Primal Hunter', 'The Primal Hunter');
      mockFetch(
        matchRoutes(detail, {
          'GET /admin/books/match-proposal': { body: proposal },
          'GET /admin/books/facets': { status: 400, body: { error: 'bad filter' } },
        }),
      );
      const { compare } = await openCompare();
      expect(
        await within(compare).findByText(
          "Couldn't check for other books in “Primal Hunter”. Ticking moves this one to “The Primal Hunter” on its own.",
        ),
      ).toBeInTheDocument();
      expect(within(compare).getByRole('checkbox', { name: 'Accept Series' })).not.toBeChecked();
      expect(within(compare).getByRole('button', { name: 'Accept 1 field' })).toBeEnabled();
    });

    it('stays ticked, asking nothing, for another spelling of the same series', async () => {
      const { detail, proposal } = renameTo('The Primal-Hunter', 'The Primal Hunter');
      const calls = mockFetch(
        matchRoutes(detail, { 'GET /admin/books/match-proposal': { body: proposal } }),
      );
      const { compare } = await openCompare();
      expect(within(compare).getByRole('checkbox', { name: 'Accept Series' })).toBeChecked();
      expect(calls.some((c) => c.path === '/admin/books/facets')).toBe(false);
    });
  });

  it('stacks each compare row with small labels for a narrow screen (server#668)', async () => {
    mockFetch(matchRoutes(bookDetail()));
    const { compare } = await openCompare();
    const box = await within(compare).findByRole('checkbox', { name: 'Accept Published' });
    const row = box.closest('tr') as HTMLElement;
    // The tick, the field and both values are one row block, each value labelled.
    expect(within(row).getByRole('rowheader', { name: 'Published' })).toBeInTheDocument();
    expect(within(row).getByText('On your server')).toBeInTheDocument();
    expect(within(row).getByText('Community')).toBeInTheDocument();
    expect(within(row).getByText('2010')).toBeInTheDocument();
  });

  it('accepts nothing until the server plan answers, and asks again after a failure', async () => {
    let fail = true;
    let release!: () => void;
    const answered = new Promise<void>((resolve) => {
      release = resolve;
    });
    const proposal: BookMatchProposal = {
      work_id: candidate.work_id,
      recording_id: 'r1',
      cover_url: '',
      cover: false,
      match: true,
      match_alone: false,
      values: { published: '2010' },
      set: { published: '2010' },
    };
    const calls = mockFetch(
      matchRoutes(bookDetail(), {
        'GET /admin/books/match-proposal': async () => {
          if (fail) return { status: 502, body: { error: 'metadata service unavailable' } };
          await answered;
          return { body: proposal };
        },
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Compare with community' }));
    const dialog = await screen.findByRole('dialog', { name: 'Match with community metadata' });
    await within(dialog).findByRole('radio', { name: /The Way of Kings/ });
    await user.click(within(dialog).getByRole('button', { name: 'Compare fields' }));
    const compare = await screen.findByRole('dialog', { name: 'Compare with community metadata' });
    const alert = await within(compare).findByRole('alert');
    expect(alert).toHaveTextContent("The comparison didn't load");
    expect(within(compare).queryByRole('table')).toBeNull();
    expect(within(compare).getByRole('button', { name: 'Match to this work' })).toBeDisabled();
    fail = false;
    await user.click(within(alert).getByRole('button', { name: 'Try again' }));
    // Asked again: still nothing to accept until the plan answers.
    expect(within(compare).getByRole('button', { name: 'Match to this work' })).toBeDisabled();
    release();
    expect(await within(compare).findByRole('button', { name: 'Accept 1 field' })).toBeEnabled();
    expect(calls.filter((c) => c.path === '/admin/books/match-proposal')).toHaveLength(2);
  });

  it('never shows a closed dialog plan again: it opens on a fresh one', async () => {
    let asked = 0;
    let release!: () => void;
    const second = new Promise<void>((resolve) => {
      release = resolve;
    });
    const plan = (published: string): BookMatchProposal => ({
      work_id: candidate.work_id,
      recording_id: 'r1',
      cover_url: '',
      cover: false,
      match: true,
      match_alone: false,
      values: { published },
      set: { published },
    });
    mockFetch(
      matchRoutes(bookDetail(), {
        'GET /admin/books/match-proposal': async () => {
          if (++asked === 1) return { body: plan('2010') };
          await second;
          return { body: plan('2011') };
        },
      }),
    );
    const { user, compare } = await openCompare();
    expect(within(compare).getByText('2010')).toBeInTheDocument();
    await user.click(within(compare).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    await user.click(await screen.findByRole('button', { name: 'Compare with community' }));
    const dialog = await screen.findByRole('dialog', { name: 'Match with community metadata' });
    await user.click(await within(dialog).findByRole('button', { name: 'Compare fields' }));
    const again = await screen.findByRole('dialog', { name: 'Compare with community metadata' });
    // The plan for the book as it was is gone: nothing to take until the new one answers.
    expect(within(again).queryByRole('table')).toBeNull();
    expect(within(again).getByRole('button', { name: 'Match to this work' })).toBeDisabled();
    release();
    expect(await within(again).findByText('2011')).toBeInTheDocument();
    expect(within(again).getByRole('button', { name: 'Accept 1 field' })).toBeEnabled();
  });

  // A plan setting the published year, the narrator offered unticked, against basis.
  const basisPlan = (published: string, basis: string): BookMatchProposal => ({
    work_id: candidate.work_id,
    recording_id: 'r1',
    cover_url: '',
    cover: false,
    match: true,
    match_alone: false,
    values: { published, narrator: 'Michael Kramer' },
    set: { published },
    basis,
  });

  it('refuses a stale plan without writing over the edit made since: says so and asks again (server#607)', async () => {
    let asked = 0;
    let refuse = true;
    // The book's read after the refusal is held until released.
    let releaseBook: (() => void) | undefined;
    const detail = bookDetail();
    const calls = mockFetch(
      matchRoutes(detail, {
        'GET /admin/libraries/1/book': () =>
          refuse || releaseBook
            ? { body: detail }
            : new Promise<MockReply>((resolve) => {
                releaseBook = () => resolve({ body: detail });
              }),
        'GET /admin/books/match-proposal': () => ({
          body: ++asked === 1 ? basisPlan('2010', 'b1') : basisPlan('2011', 'b2'),
        }),
        'PATCH /admin/libraries/1/book': (req) => {
          if (refuse) {
            refuse = false;
            return {
              status: 409,
              body: { error: 'the book changed since the proposal was made', code: 'book_changed' },
            };
          }
          return { body: withFields(detail, (req.body as BookEditRequest).set ?? {}) };
        },
      }),
    );
    const { user, compare } = await openCompare();
    const bookReads = () =>
      calls.filter((c) => c.method === 'GET' && c.path === '/admin/libraries/1/book').length;
    const readsBefore = bookReads();
    // The admin ticks a field the plan left alone: after the refusal the ticks start
    // from the new plan, as that field may be the other tab's edit now.
    await user.click(within(compare).getByRole('checkbox', { name: 'Accept Narrator' }));
    await user.click(within(compare).getByRole('button', { name: 'Accept 2 fields' }));

    expect(await within(compare).findByRole('alert')).toHaveTextContent(
      'This book changed since the proposal was made. Check the proposal again.',
    );
    // The plan for the book as it is now, and the book read again: Accept waits
    // for the book too, as the new plan beside the old fields could offer a field
    // against its value from before the change.
    expect(await within(compare).findByText('2011')).toBeInTheDocument();
    await waitFor(() => expect(bookReads()).toBeGreaterThan(readsBefore));
    expect(within(compare).getByRole('button', { name: /Accept 1 field/ })).toBeDisabled();
    act(() => releaseBook!());
    await waitFor(() =>
      expect(within(compare).getByRole('button', { name: 'Accept 1 field' })).toBeEnabled(),
    );
    expect(calls.filter((c) => c.path === '/admin/books/match-proposal')).toHaveLength(2);
    expect(within(compare).getByRole('checkbox', { name: 'Accept Narrator' })).not.toBeChecked();
    expect(screen.queryByText(/^Accepted/)).toBeNull();

    await user.click(within(compare).getByRole('button', { name: 'Accept 1 field' }));
    expect(await screen.findByText('Accepted 1 field from the community')).toBeInTheDocument();
    expect(patches(calls).map((c) => (c.body as BookEditRequest).match?.basis)).toEqual([
      'b1',
      'b2',
    ]);
  });

  it('asks for the plan again when its window is focused again, ticks from the new plan (server#607)', async () => {
    let asked = 0;
    mockFetch(
      matchRoutes(bookDetail(), {
        'GET /admin/books/match-proposal': () => ({ body: basisPlan('2010', `b${++asked}`) }),
      }),
    );
    const { user, compare } = await openCompare();
    expect(asked).toBe(1);
    const narrator = () => within(compare).getByRole('checkbox', { name: 'Accept Narrator' });
    await user.click(narrator());
    expect(narrator()).toBeChecked();
    // Back from another tab that edited the book: the plan is never kept as fresh,
    // and a tick made against the old one is not kept over the edit.
    act(() => {
      focusManager.setFocused(false);
      focusManager.setFocused(true);
    });
    try {
      await waitFor(() => expect(asked).toBe(2));
      await waitFor(() => expect(narrator()).not.toBeChecked());
    } finally {
      focusManager.setFocused(undefined);
    }
  });

  // The same basis each time, the cover's version moving: a plan that sees
  // another cover (server#706).
  const coverPlan = (cover: boolean, version: string): BookMatchProposal => ({
    ...basisPlan('2010', 'b1'),
    cover_url: candidate.cover_url!,
    cover,
    cover_version: version,
  });
  const coverBox = (compare: HTMLElement) =>
    within(compare).getByRole('checkbox', { name: 'Accept Cover' });
  /** Back from another tab: the plan is asked again, the nth time. */
  async function refocus(asked: () => number, n: number) {
    act(() => {
      focusManager.setFocused(false);
      focusManager.setFocused(true);
    });
    await waitFor(() => expect(asked()).toBe(n));
  }

  it('resets a cover ticked over the cover a plan read again no longer sees (server#706)', async () => {
    let asked = 0;
    mockFetch(
      matchRoutes(bookDetail(), {
        'GET /admin/books/match-proposal': () => ({ body: coverPlan(false, `v${++asked}`) }),
      }),
    );
    const { user, compare } = await openCompare();
    // The admin ticks the community cover over the book's art, then another tab
    // uploads one: the tick was made over the old cover, so it goes.
    await user.click(coverBox(compare));
    expect(coverBox(compare)).toBeChecked();
    try {
      await refocus(() => asked, 2);
      await waitFor(() => expect(coverBox(compare)).not.toBeChecked());
    } finally {
      focusManager.setFocused(undefined);
    }
  });

  it('keeps an unticked cover unticked when a plan read again sees another version (server#706)', async () => {
    let asked = 0;
    const detail = bookDetail();
    detail.book.has_cover = false;
    mockFetch(
      matchRoutes(detail, {
        'GET /admin/books/match-proposal': () => ({ body: coverPlan(true, `v${++asked}`) }),
      }),
    );
    const { user, compare } = await openCompare();
    // A book with no art, its cover ticked by the plan: the admin unticks it, and
    // a version that moves with no new cover (a rescan) does not tick it again.
    expect(coverBox(compare)).toBeChecked();
    await user.click(coverBox(compare));
    try {
      await refocus(() => asked, 2);
      // The new plan has rendered (its version seen) with the untick standing.
      await waitFor(() => expect(within(compare).getByText('2010')).toBeInTheDocument());
      expect(coverBox(compare)).not.toBeChecked();
    } finally {
      focusManager.setFocused(undefined);
    }
  });

  it('takes the community cover for a book without art', async () => {
    const detail = bookDetail();
    detail.book.has_cover = false;
    const calls = mockFetch(matchRoutes(detail));
    const { user, compare } = await openCompare();
    expect(within(compare).getByRole('checkbox', { name: 'Accept Cover' })).toBeChecked();
    // Only the cover: the fields stay as they are.
    await onlyCover(user, compare);
    await user.click(within(compare).getByRole('button', { name: 'Accept 1 field' }));

    expect(await screen.findByText('Accepted 1 field from the community')).toBeInTheDocument();
    expect(patches(calls)).toHaveLength(0);
    expect(coverPuts(calls).map((c) => c.body)).toEqual([{ url: candidate.cover_url }]);
    // The compare step reuses the candidate list's thumbnail: one cover request in all.
    expect(calls.filter((c) => c.path === '/admin/meta/covers')).toHaveLength(1);
  });

  /** The hero's button for a book not matched yet. */
  const MATCH_HERO = 'Match with community metadata';

  /** A store listing: no ASIN or ISBN, with art, its recorded match `match` (or none). */
  function listingBook(match?: BookMatch): AdminBookDetail {
    const detail = bookDetail();
    detail.book = { ...detail.book, asin: '', isbn: '', matched: !!match, has_cover: true };
    detail.fields.asin = { ...detail.fields.asin, value: '', source: '' };
    if (match) detail.community_match = match;
    return detail;
  }

  /** A work that agrees with the book on every field it has: only its cover to take. */
  const sameWork: MatchCandidate = {
    work_id: 'a-guild-book',
    title: 'The Way of Kings',
    authors: [{ id: 'a1', name: 'Brandon Sanderson' }],
    series: [{ name: 'The Stormlight Archive', position: '1' }],
    cover_url: candidate.cover_url,
    web_url: 'https://meta.audiosilo.app/works/a-guild-book',
    recordings: [{ id: 'r1', narrators: [], asins: [], isbns: [] }],
    recording_id: 'r1',
    score: 96,
  };
  const findsSameWork = {
    'GET /admin/libraries/1/book/match': { body: { candidates: [sameWork] } },
  };
  const sameWorkMatch = { work_id: 'a-guild-book', recording_id: 'r1', asin: '', isbn: '' };

  /** A field's checkbox, any but the cover's. */
  const fieldBox = (compare: HTMLElement) =>
    within(compare).queryByRole('checkbox', { name: /^Accept (?!Cover$)/ });

  it('matches a store listing to a work with nothing else to take (server#320)', async () => {
    const calls = mockFetch(matchRoutes(listingBook(), findsSameWork));
    const { user, compare } = await openCompare(MATCH_HERO);
    expect(fieldBox(compare)).toBeNull();
    expect(within(compare).getByRole('checkbox', { name: 'Accept Cover' })).not.toBeChecked();
    const accept = within(compare).getByRole('button', { name: 'Match to this work' });
    expect(accept).toBeEnabled();
    await user.click(accept);

    expect(await screen.findByText('Matched to The Way of Kings')).toBeInTheDocument();
    expect(patches(calls).map((c) => c.body)).toEqual([
      { set: {}, source: 'community', match: sameWorkMatch },
    ]);
    expect(coverPuts(calls)).toHaveLength(0);
  });

  it("takes a store listing's cover, then records its match", async () => {
    const detail = listingBook();
    detail.book.has_cover = false;
    const calls = mockFetch(matchRoutes(detail, findsSameWork));
    const { user, compare } = await openCompare(MATCH_HERO);
    expect(within(compare).getByRole('checkbox', { name: 'Accept Cover' })).toBeChecked();
    await user.click(within(compare).getByRole('button', { name: 'Accept 1 field' }));

    expect(await screen.findByText('Accepted 1 field from the community')).toBeInTheDocument();
    // The cover first, so a cover that fails leaves nothing changed.
    const writes = calls.filter((c) => c.method === 'PUT' || c.method === 'PATCH');
    expect(writes.map((c) => [c.method, c.path, c.body])).toEqual([
      ['PUT', '/admin/libraries/1/cover/community', { url: sameWork.cover_url }],
      ['PATCH', '/admin/libraries/1/book', { set: {}, source: 'community', match: sameWorkMatch }],
    ]);
  });

  it("records no match when a store listing's cover fails", async () => {
    const detail = listingBook();
    detail.book.has_cover = false;
    const calls = mockFetch(
      matchRoutes(detail, {
        ...findsSameWork,
        'PUT /admin/libraries/1/cover/community': {
          status: 502,
          body: { error: 'could not fetch the cover', code: 'cover_unavailable' },
        },
      }),
    );
    const { user, compare } = await openCompare(MATCH_HERO);
    await user.click(within(compare).getByRole('button', { name: 'Accept 1 field' }));

    expect(
      await screen.findByText("The cover couldn't be fetched. Nothing changed."),
    ).toBeInTheDocument();
    expect(patches(calls)).toHaveLength(0);
    expect(screen.getByRole('dialog', { name: 'Compare with community metadata' })).toBeVisible();
  });

  it('names the image when a community cover is refused for its size', async () => {
    const detail = listingBook();
    detail.book.has_cover = false;
    mockFetch(
      matchRoutes(detail, {
        ...findsSameWork,
        'PUT /admin/libraries/1/cover/community': {
          status: 413,
          body: { error: 'the image is larger than 5 MB', code: 'too_large' },
        },
      }),
    );
    const { user, compare } = await openCompare(MATCH_HERO);
    await user.click(within(compare).getByRole('button', { name: 'Accept 1 field' }));

    expect(
      await screen.findByText('That image is larger than 5 MB. Pick a smaller one.'),
    ).toBeInTheDocument();
  });

  it('says so when the match after a taken cover fails, and closes', async () => {
    const detail = listingBook();
    detail.book.has_cover = false;
    mockFetch(
      matchRoutes(detail, {
        ...findsSameWork,
        'PATCH /admin/libraries/1/book': { status: 500, body: { error: 'database locked' } },
      }),
    );
    const { user, compare } = await openCompare(MATCH_HERO);
    await user.click(within(compare).getByRole('button', { name: 'Accept 1 field' }));

    expect(
      await screen.findByText("The cover was taken, but the match wasn't recorded."),
    ).toBeInTheDocument();
    await waitFor(() =>
      expect(screen.queryByRole('dialog', { name: 'Compare with community metadata' })).toBeNull(),
    );
  });

  it('stays open when the match alone fails', async () => {
    mockFetch(
      matchRoutes(listingBook(), {
        ...findsSameWork,
        'PATCH /admin/libraries/1/book': { status: 500, body: { error: 'database locked' } },
      }),
    );
    const { user, compare } = await openCompare(MATCH_HERO);
    await user.click(within(compare).getByRole('button', { name: 'Match to this work' }));

    expect(
      await screen.findByText("The match wasn't recorded. Nothing changed."),
    ).toBeInTheDocument();
    expect(within(compare).getByRole('button', { name: 'Match to this work' })).toBeEnabled();
  });

  it('records the offered ASIN again when only the cover of the recorded match is taken (server#330)', async () => {
    const match: BookMatch = {
      ...sameWorkMatch,
      how: 'auto',
      matched_at: '2026-11-01T00:00:00Z',
    };
    const detail = listingBook(match);
    detail.book.has_cover = false;
    const offering: MatchCandidate = {
      ...sameWork,
      recordings: [{ id: 'r1', narrators: [], asins: ['B0OFFER001'], isbns: [] }],
    };
    const calls = mockFetch(
      matchRoutes(detail, {
        'GET /admin/libraries/1/book/match': { body: { candidates: [offering] } },
        'GET /admin/books/match-proposal': {
          body: {
            work_id: sameWork.work_id,
            recording_id: 'r1',
            match: false,
            match_alone: false,
            cover_url: candidate.cover_url,
            cover: true,
            records_offered: true,
            values: { asin: 'B0OFFER001' },
            set: { asin: 'B0OFFER001' },
          },
        },
      }),
    );
    const { user, compare } = await openCompare();
    // The ASIN is offered; the admin leaves it and takes only the cover.
    await onlyCover(user, compare);
    await user.click(within(compare).getByRole('button', { name: 'Accept 1 field' }));

    expect(await screen.findByText('Accepted 1 field from the community')).toBeInTheDocument();
    const writes = calls.filter((c) => c.method === 'PUT' || c.method === 'PATCH');
    expect(writes.map((c) => [c.method, c.path, c.body])).toEqual([
      ['PUT', '/admin/libraries/1/cover/community', { url: sameWork.cover_url }],
      [
        'PATCH',
        '/admin/libraries/1/book',
        { set: {}, source: 'community', match: { ...sameWorkMatch, asin: 'B0OFFER001' } },
      ],
    ]);
  });

  it('offers nothing to accept for a store listing already matched to the work', async () => {
    const match: BookMatch = {
      ...sameWorkMatch,
      how: 'accepted',
      matched_at: '2026-11-01T00:00:00Z',
    };
    mockFetch(matchRoutes(listingBook(match), findsSameWork));
    const { compare } = await openCompare();
    expect(fieldBox(compare)).toBeNull();
    expect(within(compare).getByRole('button', { name: 'Match to this work' })).toBeDisabled();
  });

  it.each([true, false])(
    'enables a match-only accept when the offered identifier changes: %s',
    async (changes) => {
      const detail = bookDetail();
      detail.book = { ...detail.book, has_cover: true };
      detail.community_match = {
        ...sameWorkMatch,
        how: 'auto',
        matched_at: '2026-11-01T00:00:00Z',
      };
      const asin = detail.fields.asin.value;
      const offering: MatchCandidate = {
        ...sameWork,
        recordings: [{ id: 'r1', narrators: [], asins: [asin], isbns: [] }],
      };
      const calls = mockFetch(
        matchRoutes(detail, {
          'GET /admin/libraries/1/book/match': { body: { candidates: [offering] } },
          'GET /admin/books/match-proposal': {
            body: {
              work_id: sameWork.work_id,
              recording_id: 'r1',
              match: false,
              match_alone: false,
              cover_url: candidate.cover_url,
              cover: false,
              records_offered: changes,
              values: { asin },
              set: {},
            },
          },
        }),
      );
      const { user, compare } = await openCompare();
      expect(fieldBox(compare)).toBeNull();
      const accept = within(compare).getByRole('button', { name: 'Match to this work' });
      if (!changes) {
        expect(accept).toBeDisabled();
        return;
      }
      expect(accept).toBeEnabled();
      await user.click(accept);
      await waitFor(() =>
        expect(patches(calls).map((c) => c.body)).toEqual([
          { set: {}, source: 'community', match: { ...sameWorkMatch, asin } },
        ]),
      );
    },
  );

  it('offers nothing to accept for a book with an ASIN when nothing is ticked', async () => {
    const detail = bookDetail();
    detail.book = { ...detail.book, has_cover: true };
    mockFetch(matchRoutes(detail, findsSameWork));
    const { compare } = await openCompare();
    expect(fieldBox(compare)).toBeNull();
    expect(within(compare).getByRole('button', { name: 'Match to this work' })).toBeDisabled();
  });

  const matchOnly = (alone: boolean): BookMatchProposal => ({
    work_id: sameWork.work_id,
    recording_id: 'r1',
    cover_url: '',
    cover: false,
    match: true,
    match_alone: alone,
    values: {},
    set: {},
  });

  it("offers no match alone for a store listing when the server's plan doesn't record one", async () => {
    mockFetch(
      matchRoutes(listingBook(), {
        ...findsSameWork,
        'GET /admin/books/match-proposal': { body: matchOnly(false) },
      }),
    );
    const { compare } = await openCompare(MATCH_HERO);
    expect(fieldBox(compare)).toBeNull();
    expect(within(compare).getByRole('button', { name: 'Match to this work' })).toBeDisabled();
  });

  it('records the match alone for a book with an ASIN when the server says it does', async () => {
    const detail = bookDetail();
    detail.book = { ...detail.book, has_cover: true };
    const calls = mockFetch(
      matchRoutes(detail, {
        ...findsSameWork,
        'GET /admin/books/match-proposal': { body: matchOnly(true) },
      }),
    );
    const { user, compare } = await openCompare();
    const accept = within(compare).getByRole('button', { name: 'Match to this work' });
    expect(accept).toBeEnabled();
    await user.click(accept);
    await waitFor(() =>
      expect(patches(calls).map((c) => c.body)).toEqual([
        { set: {}, source: 'community', match: sameWorkMatch },
      ]),
    );
  });

  it("starts at the book's recorded work and recording, and accepting keeps them", async () => {
    // The book's recorded match: the search's second work, in its second recording.
    const recorded: MatchCandidate = {
      ...candidate,
      work_id: 'the-way-of-kings-part-1',
      title: 'The Way of Kings, Part 1',
      recordings: [
        { ...candidate.recordings[0], id: 'g1' },
        { ...candidate.recordings[0], id: 'r2', publisher: 'Recorded Books' },
      ],
      recording_id: undefined,
      default_recording_id: 'g1',
      score: 80,
    };
    const detail = bookDetail();
    detail.book = { ...detail.book, has_cover: true };
    detail.community_match = {
      work_id: recorded.work_id,
      recording_id: 'r2',
      how: 'accepted',
      matched_at: '2026-11-01T00:00:00Z',
    };
    const calls = mockFetch(
      matchRoutes(detail, {
        'GET /admin/libraries/1/book/match': { body: { candidates: [candidate, recorded] } },
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Compare with community' }));
    const dialog = await screen.findByRole('dialog', { name: 'Match with community metadata' });
    expect(await within(dialog).findByRole('radio', { name: /Part 1/ })).toBeChecked();
    await user.click(within(dialog).getByRole('button', { name: 'Compare fields' }));
    const compare = await screen.findByRole('dialog', { name: 'Compare with community metadata' });
    expect(within(compare).getByText('The Way of Kings, Part 1', { selector: 'b' })).toBeVisible();
    expect(within(compare).getByRole('combobox', { name: /Edition/ })).toHaveValue('r2');
    await user.click(await within(compare).findByRole('button', { name: /^Accept \d+ field/ }));

    await waitFor(() => expect(patches(calls)).toHaveLength(1));
    expect((patches(calls)[0].body as BookEditRequest).match).toEqual({
      work_id: 'the-way-of-kings-part-1',
      recording_id: 'r2',
      asin: 'B003P2WO5E',
      isbn: '',
    });
  });

  it('scrolls to the recorded match the search missed once on open', async ({ onTestFinished }) => {
    const recorded: MatchCandidate = {
      ...candidate,
      work_id: 'the-way-of-kings-part-1',
      title: 'The Way of Kings, Part 1',
      score: 100,
      recorded: true,
    };
    const detail = bookDetail();
    detail.community_match = {
      work_id: recorded.work_id,
      how: 'accepted',
      matched_at: '2026-11-01T00:00:00Z',
    };
    mockFetch(
      matchRoutes(detail, {
        'GET /admin/libraries/1/book/match': { body: { candidates: [candidate, recorded] } },
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    const open = await screen.findByRole('button', { name: 'Compare with community' });
    const scrolled = vi.spyOn(Element.prototype, 'scrollIntoView');
    onTestFinished(() => scrolled.mockRestore());
    await user.click(open);
    const dialog = await screen.findByRole('dialog', { name: 'Match with community metadata' });
    const radio = await within(dialog).findByRole('radio', { name: /Part 1/ });
    expect(radio).toBeChecked();
    expect(within(radio).getByText('Current match')).toBeInTheDocument();
    expect(within(radio).queryByText('100% match')).toBeNull();
    expect(scrolled.mock.contexts[0]).toBe(radio);
    await user.click(within(dialog).getByRole('button', { name: 'Compare fields' }));
    await user.click(within(dialog).getByRole('button', { name: 'Other matches' }));
    // The search's own candidate keeps its score.
    const other = within(dialog).getByRole('radio', { name: /^(?!.*Part 1).*The Way of Kings/ });
    expect(other).toHaveTextContent(/\d+% match/);
    await user.click(other);
    expect(other).toBeChecked();
    expect(scrolled).toHaveBeenCalledTimes(1);
    await user.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    await user.click(open);
    const reopened = await screen.findByRole('radio', { name: /Part 1/ });
    expect(reopened).toBeChecked();
    expect(scrolled.mock.contexts[1]).toBe(reopened);
    expect(scrolled).toHaveBeenCalledTimes(2);
  });

  it('starts from the recorded match listed under the work its retired id merged into', async () => {
    const merged: MatchCandidate = {
      ...candidate,
      work_id: 'the-way-of-kings-merged',
      title: 'The Way of Kings, Merged',
      score: 100,
      recorded: true,
    };
    const detail = bookDetail();
    detail.community_match = {
      work_id: 'the-way-of-kings-retired',
      how: 'accepted',
      matched_at: '2026-11-01T00:00:00Z',
    };
    mockFetch(
      matchRoutes(detail, {
        'GET /admin/libraries/1/book/match': { body: { candidates: [candidate, merged] } },
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Compare with community' }));
    const dialog = await screen.findByRole('dialog', { name: 'Match with community metadata' });
    expect(await within(dialog).findByRole('radio', { name: /Merged/ })).toBeChecked();
  });

  it('searches again after an Unlink, so the match taken back is no longer the current one', async () => {
    const recorded: MatchCandidate = {
      ...candidate,
      work_id: 'the-way-of-kings-part-1',
      title: 'The Way of Kings, Part 1',
      score: 100,
      recorded: true,
    };
    const detail = bookDetail();
    detail.community_match = {
      work_id: recorded.work_id,
      how: 'accepted',
      matched_at: '2026-11-01T00:00:00Z',
    };
    const unlinked = structuredClone(detail);
    delete unlinked.community_match;
    let linked = true;
    mockFetch(
      matchRoutes(detail, {
        'GET /admin/libraries/1/book/match': () => ({
          body: { candidates: linked ? [candidate, recorded] : [candidate] },
        }),
        'PATCH /admin/libraries/1/book': () => {
          linked = false;
          return { body: unlinked };
        },
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    const hero = await screen.findByRole('button', { name: 'Compare with community' });
    await user.click(hero);
    let dialog = await screen.findByRole('dialog', { name: 'Match with community metadata' });
    expect(await within(dialog).findByText('Current match')).toBeInTheDocument();
    await user.keyboard('{Escape}');
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());

    await user.click(screen.getByRole('button', { name: 'Unlink' }));
    const confirm = await screen.findByRole('dialog', { name: 'Unlink from the community work?' });
    await user.click(within(confirm).getByRole('button', { name: 'Unlink' }));
    expect(await screen.findByText('Unlinked from the community work')).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());

    // The search the dialog made while the book was matched is not shown again.
    await user.click(hero);
    dialog = await screen.findByRole('dialog', { name: 'Match with community metadata' });
    expect(await within(dialog).findByRole('radio', { name: /The Way of Kings/ })).toBeChecked();
    expect(within(dialog).queryByText('Current match')).toBeNull();
    expect(within(dialog).queryByRole('radio', { name: /Part 1/ })).toBeNull();
  });

  it("leaves a cover the server couldn't preview unticked", async () => {
    const detail = bookDetail();
    detail.book.has_cover = false;
    mockFetch(matchRoutes(detail, { 'POST /admin/meta/covers': { body: { covers: [''] } } }));
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Compare with community' }));
    const dialog = await screen.findByRole('dialog', { name: 'Match with community metadata' });
    await within(dialog).findByRole('radio', { name: /The Way of Kings/ });
    // The preview has answered: a generated cover, no skeleton.
    await waitFor(() => expect(dialog.querySelector('.skel')).toBeNull());
    await user.click(within(dialog).getByRole('button', { name: 'Compare fields' }));
    const compare = await screen.findByRole('dialog', { name: 'Compare with community metadata' });
    const cover = await within(compare).findByRole('checkbox', { name: 'Accept Cover' });
    expect(cover).not.toBeChecked();
    // Still offered: the admin may try it.
    expect(cover).toBeEnabled();
  });

  it("keeps the dialog open when the cover alone can't be fetched", async () => {
    const detail = bookDetail();
    detail.book.has_cover = false;
    mockFetch(
      matchRoutes(detail, {
        'PUT /admin/libraries/1/cover/community': {
          status: 502,
          body: { error: 'could not fetch the cover', code: 'cover_unavailable' },
        },
      }),
    );
    const { user, compare } = await openCompare();
    await onlyCover(user, compare);
    await user.click(within(compare).getByRole('button', { name: 'Accept 1 field' }));

    expect(
      await screen.findByText("The cover couldn't be fetched. Nothing changed."),
    ).toBeInTheDocument();
    expect(screen.getByRole('dialog', { name: 'Compare with community metadata' })).toBeVisible();
  });

  it("opens with the server's search text (the folders' when the tags are swapped)", async () => {
    mockFetch(
      matchRoutes(bookDetail({ match_query: "Sharpe - 08 - Sharpe's Eagle Bernard Cornwell" })),
    );
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Compare with community' }));
    const dialog = await screen.findByRole('dialog');
    expect(
      within(dialog).getByRole('textbox', { name: 'Search the community database' }),
    ).toHaveValue("Sharpe - 08 - Sharpe's Eagle Bernard Cornwell");
  });

  it('searches by an ASIN pasted into the box', async () => {
    const calls = mockFetch(matchRoutes(bookDetail()));
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Compare with community' }));
    const dialog = await screen.findByRole('dialog');
    const box = within(dialog).getByRole('textbox', { name: 'Search the community database' });
    expect(box).toHaveValue('The Way of Kings Brandon Sanderson');
    await user.clear(box);
    await user.type(box, 'b003p2wo5e{Enter}');
    await waitFor(() =>
      expect(
        calls.some((c) => c.path.endsWith('/book/match') && c.query.get('asin') === 'B003P2WO5E'),
      ).toBe(true),
    );
  });

  it.each(['B003P2WO5E', 'BX12OLD123'])(
    'links an unmatched book to Add it by its ASIN %s',
    async (asin) => {
      mockFetch(
        matchRoutes(bookDetail({ book: adminBook({ path: BOOK_PATH, asin }) }), {
          'GET /admin/libraries/1/book/match': { body: { candidates: [] } },
        }),
      );
      renderApp(URL);
      const user = userEvent.setup();
      await user.click(await screen.findByRole('button', { name: 'Compare with community' }));
      const dialog = await screen.findByRole('dialog');
      expect(
        await within(dialog).findByText(
          'This book is not in the community database yet. It still plays as normal.',
        ),
      ).toBeInTheDocument();
      const add = within(dialog).getByRole('link', {
        name: /^Add The Way of Kings to the community/,
      });
      expect(add).toHaveAttribute('href', `https://meta.audiosilo.app/add?q=${asin}`);
      expect(add).toHaveAttribute('rel', 'noopener noreferrer');
      expect(
        within(dialog).getByRole('link', { name: 'Help complete the community database' }),
      ).toHaveAttribute('href', '/admin/server?topic=metadata');
    },
  );

  it('prefills Add it with the words searched for a book with no ASIN', async () => {
    mockFetch(
      matchRoutes(bookDetail({ book: adminBook({ path: BOOK_PATH, asin: '' }) }), {
        'GET /admin/libraries/1/book/match': { body: { candidates: [] } },
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Match with community metadata' }));
    const dialog = await screen.findByRole('dialog');
    const box = within(dialog).getByRole('textbox', { name: 'Search the community database' });
    await user.clear(box);
    await user.type(box, 'a lost tale{Enter}');
    await waitFor(() =>
      expect(
        within(dialog).getByRole('link', { name: /to the community database/ }),
      ).toHaveAttribute('href', 'https://meta.audiosilo.app/add?q=a%20lost%20tale'),
    );
  });

  it('offers Add it beside candidates that are all weak fits (server#392)', async () => {
    // A common surname brings back other people's books (the live repro:
    // "Corwin Haldane-Fitch" matched other Fitches at 34-37).
    const weak = (id: string, score: number): MatchCandidate => ({
      ...candidate,
      work_id: id,
      title: id,
      score,
    });
    mockFetch(
      matchRoutes(bookDetail(), {
        'GET /admin/libraries/1/book/match': {
          body: { candidates: [weak('a-fitch-book', 37), weak('another-fitch-book', 34)] },
        },
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Compare with community' }));
    const dialog = await screen.findByRole('dialog');
    expect(
      await within(dialog).findByText(
        /None of these is a close match, so the book may not be in the community database yet\./,
      ),
    ).toBeInTheDocument();
    expect(
      within(dialog).getByRole('link', { name: /^Add The Way of Kings to the community/ }),
    ).toHaveAttribute('href', 'https://meta.audiosilo.app/add?q=B003P2WO5E');
  });

  it('offers no Add it beside a candidate that fits', async () => {
    mockFetch(matchRoutes(bookDetail()));
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Compare with community' }));
    const dialog = await screen.findByRole('dialog');
    await within(dialog).findByText('The Way of Kings');
    expect(within(dialog).queryByRole('link', { name: /to the community database/ })).toBeNull();
  });

  it("says so when the community service isn't answering", async () => {
    mockFetch(
      matchRoutes(bookDetail(), {
        'GET /admin/libraries/1/book/match': { status: 502, body: { error: 'bad gateway' } },
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Compare with community' }));
    expect(
      await screen.findByText("meta.audiosilo.app isn't answering. Try again in a minute."),
    ).toBeInTheDocument();
  });

  it('waits for unsaved edits before matching or unlinking', async () => {
    const detail = bookDetail();
    detail.community_match = {
      ...sameWorkMatch,
      how: 'accepted',
      matched_at: '2026-11-01T00:00:00Z',
    };
    mockFetch(matchRoutes(detail));
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(
      await within(await screen.findByRole('group', { name: 'Author' })).findByRole('button'),
    );
    await user.type(within(row('Author')).getByRole('textbox'), ' Jr{Enter}');
    expect(screen.getByRole('button', { name: 'Compare with community' })).toBeDisabled();
    expect(screen.getByText('Save or discard your changes before matching.')).toBeInTheDocument();
    const unlink = screen.getByRole('button', { name: 'Unlink' });
    expect(unlink).toBeDisabled();
    expect(unlink).toHaveAccessibleDescription('Save or discard your changes before unlinking.');
  });

  it('renders no <style> elements with the match dialog open', async () => {
    mockFetch(matchRoutes(bookDetail()));
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Compare with community' }));
    await within(await screen.findByRole('dialog')).findByRole('radio');
    expect(document.querySelectorAll('style')).toHaveLength(0);
  });
});

describe('listen in player', () => {
  const pairing = {
    pairing_token: 'pair-tok',
    server_id: 'srv-1',
    // The public_url: another origin, which the tab must not go to.
    web_url: 'https://books.example.com/web/connect?token=pair-tok&sid=srv-1',
  } satisfies PairToken & { web_url: string };

  // The stubbed window.open stays this block's: the real one is back after each test.
  const realOpen = window.open;
  afterEach(() => {
    window.open = realOpen;
  });

  /** The tab window.open hands back (null: the browser blocked it). */
  function stubOpen(blocked = false) {
    const tab = { opener: {} as unknown, location: { href: '' }, close: vi.fn() };
    const open = vi.fn(() => (blocked ? null : tab));
    vi.stubGlobal('open', open);
    return { tab, open };
  }

  const pairs = (calls: MockRequest[]) =>
    calls.filter((c) => c.method === 'POST' && c.path === '/auth/pair');

  it("opens the book in this origin's web player, signed in as this admin", async () => {
    const { tab, open } = stubOpen();
    const calls = mockFetch(routes(bookDetail(), { 'POST /auth/pair': { body: pairing } }));
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Listen in player' }));
    await waitFor(() => expect(tab.location.href).not.toBe(''));
    // Opened in the click (no pop-up block), cut off from the console.
    expect(open).toHaveBeenCalledWith('', '_blank');
    expect(tab.opener).toBeNull();
    expect(pairs(calls)).toHaveLength(1);
    // The token rides the tab's URL: it asks for two minutes, not ten.
    expect(pairs(calls)[0].body).toEqual({ ttl_seconds: 120 });
    const url = new window.URL(tab.location.href, 'http://admin.test');
    expect(url.origin + url.pathname).toBe('http://admin.test/web/connect');
    expect(Object.fromEntries(url.searchParams)).toEqual({
      token: 'pair-tok',
      sid: 'srv-1',
      uid: '1',
      book: '1',
      path: BOOK_PATH,
    });
    expect(tab.close).not.toHaveBeenCalled();
  });

  it('makes one token however often the button is pressed while it is on its way', async () => {
    const { tab, open } = stubOpen();
    let answer!: (r: MockReply) => void;
    const calls = mockFetch(
      routes(bookDetail(), {
        'POST /auth/pair': () => new Promise<MockReply>((r) => (answer = r)),
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    const listen = await screen.findByRole('button', { name: 'Listen in player' });
    await user.click(listen);
    await waitFor(() => expect(listen).toBeDisabled());
    await user.click(listen);
    expect(open).toHaveBeenCalledTimes(1);
    expect(pairs(calls)).toHaveLength(1);
    answer({ body: pairing });
    await waitFor(() => expect(tab.location.href).not.toBe(''));
    await waitFor(() => expect(listen).toBeEnabled());
  });

  it('closes the tab and says so when no token comes back', async () => {
    const { tab } = stubOpen();
    mockFetch(
      routes(bookDetail(), {
        'POST /auth/pair': { status: 403, body: { error: 'API keys cannot pair a device' } },
      }),
    );
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Listen in player' }));
    expect(await screen.findByText("Couldn't open the player")).toBeInTheDocument();
    expect(tab.close).toHaveBeenCalled();
    expect(tab.location.href).toBe('');
  });

  it('asks for pop-ups when the browser blocks the tab, before any token is made', async () => {
    stubOpen(true);
    const calls = mockFetch(routes(bookDetail(), { 'POST /auth/pair': { body: pairing } }));
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Listen in player' }));
    expect(
      await screen.findByText(
        'The browser blocked the new tab. Allow pop-ups for this site, then try again.',
      ),
    ).toBeInTheDocument();
    expect(pairs(calls)).toHaveLength(0);
  });

  it("isn't offered without the web player", async () => {
    mockFetch(
      routes(bookDetail(), {
        'GET /server': {
          body: { ...serverInfo, capabilities: { ...serverInfo.capabilities, web_player: false } },
        },
      }),
    );
    renderApp(URL);
    await screen.findByRole('heading', { level: 1, name: 'The Way of Kings' });
    // The hero's other actions are there: only this one is missing.
    expect(screen.getByRole('button', { name: 'Compare with community' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Listen in player' })).not.toBeInTheDocument();
  });
});

describe('copy path', () => {
  const FULL_PATH = `/mnt/tank/fiction/${BOOK_PATH}`;

  afterEach(unstubExecCommand);

  async function copyPath() {
    mockFetch(routes(bookDetail()));
    renderApp(URL);
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'More book actions' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Copy path' }));
  }

  it("copies the book's full path on disk and says so", async () => {
    let copied = '';
    stubExecCommand(() => {
      copied = (document.activeElement as HTMLTextAreaElement).value;
      return true;
    });
    await copyPath();
    expect(await screen.findByText('Path copied')).toBeInTheDocument();
    expect(copied).toBe(FULL_PATH);
  });

  it('shows the path to copy by hand when the browser refuses', async () => {
    stubExecCommand(() => false);
    await copyPath();
    const title = await screen.findByText("Couldn't copy. Select it and copy it yourself.");
    // The toast itself carries the path (Files on disk shows it too).
    const toast = title.closest<HTMLElement>('[data-slot="toast"]');
    if (!toast) throw new Error('the title is not inside a toast');
    // A drag across it selects the text instead of swiping the toast away.
    expect(within(toast).getByText(FULL_PATH)).toHaveAttribute('data-base-ui-swipe-ignore');
  });
});
