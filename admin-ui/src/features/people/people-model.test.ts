import type { AuthCode, Device, ListeningRow, ListeningSession, Share } from '@/api/types';
import i18n from '@/i18n';
import {
  currentBook,
  endedKeysToast,
  endKeysWhat,
  dateInputValue,
  datesEdit,
  datesProblem,
  groupDevices,
  inviteReach,
  inviteStatus,
  runsSelfSigned,
  parseAccessChoice,
  ruleLabel,
  shareLabel,
  accessValue,
  sortInvites,
  isLibraryGrant,
  wholeLibraryOf,
} from './people-model';

const now = Date.parse('2026-10-03T12:00:00Z');
const code = (over: Partial<AuthCode>): AuthCode => ({
  id: 1,
  label: 'invite',
  max_uses: 5,
  uses: 0,
  created_at: '2026-10-01T12:00:00Z',
  ...over,
});

describe('inviteStatus', () => {
  it('stays active until it expires or runs out of uses', () => {
    expect(inviteStatus(code({}), now)).toBe('active');
    expect(inviteStatus(code({ uses: 3 }), now)).toBe('active');
    expect(inviteStatus(code({ max_uses: 0, uses: 40 }), now)).toBe('active'); // unlimited
    expect(inviteStatus(code({ uses: 5 }), now)).toBe('usedUp');
    expect(inviteStatus(code({ expires_at: '2026-10-03T11:00:00Z' }), now)).toBe('expired');
    expect(inviteStatus(code({ expires_at: '2026-10-04T11:00:00Z' }), now)).toBe('active');
  });

  it('sorts active invites first, newest first', () => {
    const sorted = sortInvites(
      [
        code({ id: 1, uses: 5, created_at: '2026-10-03T00:00:00Z' }),
        code({ id: 2, created_at: '2026-09-01T00:00:00Z' }),
        code({ id: 3, created_at: '2026-10-02T00:00:00Z' }),
      ],
      now,
    );
    expect(sorted.map((c) => c.id)).toEqual([3, 2, 1]);
  });
});

describe('access', () => {
  const libs = [
    { id: 1, name: 'Fiction', root: '/f', default_view: '', sort_order: 0 },
    { id: 2, name: 'Kids', root: '/k', default_view: '', sort_order: 1 },
  ];
  const whole: Share = {
    id: 9,
    name: 'Library: Kids',
    description: 'Whole library',
    read_only: false,
    paths: [{ library_id: 2, path: '' }],
    whole_library_id: 2,
  };
  // An admin's own share whose only folder is a whole library is still a share.
  const ownWhole: Share = { ...whole, id: 10, name: 'Everything', whole_library_id: undefined };
  const named: Share = {
    id: 4,
    name: 'Cosy mysteries',
    description: '',
    read_only: false,
    paths: [
      { library_id: 1, path: 'Christie' },
      { library_id: 2, path: '' },
    ],
  };

  it('recognizes whole-library grants by the server mark, not their shape', () => {
    expect(wholeLibraryOf(whole)).toBe(2);
    expect(wholeLibraryOf(ownWhole)).toBeUndefined();
    expect(wholeLibraryOf(named)).toBeUndefined();
    expect(isLibraryGrant(whole)).toBe(true);
    expect(isLibraryGrant(ownWhole)).toBe(false);
  });

  it("gives no whole library from a marked grant that lost the library's rule (server#230)", () => {
    const narrowed: Share = { ...whole, paths: [{ library_id: 2, path: 'Gruffalo' }] };
    const empty: Share = { ...whole, paths: [] };
    const otherRoot: Share = { ...whole, paths: [{ library_id: 1, path: '' }] };
    for (const s of [narrowed, empty, otherRoot, { ...whole, paths: undefined }]) {
      expect(wholeLibraryOf(s)).toBeUndefined();
      // Still the server's grant share: listed with the grants, changed from a person's page.
      expect(isLibraryGrant(s)).toBe(true);
    }
    // Its generated name identifies a folder share once its whole-library rule is gone.
    expect(shareLabel(narrowed, i18n.t, libs)).toBe('Folder share (Kids)');
  });

  it('names whole-library grants after their library', () => {
    expect(shareLabel(whole, i18n.t, libs)).toBe('Kids');
    expect(shareLabel(named, i18n.t, libs)).toBe('Cosy mysteries');
    expect(shareLabel(whole, i18n.t)).toBe('Library: Kids');
  });

  it('round-trips access choices', () => {
    expect(parseAccessChoice(accessValue({ kind: 'share', id: 7 }))).toEqual({
      kind: 'share',
      id: 7,
    });
    expect(parseAccessChoice('library:2')).toEqual({ kind: 'library', id: 2 });
    expect(parseAccessChoice('all')).toBeUndefined();
    expect(parseAccessChoice('share:x')).toBeUndefined();
  });

  it('labels rules by library', () => {
    expect(ruleLabel({ library_id: 1, path: 'Christie' }, libs)).toBe('Fiction › Christie');
    expect(ruleLabel({ library_id: 2, path: '' }, libs)).toBe('Kids');
    expect(ruleLabel({ library_id: 7, path: '' }, libs)).toBe('#7');
  });
});

