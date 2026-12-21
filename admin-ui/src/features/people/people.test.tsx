import { screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { getToken, setToken } from '@/api/token';
import type { AdminUser } from '@/api/types';
import { stubExecCommand, stubShare, unstubExecCommand } from '@/test/clipboard';
import { mockFetch, type MockRoute } from '@/test/fetch-mock';
import {
  activity,
  admin,
  created,
  device,
  fictionGrant,
  invite,
  kidsShare,
  liveSession,
  member,
  sam,
  samDetail,
  serverInfo,
  settings,
  settingsWith,
  users,
} from '@/test/fixtures';
import { renderApp } from '@/test/render-app';
import { signedInRoutes } from '@/test/routes';

function routes(over: Record<string, MockRoute> = {}) {
  return signedInRoutes({
    'GET /admin/users': { body: { users } },
    'GET /admin/users/2': { body: samDetail() },
    'GET /admin/users/1': {
      body: { user: admin, accessible_libraries: [], shares: [], auth_codes: [] },
    },
    'GET /admin/invites': { body: { invites: [invite()] } },
    'GET /admin/shares': { body: { shares: [kidsShare, fictionGrant] } },
    ...over,
  });
}

/** The account the invite tests create. */
const uncleRay = { ...sam, id: 9, username: 'Uncle Ray', last_seen_at: undefined };

/** Opens People > Invite someone and types the new person's name. */
async function inviteUncleRay() {
  renderApp('/people');
  const user = userEvent.setup();
  await user.click(await screen.findByRole('button', { name: 'Invite someone' }));
  const dialog = await screen.findByRole('dialog', { name: 'Invite someone' });
  await user.type(within(dialog).getByLabelText('Their name'), 'Uncle Ray');
  return { user, dialog };
}

beforeEach(() => setToken('stored'));

describe('people', () => {
  it('shows everyone as a card with what they are listening to', async () => {
    mockFetch(
      routes({
        'GET /admin/sessions/live': { body: { sessions: [liveSession()] } },
        'GET /admin/devices': { body: { devices: [device()] } },
      }),
    );
    renderApp('/people');
    const card = await screen.findByRole('link', { name: /^sam/ });
    // sam has a live session on the book the stats fixture has in progress.
    expect(await within(card).findByText('Listening now')).toBeInTheDocument();
    expect(await within(card).findByText("Sam's iPhone")).toBeInTheDocument();
    expect(within(card).getAllByText('Project Hail Mary').length).toBeGreaterThan(0);
    expect(within(card).getByText('Paired devices only')).toBeInTheDocument();
    const me = screen.getByRole('link', { name: /^chris/ });
    expect(within(me).getByText('Admin')).toBeInTheDocument();
    expect(screen.getByText('2 accounts · 1 active this month')).toBeInTheDocument();
  });

  it('says on the card which single sign-on a password-less person signs in with', async () => {
    const calls = mockFetch(
      routes({
        'GET /admin/users': {
          body: {
            users: [
              admin,
              { ...sam, sign_in_provider: 'Keycloak' },
              { ...sam, id: 7, username: 'demo-1', is_demo: true, sign_in_provider: 'Keycloak' },
            ],
          },
        },
      }),
    );
    renderApp('/people');
    const card = await screen.findByRole('link', { name: /^sam/ });
    expect(within(card).getByText('Signs in with Keycloak')).toBeInTheDocument();
    expect(within(card).queryByText('Paired devices only')).toBeNull();
    // A demo account signs in with no provider.
    const demo = screen.getByRole('link', { name: /^demo-1/ });
    expect(within(demo).getByText('Paired devices only')).toBeInTheDocument();
    // From the list itself: no provider status read.
    expect(calls.some((c) => c.path === '/admin/oidc/status')).toBe(false);
  });

  it('invites someone new: account, access and invite in one go, then the QR card', async () => {
    const calls = mockFetch(
      routes({
        'POST /admin/users': { status: 201, body: uncleRay },
        'POST /admin/library-access': { status: 204 },
        'POST /admin/users/9/authcode': { status: 201, body: created },
      }),
    );
    const { user, dialog } = await inviteUncleRay();
    await user.click(await within(dialog).findByRole('radio', { name: /All libraries/ }));
    // A week unless changed.
    expect(within(dialog).getByLabelText('Expires after')).toHaveValue('7');
    await user.click(within(dialog).getByRole('button', { name: 'Create invite' }));

    const ready = await screen.findByRole('dialog', { name: 'Invite ready for Uncle Ray' });
    expect(within(ready).getByRole('img', { name: /QR code/ })).toBeInTheDocument();
    // Named by the host the link uses (the public address), not the one this browser used.
    expect(within(ready).getByText('books.example.com')).toBeInTheDocument();
    expect(within(ready).getByLabelText('Invite link')).toHaveValue(created.invite_url);
    expect(within(ready).getByLabelText('Code')).toHaveValue('ABCD-1234');
    // The server's expiry for the new invite, as a date: it's a record.
    expect(within(ready).getByText(/^Expires [A-Z][a-z]{2} \d+, /)).toBeInTheDocument();

    expect(calls.find((c) => c.method === 'POST' && c.path === '/admin/users')?.body).toEqual({
      username: 'Uncle Ray',
      password: '',
      role: 'user',
    });
    const grants = calls.filter((c) => c.path === '/admin/library-access').map((c) => c.body);
    expect(grants).toEqual([
      { user_id: 9, library_id: 1 },
      { user_id: 9, library_id: 2 },
    ]);
    expect(calls.find((c) => c.path === '/admin/users/9/authcode')?.body).toEqual({
      label: 'invite',
      max_uses: 5,
      ttl_days: 7,
    });
    // The code never travels in a request URL (the QR is drawn in the browser).
    expect(
      calls.every((c) => !c.path.includes('ABCD') && !c.query.toString().includes('ABCD')),
    ).toBe(true);
  });

  it('sets an optional password with the account, checked for length first', async () => {
    const calls = mockFetch(
      routes({
        'POST /admin/users': { status: 201, body: uncleRay },
        'POST /admin/users/9/authcode': { status: 201, body: created },
      }),
    );
    const { user, dialog } = await inviteUncleRay();
    const password = within(dialog).getByLabelText('Password (optional)');
    await user.type(password, 'short');
    await user.click(within(dialog).getByRole('button', { name: 'Create invite' }));
    expect(await within(dialog).findByText(/at least 8 characters/i)).toBeInTheDocument();
    expect(calls.some((c) => c.method === 'POST' && c.path === '/admin/users')).toBe(false);

    await user.clear(password);
    await user.type(password, 'long enough');
    await user.click(within(dialog).getByRole('button', { name: 'Create invite' }));
    await screen.findByRole('dialog', { name: 'Invite ready for Uncle Ray' });
    expect(calls.find((c) => c.method === 'POST' && c.path === '/admin/users')?.body).toEqual({
      username: 'Uncle Ray',
      password: 'long enough',
      role: 'user',
    });
  });

  it('shares the invite, or copies the message where the browser has no share sheet', async () => {
    mockFetch(
      routes({
        'POST /admin/users': { status: 201, body: uncleRay },
        'POST /admin/users/9/authcode': {
          status: 201,
          body: { ...created, invite_url: 'https://192.168.1.20:8443/connect#code=ABCD-1234' },
        },
      }),
    );
    const share = vi.fn().mockResolvedValue(undefined);
    stubShare(share);
    try {
      const { user, dialog } = await inviteUncleRay();
      await user.click(within(dialog).getByRole('button', { name: 'Create invite' }));
      const ready = await screen.findByRole('dialog', { name: 'Invite ready for Uncle Ray' });
      // A home address over https at an IP: both warnings, before it is sent.
      expect(within(ready).getByText('Works on your home network only')).toBeInTheDocument();
      expect(
        within(ready).getByText('Their browser will warn about the certificate'),
      ).toBeInTheDocument();
      await user.click(within(ready).getByRole('button', { name: 'Share' }));
      expect(share).toHaveBeenCalledWith({
        title: 'AudioSilo invite',
        text: expect.stringContaining('Uncle Ray'),
        url: 'https://192.168.1.20:8443/connect#code=ABCD-1234',
      });
      // No share sheet: the message and the link are copied instead.
      stubShare(undefined);
      let copied = '';
      stubExecCommand(() => {
        copied = (document.activeElement as HTMLTextAreaElement).value;
        return true;
      });
      await user.click(within(ready).getByRole('button', { name: 'Share' }));
      expect(await screen.findByText('Invite message copied')).toBeInTheDocument();
      expect(copied).toMatch(
        /Uncle Ray.*\nhttps:\/\/192\.168\.1\.20:8443\/connect#code=ABCD-1234$/s,
      );
    } finally {
      stubShare(undefined);
      unstubExecCommand();
    }
  });

  const SELF_SIGNED =
    'This server uses a self-signed certificate, so their browser will warn about it the first time. They can continue past the warning, or you can give the server a public address with a real certificate.';
  const AT_ADDRESS =
    'The link is https at an IP address, which rarely has a certificate browsers trust. They can continue past the warning, or you can give the server a public address with a real certificate.';
  it.each([
    [
      'a self-signed server, at a name',
      'selfsigned',
      'https://nas.local:8443/connect#code=X',
      SELF_SIGNED,
      false,
    ],
    [
      'an autocert server, at its name',
      'autocert',
      'https://books.example.com/connect#code=X',
      false,
      false,
    ],
    [
      'a self-signed upstream behind an HTTPS proxy',
      'selfsigned',
      'https://books.example.com/connect#code=X',
      false,
      true,
    ],
    [
      'a server behind a proxy, at an IP',
      'off',
      'https://192.168.1.20/connect#code=X',
      AT_ADDRESS,
      false,
    ],
    [
      'a self-signed server, at an IP',
      'selfsigned',
      'https://192.168.1.20:8443/connect#code=X',
      SELF_SIGNED,
      false,
    ],
    [
      'a server behind a proxy, at a name',
      'off',
      'https://books.example.com/connect#code=X',
      false,
      false,
    ],
  ] as const)(
    'warns about the certificate of a self-signed server or an IP address, saying why (%s, server#386)',
    async (_, mode, link, says, externalHTTPS) => {
      mockFetch(
        routes({
          'GET /admin/settings': {
            body: settingsWith({ network: { ...settings.network, tls_mode: mode } }),
          },
          'POST /admin/users': { status: 201, body: uncleRay },
          'POST /admin/users/9/authcode': {
            status: 201,
            body: { ...created, invite_url: link, external_https: externalHTTPS },
          },
        }),
      );
      const { user, dialog } = await inviteUncleRay();
      await user.click(within(dialog).getByRole('button', { name: 'Create invite' }));
      const ready = await screen.findByRole('dialog', { name: 'Invite ready for Uncle Ray' });
      await waitFor(() =>
        expect(
          within(ready).queryByText('Their browser will warn about the certificate') !== null,
        ).toBe(says !== false),
      );
      for (const text of [SELF_SIGNED, AT_ADDRESS]) {
        expect(within(ready).queryByText(text) !== null).toBe(text === says);
      }
    },
  );

  it('explains a name that is already taken', async () => {
    mockFetch(
      routes({
        'POST /admin/users': {
          status: 409,
          body: { error: 'username already taken', code: 'username_taken' },
        },
      }),
    );
    renderApp('/people');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Invite someone' }));
    const dialog = await screen.findByRole('dialog', { name: 'Invite someone' });
    await user.type(within(dialog).getByLabelText('Their name'), 'sam');
    await user.click(within(dialog).getByRole('button', { name: 'Create invite' }));
    expect(await within(dialog).findByText(/Someone already has that name/)).toBeInTheDocument();
  });

  it('signs out an admin who was demoted mid-session', async () => {
    mockFetch(
      routes({
        'GET /admin/users': { status: 403, body: { error: 'forbidden' } },
        'GET /me': (req) => (req.headers.Authorization ? { body: admin } : { status: 401 }),
      }),
    );
    // The first /me (session check) says admin; once the 403 arrives the recheck says member.
    let checks = 0;
    const real = globalThis.fetch;
    vi.stubGlobal('fetch', (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/v1/me') && ++checks > 1) {
        return Promise.resolve(new Response(JSON.stringify(member), { status: 200 }));
      }
      return real(input, init);
    });
    renderApp('/people');
    expect(await screen.findByRole('alert')).toHaveTextContent('not an administrator');
    expect(getToken()).toBeNull();
    vi.unstubAllGlobals();
  });
});