describe('currentBook', () => {
  const row = (over: Partial<ListeningRow>): ListeningRow => ({
    user_id: 2,
    username: 'sam',
    library_id: 1,
    path: 'a',
    title: 'A',
    author: '',
    position: 10,
    duration: 100,
    finished: false,
    updated_at: '2026-10-03T11:55:00Z',
    ...over,
  });

  const rows = [
    row({ path: 'old', updated_at: '2026-09-01T00:00:00Z' }),
    row({ path: 'done', finished: true, updated_at: '2026-10-03T11:59:00Z' }),
    row({ path: 'newest' }),
    row({ user_id: 3, path: 'someone else', updated_at: '2026-10-03T11:59:30Z' }),
  ];

  it("picks the person's newest unfinished book when nothing is live", () => {
    expect(currentBook(rows, [], 2)).toMatchObject({ path: 'newest', live: false });
    expect(currentBook(rows, [], 99)).toBeUndefined();
  });

  it('prefers what they are playing now', () => {
    const live = (over: Partial<ListeningSession>) =>
      ({
        ...row({}),
        state: 'playing',
        last_at: '2026-10-03T11:59:00Z',
        ...over,
      }) as ListeningSession;
    const sessions = [
      live({ path: 'paused', state: 'paused', last_at: '2026-10-03T11:59:50Z' }),
      live({ path: 'playing', position: 42 }),
      live({ user_id: 3, path: 'not theirs' }),
    ];
    expect(currentBook(rows, sessions, 2)).toMatchObject({
      path: 'playing',
      position: 42,
      live: true,
    });
  });
});

describe('progress dates', () => {
  it('reads a moment as the browser day a date input shows', () => {
    const d = new Date(2026, 8, 1, 9, 30);
    expect(dateInputValue(d.toISOString())).toBe('2026-09-01');
    expect(dateInputValue(null)).toBe('');
  });

  it('refuses future dates and a finish before the start', () => {
    expect(datesProblem('2026-09-01', '2026-09-20', '2026-10-04')).toBeUndefined();
    expect(datesProblem('2026-09-01', '', '2026-10-04')).toBeUndefined();
    expect(datesProblem('2026-10-05', '', '2026-10-04')).toBe('progress.dates.future');
    expect(datesProblem('2026-09-20', '2026-09-01', '2026-10-04')).toBe('progress.dates.order');
  });

  it('sends only the dates that changed, null to clear', () => {
    const before = { started: '2026-09-01', finished: '2026-09-20' };
    expect(datesEdit(before, before)).toEqual({});
    expect(datesEdit(before, { started: '', finished: '2026-09-21' })).toEqual({
      started_at: null,
      finished_at: '2026-09-21',
    });
  });
});

describe('end API keys (server#285)', () => {
  it('names what there is to end', () => {
    expect(endKeysWhat(2, 0, false)).toBe('keys');
    expect(endKeysWhat(0, 0, true)).toBe('link');
    expect(endKeysWhat(1, 0, true)).toBe('both');
    expect(endKeysWhat(0, 2, false)).toBe('readers');
    expect(endKeysWhat(1, 1, false)).toBe('several');
    expect(endKeysWhat(0, 1, true)).toBe('several');
  });

  it('says what the server ended, not what the page thought there was', () => {
    const t = i18n.t;
    expect(endedKeysToast(t, { api_keys: 2, reader_tokens: 0, calendar_link: true }, 'sam')).toBe(
      "Ended sam's 2 API keys and calendar link",
    );
    expect(endedKeysToast(t, { api_keys: 1, reader_tokens: 0, calendar_link: false }, 'sam')).toBe(
      "Ended sam's API key",
    );
    expect(endedKeysToast(t, { api_keys: 0, reader_tokens: 0, calendar_link: true }, 'sam')).toBe(
      "Ended sam's calendar link",
    );
    expect(endedKeysToast(t, { api_keys: 0, reader_tokens: 0, calendar_link: false }, 'sam')).toBe(
      'sam had no API keys, e-reader tokens or calendar link left to end',
    );
  });

  it('names e-reader tokens alone, or keys, tokens and links with the rest', () => {
    const t = i18n.t;
    expect(endedKeysToast(t, { api_keys: 0, reader_tokens: 2, calendar_link: false }, 'sam')).toBe(
      "Ended sam's 2 e-reader tokens",
    );
    expect(endedKeysToast(t, { api_keys: 0, reader_tokens: 1, calendar_link: false }, 'sam')).toBe(
      "Ended sam's e-reader token",
    );
    expect(endedKeysToast(t, { api_keys: 1, reader_tokens: 1, calendar_link: false }, 'sam')).toBe(
      "Ended sam's keys, tokens and links",
    );
    expect(
      endedKeysToast(t, { api_keys: 0, reader_tokens: 1, calendar_link: true }, 'admin', true),
    ).toBe('Ended your keys, tokens and links');
    expect(
      endedKeysToast(t, { api_keys: 0, reader_tokens: 3, calendar_link: false }, 'admin', true),
    ).toBe('Ended your 3 e-reader tokens');
  });

  it('says your keys when the admin ended their own', () => {
    const t = i18n.t;
    expect(
      endedKeysToast(t, { api_keys: 2, reader_tokens: 0, calendar_link: true }, 'admin', true),
    ).toBe('Ended your 2 API keys and calendar link');
    expect(
      endedKeysToast(t, { api_keys: 1, reader_tokens: 0, calendar_link: false }, 'admin', true),
    ).toBe('Ended your API key');
    expect(
      endedKeysToast(t, { api_keys: 0, reader_tokens: 0, calendar_link: true }, 'admin', true),
    ).toBe('Ended your calendar link');
    expect(
      endedKeysToast(t, { api_keys: 0, reader_tokens: 0, calendar_link: false }, 'admin', true),
    ).toBe('You had no API keys, e-reader tokens or calendar link left to end');
  });
});

describe('groupDevices', () => {
  it("groups each person's paired devices, leaving API keys out", () => {
    const d = (id: number, user_id: number, kind: 'session' | 'api' = 'session') =>
      ({ id, user_id, kind }) as Device;
    const by = groupDevices([d(1, 2), d(2, 2, 'api'), d(3, 3), d(4, 2)]);
    expect(by?.get(2)?.map((x) => x.id)).toEqual([1, 4]);
    expect(by?.get(3)).toHaveLength(1);
    expect(groupDevices(undefined)).toBeUndefined();
  });
});