describe('a person', () => {
  it('shows what they can listen to and lets the admin change it', async () => {
    const calls = mockFetch(
      routes({
        'DELETE /admin/share-access': { status: 204 },
        'POST /admin/library-access': { status: 204 },
      }),
    );
    renderApp('/people/user/2?tab=access');
    expect(await screen.findByRole('heading', { level: 1, name: 'sam' })).toBeInTheDocument();
    // The sub bar turns into a breadcrumb back to People.
    expect(screen.getByRole('link', { name: 'Back to People' })).toBeInTheDocument();
    const access = screen.getByRole('region', { name: 'What sam can listen to' });
    expect(within(access).getByText('Cosy mysteries')).toBeInTheDocument();
    expect(within(access).getByText('Fiction › Agatha Christie')).toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(
      within(access).getByRole('button', { name: 'Remove access to Cosy mysteries' }),
    );
    await waitFor(() =>
      expect(calls.find((c) => c.method === 'DELETE')?.body).toEqual({ user_id: 2, share_id: 7 }),
    );

    await user.click(within(access).getByRole('button', { name: 'Give access' }));
    const dialog = await screen.findByRole('dialog', { name: 'Give sam access' });
    await user.click(await within(dialog).findByRole('radio', { name: /Kids/ }));
    await user.click(within(dialog).getByRole('button', { name: 'Give access' }));
    await waitFor(() =>
      expect(calls.find((c) => c.path === '/admin/library-access')?.body).toEqual({
        user_id: 2,
        library_id: 2,
      }),
    );
  });

  it('shows a narrowed library grant as its folders, and offers that library again (server#230)', async () => {
    const narrowed = {
      ...fictionGrant,
      paths: [{ library_id: 1, path: 'Agatha Christie' }],
    };
    const calls = mockFetch(
      routes({
        'GET /admin/users/2': { body: samDetail({ shares: [narrowed] }) },
        'GET /admin/shares': { body: { shares: [kidsShare, { ...narrowed, member_ids: [2] }] } },
        'POST /admin/library-access': { status: 204 },
      }),
    );
    renderApp('/people/user/2?tab=access');
    const access = await screen.findByRole('region', { name: 'What sam can listen to' });
    expect(await within(access).findByText('Folder share (Fiction)')).toBeInTheDocument();
    expect(within(access).getByText('Fiction › Agatha Christie')).toBeInTheDocument();
    expect(within(access).queryByText('Whole library')).not.toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(within(access).getByRole('button', { name: 'Give access' }));
    const dialog = await screen.findByRole('dialog', { name: 'Give sam access' });
    // Fiction isn't granted whole, so it is offered; the grant's share isn't a named share.
    await user.click(await within(dialog).findByRole('radio', { name: /^Fiction/ }));
    expect(within(dialog).queryByRole('radio', { name: /Library: Fiction/ })).toBeNull();
    await user.click(within(dialog).getByRole('button', { name: 'Give access' }));
    await waitFor(() =>
      expect(calls.find((c) => c.path === '/admin/library-access')?.body).toEqual({
        user_id: 2,
        library_id: 1,
      }),
    );
  });

  it('does not offer a library granted whole again', async () => {
    mockFetch(routes({ 'GET /admin/users/2': { body: samDetail({ shares: [fictionGrant] }) } }));
    renderApp('/people/user/2?tab=access');
    const access = await screen.findByRole('region', { name: 'What sam can listen to' });
    expect(await within(access).findByText('Whole library')).toBeInTheDocument();
    await userEvent.setup().click(within(access).getByRole('button', { name: 'Give access' }));
    const dialog = await screen.findByRole('dialog', { name: 'Give sam access' });
    await within(dialog).findByRole('radio', { name: /Kids/ });
    expect(within(dialog).queryByRole('radio', { name: /^Fiction/ })).toBeNull();
  });

  it('makes a password-less member an admin by setting a password in the same step', async () => {
    const calls = mockFetch(
      routes({ 'PATCH /admin/users/2': { body: { ...sam, role: 'admin', has_password: true } } }),
    );
    renderApp('/people/user/2?tab=account');
    const user = userEvent.setup();
    await user.selectOptions(await screen.findByLabelText('Role'), 'admin');
    const dialog = await screen.findByRole('dialog', { name: 'Make sam an admin' });
    await user.type(within(dialog).getByLabelText('New password'), 'short');
    await user.type(within(dialog).getByLabelText('Type it again'), 'short');
    await user.click(within(dialog).getByRole('button', { name: 'Make admin' }));
    expect(await within(dialog).findByText('Use at least 8 characters.')).toBeInTheDocument();
    await user.clear(within(dialog).getByLabelText('New password'));
    await user.clear(within(dialog).getByLabelText('Type it again'));
    await user.type(within(dialog).getByLabelText('New password'), 'long-enough');
    await user.type(within(dialog).getByLabelText('Type it again'), 'long-enough');
    await user.click(within(dialog).getByRole('button', { name: 'Make admin' }));
    expect(await screen.findByText('sam is now an admin')).toBeInTheDocument();
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
      password: 'long-enough',
      role: 'admin',
    });
  });

  it('pairs another device, and closing the invite card leaves no dialog behind', async () => {
    mockFetch(routes({ 'POST /admin/users/2/authcode': { status: 201, body: created } }));
    renderApp('/people/user/2?tab=invites');
    const user = userEvent.setup();
    for (const close of ['Done', 'Close']) {
      await user.click(await screen.findByRole('button', { name: 'Pair a device' }));
      const dialog = await screen.findByRole('dialog', { name: 'Pair a device for sam' });
      expect(within(dialog).getByText(/for sam's next phone/)).toBeInTheDocument();
      await user.click(within(dialog).getByRole('button', { name: 'Create invite' }));
      const ready = await screen.findByRole('dialog', { name: 'Invite ready for sam' });
      await user.click(within(ready).getByRole('button', { name: close }));
      // The form must not come back as a stray popup while the dialog closes.
      await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    }
  });

  it('cancelled while the invite is being made, it opens on the form next time', async () => {
    let answer = () => {};
    const answered = new Promise<void>((resolve) => (answer = resolve));
    mockFetch(
      routes({
        'POST /admin/users/2/authcode': async () => {
          await answered;
          return { status: 201, body: created };
        },
      }),
    );
    renderApp('/people/user/2?tab=invites');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Pair a device' }));
    const dialog = await screen.findByRole('dialog', { name: 'Pair a device for sam' });
    await user.click(within(dialog).getByRole('button', { name: 'Create invite' }));
    await user.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    answer();
    // The invite that lands after Cancel neither brings the dialog back...
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    // ...nor greets the next open in place of the form.
    await user.click(screen.getByRole('button', { name: 'Pair a device' }));
    expect(
      await screen.findByRole('dialog', { name: 'Pair a device for sam' }),
    ).toBeInTheDocument();
  });

  it("doesn't let an admin demote, disable or delete themselves", async () => {
    mockFetch(routes());
    renderApp('/people/user/1?tab=account');
    expect(await screen.findByLabelText('Role')).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Disable account' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Delete account' })).toBeDisabled();
  });

  it('deletes an account after its name is typed, offering to disable instead', async () => {
    const calls = mockFetch(
      routes({
        'DELETE /admin/users/2': { body: { members_deleted: 0, members_kept: 0 } },
      }),
    );
    const { router } = renderApp('/people/user/2?tab=account');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Delete account' }));
    const dialog = await screen.findByRole('dialog', { name: 'Delete sam?' });
    expect(
      within(dialog).getByRole('button', { name: 'Disable the account instead' }),
    ).toBeInTheDocument();
    await user.type(within(dialog).getByRole('textbox'), 'sam');
    await user.click(within(dialog).getByRole('button', { name: 'Delete account' }));
    await waitFor(() => expect(router.state.location.pathname).toBe('/people'));
    const deleted = calls.findIndex((c) => c.method === 'DELETE' && c.path === '/admin/users/2');
    expect(deleted).toBeGreaterThan(-1);
    // The people list reads again; the deleted account is never asked for (ADMIN-09).
    await waitFor(() =>
      expect(calls.slice(deleted).some((c) => c.path === '/admin/users')).toBe(true),
    );
    expect(calls.slice(deleted + 1).some((c) => c.path.startsWith('/admin/users/2'))).toBe(false);
  });

  it('deletes an account behind a proxy that answers the delete with a page', async () => {
    mockFetch(
      routes({
        'DELETE /admin/users/2': {
          raw: '<html>OK</html>',
          headers: { 'content-type': 'text/html' },
        },
      }),
    );
    const { router } = renderApp('/people/user/2?tab=account');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Delete account' }));
    const dialog = await screen.findByRole('dialog', { name: 'Delete sam?' });
    await user.type(within(dialog).getByRole('textbox'), 'sam');
    await user.click(within(dialog).getByRole('button', { name: 'Delete account' }));
    // The plain success toast, with no counts to name, and off their page.
    expect(await screen.findByText('Deleted sam')).toBeInTheDocument();
    await waitFor(() => expect(router.state.location.pathname).toBe('/people'));
  });

  it('disables an account', async () => {
    const calls = mockFetch(
      routes({ 'PATCH /admin/users/2': { body: { ...sam, disabled: true } } }),
    );
    renderApp('/people/user/2?tab=account');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Disable account' }));
    const dialog = await screen.findByRole('dialog', { name: 'Disable sam?' });
    await user.click(within(dialog).getByRole('button', { name: 'Disable account' }));
    expect(await screen.findByText('Disabled sam')).toBeInTheDocument();
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({ disabled: true });
  });

  it('revokes a saved recovery code', async () => {
    const calls = mockFetch(
      routes({
        'GET /admin/users/2': { body: samDetail({ user: { ...sam, has_recovery: true } }) },
        'DELETE /admin/users/2/recovery': { status: 204 },
      }),
    );
    renderApp('/people/user/2?tab=sign-in');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Revoke recovery code' }));
    const dialog = await screen.findByRole('dialog', { name: "Revoke sam's recovery code?" });
    await user.click(within(dialog).getByRole('button', { name: 'Revoke recovery code' }));
    await waitFor(() =>
      expect(calls.some((c) => c.method === 'DELETE' && c.path === '/admin/users/2/recovery')).toBe(
        true,
      ),
    );
  });

  it('counts their devices, and lists their API keys apart', async () => {
    mockFetch(
      routes({
        'GET /admin/devices': {
          body: {
            devices: [
              device(),
              device({ id: 3, kind: 'api', name: 'Home Assistant', client: null }),
            ],
          },
        },
      }),
    );
    renderApp('/people/user/2?tab=devices');
    // The count is devices only, as the person card's devices line counts them.
    expect(await screen.findByRole('tab', { name: /^Devices\s*1$/ })).toBeInTheDocument();
    expect(await screen.findByText("Sam's iPhone")).toBeInTheDocument();
    const keys = screen.getByRole('region', { name: 'API key' });
    expect(within(keys).getByText('Home Assistant')).toBeInTheDocument();
    expect(within(keys).queryByText("Sam's iPhone")).not.toBeInTheDocument();
  });

  it('signs them out everywhere after saying what keeps working (server#281)', async () => {
    const calls = mockFetch(
      routes({
        'GET /admin/devices': {
          body: { devices: [device(), device({ id: 3, kind: 'api', name: 'Home Assistant' })] },
        },
        'POST /admin/users/2/sign-out': { body: { signed_out: 1 } },
      }),
    );
    renderApp('/people/user/2?tab=devices');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Sign out everywhere' }));
    const dialog = await screen.findByRole('dialog', { name: 'Sign sam out everywhere?' });
    expect(
      within(dialog).getByText(/API keys and calendar links keep working/),
    ).toBeInTheDocument();
    // sam has no password: the way back is a new invite.
    expect(within(dialog).getByText(/pairing with a new invite/)).toBeInTheDocument();
    await user.click(within(dialog).getByRole('button', { name: 'Sign out everywhere' }));
    expect(
      await screen.findByText(
        'Signed sam out of 1 device, and any household members signed in on it',
      ),
    ).toBeInTheDocument();
    expect(calls.some((c) => c.method === 'POST' && c.path === '/admin/users/2/sign-out')).toBe(
      true,
    );
  });

  it('ends their API keys and calendar link, saying what it ended (server#285)', async () => {
    const calls = mockFetch(
      routes({
        'GET /admin/users/2': {
          body: samDetail({
            calendar_link: { active: true, created_at: '2026-11-01T10:00:00.000Z' },
          }),
        },
        'GET /admin/devices': {
          body: { devices: [device(), device({ id: 3, kind: 'api', name: 'Home Assistant' })] },
        },
        'POST /admin/users/2/end-keys': {
          body: { api_keys: 1, reader_tokens: 0, calendar_link: true },
        },
      }),
    );
    renderApp('/people/user/2?tab=devices');
    const user = userEvent.setup();
    const link = await screen.findByRole('region', { name: 'Calendar link' });
    expect(within(link).getByText(/follow their upcoming releases/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'End API keys and calendar link' }));
    const dialog = await screen.findByRole('dialog', {
      name: "End sam's API key and calendar link?",
    });
    expect(
      within(dialog).getByText(/^Every API key sam made and their calendar link stop working/),
    ).toBeInTheDocument();
    expect(within(dialog).getByText(/stay signed in/)).toBeInTheDocument();
    await user.click(
      within(dialog).getByRole('button', { name: 'End API keys and calendar link' }),
    );
    expect(await screen.findByText("Ended sam's API key and calendar link")).toBeInTheDocument();
    expect(calls.some((c) => c.method === 'POST' && c.path === '/admin/users/2/end-keys')).toBe(
      true,
    );
    // Their sessions stay: no sign-out was asked for.
    expect(calls.some((c) => c.path === '/admin/users/2/sign-out')).toBe(false);
  });

  it('ends their e-reader tokens alone, naming them (v2.8.0)', async () => {
    const calls = mockFetch(
      routes({
        'GET /admin/users/2': {
          body: samDetail({ calendar_link: { active: false }, reader_tokens: 2 }),
        },
        'GET /admin/devices': { body: { devices: [device()] } },
        'POST /admin/users/2/end-keys': {
          body: { api_keys: 0, reader_tokens: 2, calendar_link: false },
        },
      }),
    );
    renderApp('/people/user/2?tab=devices');
    const user = userEvent.setup();
    const readers = await screen.findByRole('region', { name: 'E-reader tokens' });
    expect(within(readers).getByText(/2 e-reader tokens let KOReader sync/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'End e-reader tokens' }));
    const dialog = await screen.findByRole('dialog', { name: "End sam's 2 e-reader tokens?" });
    expect(
      within(dialog).getByText(/^Every e-reader token sam made stops working at once/),
    ).toBeInTheDocument();
    expect(within(dialog).queryByText(/API key/)).not.toBeInTheDocument();
    await user.click(within(dialog).getByRole('button', { name: 'End e-reader tokens' }));
    expect(await screen.findByText("Ended sam's 2 e-reader tokens")).toBeInTheDocument();
    expect(calls.some((c) => c.method === 'POST' && c.path === '/admin/users/2/end-keys')).toBe(
      true,
    );
  });

  it('names keys, tokens and links when they have e-reader tokens and more', async () => {
    mockFetch(
      routes({
        'GET /admin/users/2': {
          body: samDetail({ calendar_link: { active: true }, reader_tokens: 1 }),
        },
        'GET /admin/devices': {
          body: { devices: [device(), device({ id: 3, kind: 'api', name: 'Home Assistant' })] },
        },
      }),
    );
    renderApp('/people/user/2?tab=devices');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'End keys, tokens and links' }));
    const dialog = await screen.findByRole('dialog', { name: "End sam's keys, tokens and links?" });
    expect(
      within(dialog).getByText(/^Every API key, e-reader token and calendar link sam has/),
    ).toBeInTheDocument();
  });

  it('offers End calendar link alone when they have no API key', async () => {
    mockFetch(
      routes({
        'GET /admin/users/2': { body: samDetail({ calendar_link: { active: true } }) },
        'GET /admin/devices': { body: { devices: [device()] } },
      }),
    );
    renderApp('/people/user/2?tab=devices');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'End calendar link' }));
    // The dialog names the link alone: they have no key to end.
    const dialog = await screen.findByRole('dialog', { name: "End sam's calendar link?" });
    expect(
      within(dialog).getByText(/^sam's calendar link stops working at once\..*a new link\.$/),
    ).toBeInTheDocument();
    expect(within(dialog).queryByText(/API key/)).not.toBeInTheDocument();
  });

  it('names the keys alone in End API keys when they have no calendar link', async () => {
    mockFetch(
      routes({
        'GET /admin/users/2': { body: samDetail({ calendar_link: { active: false } }) },
        'GET /admin/devices': {
          body: { devices: [device(), device({ id: 3, kind: 'api', name: 'Home Assistant' })] },
        },
      }),
    );
    renderApp('/people/user/2?tab=devices');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'End API keys' }));
    const dialog = await screen.findByRole('dialog', { name: "End sam's API key?" });
    expect(
      within(dialog).getByText(/^Every API key sam made stops working at once\..*new keys\.$/),
    ).toBeInTheDocument();
    expect(within(dialog).queryByText(/calendar link/)).not.toBeInTheDocument();
  });

  it('says your keys in the End keys dialog and toast for your own account', async () => {
    mockFetch(
      routes({
        'GET /admin/users/1': {
          body: {
            user: admin,
            accessible_libraries: [],
            shares: [],
            auth_codes: [],
            calendar_link: { active: true },
          },
        },
        'GET /admin/devices': {
          body: {
            devices: [
              device({ id: 9, user_id: 1, username: 'admin', name: 'Console', current: true }),
              device({ id: 3, user_id: 1, username: 'admin', kind: 'api', name: 'Home Assistant' }),
            ],
          },
        },
        'POST /admin/users/1/end-keys': {
          body: { api_keys: 1, reader_tokens: 0, calendar_link: true },
        },
      }),
    );
    renderApp('/people/user/1?tab=devices');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'End API keys and calendar link' }));
    const dialog = await screen.findByRole('dialog', {
      name: 'End your API key and calendar link?',
    });
    expect(
      within(dialog).getByText(/^Every API key you made and your calendar link stop working/),
    ).toBeInTheDocument();
    await user.click(
      within(dialog).getByRole('button', { name: 'End API keys and calendar link' }),
    );
    expect(await screen.findByText('Ended your API key and calendar link')).toBeInTheDocument();
  });

  it('offers no End API keys with nothing to end', async () => {
    mockFetch(
      routes({
        'GET /admin/users/2': { body: samDetail({ calendar_link: { active: false } }) },
        'GET /admin/devices': { body: { devices: [device()] } },
      }),
    );
    renderApp('/people/user/2?tab=devices');
    expect(await screen.findByText("Sam's iPhone")).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /^End / })).not.toBeInTheDocument();
    expect(screen.queryByRole('region', { name: 'Calendar link' })).not.toBeInTheDocument();
    expect(screen.queryByRole('region', { name: 'E-reader tokens' })).not.toBeInTheDocument();
  });

  it("offers no sign out everywhere when the console's own session is the only one", async () => {
    mockFetch(
      routes({
        'GET /admin/devices': {
          body: {
            devices: [
              device({ id: 9, user_id: 1, username: 'admin', name: 'Console', current: true }),
            ],
          },
        },
      }),
    );
    renderApp('/people/user/1?tab=devices');
    expect(await screen.findByText('Console')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Sign out everywhere' })).not.toBeInTheDocument();
  });

  it("says a kid's owner signs them in again after signing them out everywhere", async () => {
    const kid: AdminUser = {
      ...sam,
      managed_by: { id: 1, username: 'chris', display_name: '' },
      member_kind: 'kid',
      member_access: 'all',
      can_add_members: false,
    };
    mockFetch(
      routes({
        'GET /admin/users/2': { body: samDetail({ user: kid, auth_codes: [] }) },
        'GET /admin/devices': { body: { devices: [device()] } },
      }),
    );
    renderApp('/people/user/2?tab=devices');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Sign out everywhere' }));
    const dialog = await screen.findByRole('dialog', { name: 'Sign sam out everywhere?' });
    expect(
      within(dialog).getByText(/chris signs them in again from the player/),
    ).toBeInTheDocument();
    expect(within(dialog).queryByText(/password/)).not.toBeInTheDocument();
  });

  it('says a password change signs them out, and refreshes their devices (server#281)', async () => {
    const calls = mockFetch(
      routes({
        'GET /admin/users/2': { body: samDetail({ user: { ...sam, has_password: true } }) },
        'PATCH /admin/users/2': { body: { ...sam, has_password: true } },
      }),
    );
    const devicesReads = () =>
      calls.filter((c) => c.method === 'GET' && c.path === '/admin/devices').length;
    renderApp('/people/user/2?tab=sign-in');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Change password' }));
    const dialog = await screen.findByRole('dialog', { name: "Change sam's password" });
    expect(
      within(dialog).getByText(/Their phones, tablets and browsers are signed out/),
    ).toBeInTheDocument();
    // server#285: members signed in on those devices end with them, and
    // server#361: so do the keys and calendar links the members made there.
    expect(
      within(dialog).getByText(
        /Household members signed in on those devices are signed out too, and the API keys and calendar links they made there stop working/,
      ),
    ).toBeInTheDocument();
    await waitFor(() => expect(devicesReads()).toBeGreaterThan(0));
    const before = devicesReads();
    await user.type(within(dialog).getByLabelText('New password'), 'a-long-password');
    await user.type(within(dialog).getByLabelText('Type it again'), 'a-long-password');
    await user.click(within(dialog).getByRole('button', { name: 'Save password' }));
    expect(await screen.findByText("Saved sam's password")).toBeInTheDocument();
    await waitFor(() => expect(devicesReads()).toBeGreaterThan(before));
  });

  it('says a first password signs nobody out', async () => {
    mockFetch(routes());
    renderApp('/people/user/2?tab=sign-in');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Set a password' }));
    const dialog = await screen.findByRole('dialog', { name: 'Set a password for sam' });
    expect(within(dialog).getByText(/Paired devices stay signed in/)).toBeInTheDocument();
    expect(within(dialog).queryByText(/signed out/)).not.toBeInTheDocument();
  });

  it('says your own password change keeps this console signed in', async () => {
    mockFetch(routes());
    renderApp('/people/user/1?tab=sign-in');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: 'Change password' }));
    const dialog = await screen.findByRole('dialog', { name: "Change chris's password" });
    expect(within(dialog).getByText(/This console stays signed in/)).toBeInTheDocument();
  });

  it('404s an unknown person', async () => {
    mockFetch(
      routes({ 'GET /admin/users/99': { status: 404, body: { error: 'user not found' } } }),
    );
    renderApp('/people/user/99');
    expect(
      await screen.findByRole('heading', { name: "There's nothing here" }),
    ).toBeInTheDocument();
  });
});