describe('inviteReach', () => {
  const none = { loopback: false, home: false, certificate: false };
  it('says nothing for a public name', () => {
    expect(inviteReach('https://books.example.com/connect#code=X')).toEqual(none);
    expect(inviteReach('http://books.example.com:8080/connect#code=X')).toEqual(none);
    expect(inviteReach('not a link')).toEqual(none);
  });
  it('warns that a home address works on the home network only', () => {
    expect(inviteReach('http://192.168.1.20:8080/connect#code=X')).toEqual({ ...none, home: true });
    expect(inviteReach('http://nas.local:8080/connect')).toEqual({ ...none, home: true });
    expect(inviteReach('http://nas:8080/connect')).toEqual({ ...none, home: true });
  });
  it('warns about the certificate of https at an IP address', () => {
    expect(inviteReach('https://192.168.1.20:8443/connect#code=X')).toEqual({
      ...none,
      home: true,
      certificate: 'address',
    });
    expect(inviteReach('https://203.0.113.7/connect')).toEqual({ ...none, certificate: 'address' });
    expect(inviteReach('https://[fd00::5]:8443/connect')).toEqual({
      ...none,
      home: true,
      certificate: 'address',
    });
    // A name with a real certificate is fine, home or not.
    expect(inviteReach('https://nas.local/connect').certificate).toBe(false);
  });
  it('warns about the certificate whenever the server is self-signed, a name too (server#386)', () => {
    expect(inviteReach('https://nas.local:8443/connect', true)).toEqual({
      ...none,
      home: true,
      certificate: 'selfsigned',
    });
    expect(inviteReach('https://books.example.com/connect', true)).toEqual({
      ...none,
      certificate: 'selfsigned',
    });
    // Plain http (home HTTP on the self-signed port) shows no certificate.
    expect(inviteReach('http://nas.local:8443/connect', true).certificate).toBe(false);
    expect(inviteReach('https://localhost:8443/connect', true).certificate).toBe(false);
  });
  it('warns about https at an IP address whatever the TLS mode, and not about a name without self-signed', () => {
    // TLS off behind a proxy with its own certificate, or autocert reached by address.
    expect(inviteReach('https://192.168.1.20/connect', false)).toEqual({
      ...none,
      home: true,
      certificate: 'address',
    });
    expect(inviteReach('https://203.0.113.7:8443/connect', false).certificate).toBe('address');
    expect(inviteReach('https://192.168.1.20:8443/connect', true).certificate).toBe('selfsigned');
    // A name on a server that isn't self-signed has a real certificate.
    expect(inviteReach('https://books.example.com/connect', false).certificate).toBe(false);
    expect(inviteReach('https://nas.local/connect', false).certificate).toBe(false);
    // Plain http at an IP shows no certificate, and localhost is this computer's own.
    expect(inviteReach('http://192.168.1.20:8080/connect', false).certificate).toBe(false);
    expect(inviteReach('https://127.0.0.1:8443/connect', false).certificate).toBe(false);
  });
  it('drops only the self-signed reason behind external HTTPS (server#392)', () => {
    expect(inviteReach('https://books.example.com/connect', true, true).certificate).toBe(false);
    // A proxy reached at an IP address rarely has a certificate browsers trust.
    expect(inviteReach('https://203.0.113.7/connect', true, true).certificate).toBe('address');
    expect(inviteReach('https://192.168.1.20/connect', false, true).certificate).toBe('address');
  });
  it('reads the running TLS mode from the settings, unknown while a change waits for a restart', () => {
    const saved = (tls_mode: 'off' | 'selfsigned' | 'autocert', restart_pending: string[] = []) =>
      ({ network: { tls_mode }, restart_pending }) as Parameters<typeof runsSelfSigned>[0];
    expect(runsSelfSigned(undefined)).toBeUndefined();
    expect(runsSelfSigned(saved('selfsigned'))).toBe(true);
    expect(runsSelfSigned(saved('autocert'))).toBe(false);
    expect(runsSelfSigned(saved('off', ['network.bind']))).toBe(false);
    // Saved but not running yet: only the address is left to go by (inviteReach).
    expect(runsSelfSigned(saved('off', ['network.tls_mode']))).toBeUndefined();
    expect(runsSelfSigned(saved('selfsigned', ['network.tls_mode']))).toBeUndefined();
  });
  it('says localhost reaches only this computer, and nothing else', () => {
    expect(inviteReach('https://localhost:8443/connect')).toEqual({ ...none, loopback: true });
    expect(inviteReach('http://127.0.0.1:8080/connect')).toEqual({ ...none, loopback: true });
  });
});