describe('invites', () => {
  it('lists active invites and rotates one to show the fresh code', async () => {
    const calls = mockFetch(
      routes({
        'GET /admin/invites': {
          body: {
            invites: [
              invite(),
              invite({ id: 32, uses: 5, username: 'maya', user_id: 3 }), // used up
            ],
          },
        },
        'POST /admin/authcodes/31/rotate': { body: created },
        'GET /server': { body: { ...serverInfo, name: 'Tank' } },
      }),
    );
    renderApp('/people/invites');
    const table = await screen.findByRole('table');
    expect(within(table).getByText('sam')).toBeInTheDocument();
    expect(within(table).queryByText('maya')).not.toBeInTheDocument(); // used up: under All
    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: 'All · 2' }));
    expect(within(screen.getByRole('table')).getByText('maya')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: "Rotate sam's invite" }));
    const ready = await screen.findByRole('dialog', { name: 'Invite ready for sam' });
    expect(within(ready).getByLabelText('Code')).toHaveValue('ABCD-1234');
    // A server the admin has named is called by that name, not its address.
    expect(within(ready).getByText('Tank')).toBeInTheDocument();
    expect(calls.some((c) => c.method === 'POST' && c.path === '/admin/authcodes/31/rotate')).toBe(
      true,
    );
  });

  it('revokes an invite after saying what happens to the account and paired devices', async () => {
    const calls = mockFetch(routes({ 'DELETE /admin/authcodes/31': { status: 204 } }));
    renderApp('/people/invites');
    const user = userEvent.setup();
    await user.click(await screen.findByRole('button', { name: "Revoke sam's invite" }));
    const dialog = await screen.findByRole('dialog', { name: "Revoke sam's invite?" });
    expect(
      within(dialog).getByText(/sam's account stays, and devices already paired stay signed in/),
    ).toBeInTheDocument();
    await user.click(within(dialog).getByRole('button', { name: 'Revoke' }));
    await waitFor(() =>
      expect(calls.some((c) => c.method === 'DELETE' && c.path === '/admin/authcodes/31')).toBe(
        true,
      ),
    );
  });

  it('shows an empty state', async () => {
    mockFetch(routes({ 'GET /admin/invites': { body: { invites: [] } } }));
    renderApp('/people/invites');
    expect(await screen.findByRole('heading', { name: 'No invites yet' })).toBeInTheDocument();
  });
});

describe('devices', () => {
  it('lists every device and signs one out after confirming; the console itself is locked', async () => {
    const calls = mockFetch(
      routes({
        'GET /admin/devices': {
          body: {
            devices: [
              device(),
              device({
                id: 1,
                user_id: 1,
                username: 'chris',
                name: 'admin-web',
                current: true,
                client: { app: 'AudioSilo Admin', version: '', platform: 'web' },
              }),
              device({ id: 3, kind: 'api', name: 'Home Assistant', client: null }),
            ],
          },
        },
        'DELETE /admin/devices/7': { status: 204 },
      }),
    );
    renderApp('/people/devices');
    expect(await screen.findByText("Sam's iPhone")).toBeInTheDocument();
    expect(screen.getByText(/AudioSilo 1.4.2 · iOS · last seen/)).toBeInTheDocument();
    expect(screen.getByText(/Admin console/)).toBeInTheDocument();
    expect(screen.getByText('This device')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Sign out admin-web (chris)' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Sign out Home Assistant (sam)' })).toHaveTextContent(
      'Revoke',
    );

    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: "Sign out Sam's iPhone (sam)" }));
    const dialog = await screen.findByRole('dialog', { name: "Sign out sam's Sam's iPhone?" });
    await user.click(within(dialog).getByRole('button', { name: 'Sign out' }));
    await waitFor(() =>
      expect(calls.some((c) => c.method === 'DELETE' && c.path === '/admin/devices/7')).toBe(true),
    );
  });

  it("says what another developer's app can show, not our own player", async () => {
    const other = { app: 'Earmark', version: '1.0.0', platform: 'ios' };
    const both = ['podcasts', 'narration-ebooks'];
    mockFetch(
      routes({
        'GET /admin/devices': {
          body: {
            devices: [
              device({ accepts: both }),
              device({ id: 8, name: 'all', client: other, accepts: both }),
              device({ id: 9, name: 'one', client: other, accepts: ['podcasts', 'later'] }),
              device({ id: 10, name: 'none', client: other }),
            ],
          },
        },
      }),
    );
    renderApp('/people/devices');
    expect(
      await screen.findByText(
        /^Earmark 1.0.0 · iOS · can show podcasts and ebooks made from the narration · last seen/,
      ),
    ).toBeInTheDocument();
    expect(
      screen.getByText(/^Earmark 1.0.0 · iOS · can show podcasts · last seen/),
    ).toBeInTheDocument();
    expect(screen.getByText(/^Earmark 1.0.0 · iOS · last seen/)).toBeInTheDocument();
    expect(screen.getByText(/^AudioSilo 1.4.2 · iOS · last seen/)).toBeInTheDocument();
  });

  it('has an empty state', async () => {
    mockFetch(routes());
    renderApp('/people/devices');
    expect(await screen.findByText('No devices yet')).toBeInTheDocument();
  });
});

describe("a person's listening", () => {
  const year = new Date().getFullYear();
  const progress = [
    {
      library_id: 1,
      path: 'Andy Weir/Project Hail Mary',
      position: 3000,
      duration: 6000,
      finished: false,
      playback_speed: 1,
      version: 3,
      device_id: 'iphone',
      updated_at: '',
      title: 'Project Hail Mary',
      author: 'Andy Weir',
      started_at: `${year}-01-05T10:00:00Z`,
      finished_at: null,
    },
    {
      library_id: 1,
      path: 'Martha Wells/All Systems Red',
      position: 100,
      duration: 100,
      finished: true,
      playback_speed: 1,
      version: 2,
      device_id: 'iphone',
      updated_at: `${year}-01-02T10:00:00Z`,
      title: 'All Systems Red',
      author: 'Martha Wells',
      started_at: `${year}-01-01T10:00:00Z`,
      finished_at: `${year}-01-02T10:00:00Z`,
    },
  ];

  function listeningRoutes(over: Record<string, MockRoute> = {}) {
    // Saved as the test runs ("saved now" reads under a minute), not as the
    // file loaded: a loaded run's screen preload and earlier tests take longer.
    const fresh = [{ ...progress[0], updated_at: new Date().toISOString() }, progress[1]];
    return routes({
      'GET /admin/users/2/progress': { body: { progress: fresh } },
      'GET /admin/sessions': { body: { sessions: [liveSession()], next_before: null } },
      'GET /admin/devices': { body: { devices: [device()] } },
      // sam's own days this year (5h: the fixture's per-day share for user 2).
      'GET /admin/listening': (req) => {
        expect(req.query.get('user_id')).toBe('2');
        return {
          body: {
            ...activity(),
            days: activity().days.map((d) => ({
              ...d,
              listened: d.by_user.find((u) => u.user_id === 2)!.listened,
              by_user: d.by_user.filter((u) => u.user_id === 2),
            })),
          },
        };
      },
      'PATCH /admin/libraries/1/progress': (req) => ({
        body: { progress: { ...fresh[0], ...(req.body as object) } },
      }),
      ...over,
    });
  }

  it('shows their year, what they are in the middle of, what they finished and recent sessions', async () => {
    mockFetch(listeningRoutes());
    renderApp('/people/user/2');
    expect(await screen.findByText(`sam's listening year · ${year}`)).toBeInTheDocument();
    expect(await screen.findByText('5h')).toBeInTheDocument();
    const inProgress = await screen.findByRole('region', { name: 'In progress' });
    expect(within(inProgress).getByText('50% · saved now')).toBeInTheDocument();
    const finished = screen.getByRole('region', { name: 'Finished' });
    expect(within(finished).getByText(/Started .* · Finished/)).toBeInTheDocument();
    expect(await screen.findByRole('region', { name: 'Recent sessions' })).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: /Devices/ })).toHaveTextContent('1');
  });

  it('marks a book finished, with Undo putting the position back', async () => {
    const calls = mockFetch(listeningRoutes());
    renderApp('/people/user/2');
    const user = userEvent.setup();
    const inProgress = await screen.findByRole('region', { name: 'In progress' });
    await user.click(
      await within(inProgress).findByRole('button', {
        name: 'Progress actions for sam on Project Hail Mary',
      }),
    );
    await user.click(await screen.findByRole('menuitem', { name: 'Mark as finished' }));
    await waitFor(() => {
      const patch = calls.find((c) => c.method === 'PATCH');
      expect(patch?.query.get('user_id')).toBe('2');
      expect(patch?.query.get('path')).toBe('Andy Weir/Project Hail Mary');
      expect(patch?.body).toEqual({ finished: true });
    });
    await user.click(await screen.findByRole('button', { name: 'Undo' }));
    await waitFor(() =>
      expect(calls.filter((c) => c.method === 'PATCH').at(-1)?.body).toEqual({
        finished: false,
        position: 3000,
      }),
    );
  });

  it('edits the dates, sending only what changed', async () => {
    const calls = mockFetch(listeningRoutes());
    renderApp('/people/user/2');
    const user = userEvent.setup();
    const finished = await screen.findByRole('region', { name: 'Finished' });
    await user.click(
      await within(finished).findByRole('button', {
        name: 'Progress actions for sam on All Systems Red',
      }),
    );
    await user.click(await screen.findByRole('menuitem', { name: 'Edit dates…' }));
    const dialog = await screen.findByRole('dialog');
    const started = within(dialog).getByLabelText('Started on');
    expect(started).toHaveValue(`${year}-01-01`);
    await user.clear(started);
    await user.click(within(dialog).getByRole('button', { name: 'Save dates' }));
    await waitFor(() =>
      expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({ started_at: null }),
    );
  });

  it("says when the person can't see the book", async () => {
    mockFetch(
      listeningRoutes({
        'PATCH /admin/libraries/1/progress': {
          status: 409,
          body: { error: 'no access', code: 'no_access' },
        },
      }),
    );
    renderApp('/people/user/2');
    const user = userEvent.setup();
    const inProgress = await screen.findByRole('region', { name: 'In progress' });
    await user.click(
      await within(inProgress).findByRole('button', {
        name: 'Progress actions for sam on Project Hail Mary',
      }),
    );
    await user.click(await screen.findByRole('menuitem', { name: 'Mark as finished' }));
    expect(
      await screen.findByText("This person can't see that book. Give them access first."),
    ).toBeInTheDocument();
  });
});
