import { describe, expect, it } from 'vitest';
import i18n from '@/i18n';
import type { AuditEvent } from '@/api/types';
import { actionText, detailLines, valueText } from './audit-model';

// A translator that shows which key was asked for (and the default when given).
const known = new Set(['audit.enum.password.set', 'audit.enum.role.admin']);
const t = (key: string, opts?: Record<string, unknown>) => {
  if (known.has(key)) return key;
  if (opts && 'defaultValue' in opts) {
    return key === 'audit.action.user.update' ? 'Changed an account' : String(opts.defaultValue);
  }
  if (key === 'audit.value.change') return `${String(opts?.from)} → ${String(opts?.to)}`;
  if (key === 'audit.value.more') return `and ${String(opts?.n)} more`;
  if (key === 'audit.action.other') return `Other: ${String(opts?.action)}`;
  return key.split('.').pop() ?? key;
};
const fmt = {
  number: (n: number) => n.toLocaleString('en'),
  date: (iso: string) => `date(${iso})`,
  duration: (s: number) => (s > 0 ? `${s}s` : ''),
};

const ev = (action: string, details: Record<string, unknown>): AuditEvent => ({
  id: 1,
  at: '2026-10-04T15:01:00.000Z',
  actor_id: 1,
  actor_name: 'chris',
  via: 'session',
  action,
  target: 'x',
  details,
});

describe('audit model', () => {
  it('words known actions and names unknown ones', () => {
    expect(actionText(ev('user.update', {}), t)).toBe('Changed an account');
    expect(actionText(ev('future.thing', {}), t)).toBe('Other: future.thing');
  });

  it('formats values', () => {
    expect(valueText(true, t, fmt)).toBe('yes');
    expect(valueText('', t, fmt)).toBe('none');
    expect(valueText([], t, fmt)).toBe('none');
    expect(valueText(['a', 'b'], t, fmt)).toBe('a, b');
    expect(valueText(1200, t, fmt)).toBe('1,200');
  });

  it('lists a settings save as each setting from and to', () => {
    const lines = detailLines(
      ev('settings.update', {
        changes: [
          { setting: 'backups.keep', from: 7, to: 14 },
          { setting: 'network.cors_origins', from: [], to: ['http://localhost:8081'] },
        ],
      }),
      t,
      fmt,
    );
    expect(lines).toEqual([
      { label: 'backups.keep', value: '7 → 14' },
      { label: 'network.cors_origins', value: 'none → http://localhost:8081' },
    ]);
  });

  it('words coded values, keeping an unknown code as is', () => {
    expect(detailLines(ev('user.update', { password: 'set', role: 'admin' }), t, fmt)).toEqual([
      { label: 'password', value: 'audit.enum.password.set' },
      { label: 'role', value: 'audit.enum.role.admin' },
    ]);
    expect(detailLines(ev('library.folder_override', { mode: 'sideways' }), t, fmt)).toEqual([
      { label: 'mode', value: 'sideways' },
    ]);
  });

  it('words issue kinds and backup schedules', () => {
    expect(detailLines(ev('issue.ignore', { kind: 'no_cover', books: 2 }), t, fmt)).toEqual([
      { label: 'kind', value: 'no_cover' },
      { label: 'books', value: '2' },
    ]);
    const [line] = detailLines(
      ev('settings.update', {
        changes: [{ setting: 'backups.schedule', from: 'daily:03:00', to: '' }],
      }),
      t,
      fmt,
    );
    expect(line.value).toBe('daily → off');
  });

  it('words a Bridge job kind by its name, a kind it lacks words for as its code', () => {
    const named = (key: string, opts?: Record<string, unknown>) =>
      key === 'bridge.kind.bridge.verify' ? 'Verify' : t(key, opts);
    expect(detailLines(ev('bridge.job', { kind: 'bridge.verify' }), named, fmt)).toEqual([
      { label: 'kind', value: 'Verify' },
    ]);
    expect(detailLines(ev('bridge.job', { kind: 'podcast.fetch' }), named, fmt)).toEqual([
      { label: 'kind', value: 'podcast.fetch' },
    ]);
  });

  it('names events and writes times', () => {
    expect(
      detailLines(
        ev('notify.create', { events: ['scan_failed'], expires_at: '2026-10-11T17:42:05Z' }),
        t,
        fmt,
      ),
    ).toEqual([
      { label: 'events', value: 'scan_failed' },
      { label: 'expires_at', value: 'date(2026-10-11T17:42:05Z)' },
    ]);
  });

  it('lists a book edit field by field, and paths as the first few and a count', () => {
    expect(
      detailLines(ev('book.edit', { set: { title: 'Dune' }, source: 'community' }), t, fmt),
    ).toEqual([
      { label: 'title', value: 'Dune' },
      { label: 'source', value: 'community' },
    ]);
    expect(
      detailLines(
        ev('share.add_paths', { paths: { count: 12, first: ['Fiction: Dune', 'Kids'] } }),
        t,
        fmt,
      ),
    ).toEqual([{ label: 'paths', value: 'Fiction: Dune, Kids and 10 more' }]);
  });

  it('names the automatic job and its results', () => {
    const tr = i18n.getFixedT('en');
    const event = ev('book.match_auto', { run: 3, mode: 'refresh', books: 4, applied: 3, held: 1 });
    expect(actionText(event, tr)).toBe('Matched newly added books');
    expect(detailLines(event, tr, fmt)).toEqual([
      { label: 'Run', value: '3' },
      { label: 'Operation', value: 'Refresh matched books' },
      { label: 'Books', value: '4' },
      { label: 'Books filled in', value: '3' },
      { label: 'Held for review', value: '1' },
    ]);
  });

  it('words a bulk match apply in the console language', () => {
    const tr = i18n.getFixedT('en');
    const e = ev('book.match_apply', { run: 3, books: 412, scope: 'fill' });
    expect(actionText(e, tr)).toBe('Applied community matches');
    expect(detailLines(e, tr, fmt)).toEqual([
      { label: 'Run', value: '3' },
      { label: 'Books', value: '412' },
      { label: 'What to write', value: "Fill in what's missing" },
    ]);
  });

  it('labels the Audible backup and settings details', () => {
    const tr = i18n.getFixedT('en');
    const all = ev('bridge.audible.backup_all', { account: 'acct0001', queued: 21, skipped: 1 });
    expect(actionText(all, tr)).toBe('Backed up everything from an Audible account');
    expect(detailLines(all, tr, fmt)).toEqual([
      { label: 'Audible account', value: 'acct0001' },
      { label: 'Backups queued', value: '21' },
      { label: 'Titles skipped', value: '1' },
    ]);
    expect(
      detailLines(ev('bridge.audible.backup', { asin: 'B000000001', pending: true }), tr, fmt),
    ).toEqual([
      { label: 'ASIN', value: 'B000000001' },
      { label: 'Waits for its release', value: 'yes' },
    ]);
    expect(
      detailLines(
        ev('bridge.audible.account', {
          policy: 'series',
          template: '{Author}/{Title}',
          sync: true,
        }),
        tr,
        fmt,
      ),
    ).toEqual([
      { label: 'Back up by itself', value: 'New books in series you have' },
      { label: 'Placement template', value: '{Author}/{Title}' },
      { label: 'Sync listening places with Audible', value: 'yes' },
    ]);
    expect(
      detailLines(
        ev('bridge.audible.title', { rejected: true, dest_path: 'A/B.m4b', no_sync: false }),
        tr,
        fmt,
      ),
    ).toEqual([
      { label: 'Not this book', value: 'yes' },
      { label: 'Destination', value: 'A/B.m4b' },
      { label: 'Not synced', value: 'no' },
    ]);
  });

  it('says Automatic for an empty Audible placement', () => {
    const tr = i18n.getFixedT('en');
    expect(
      detailLines(ev('bridge.audible.title', { account: 'acct0001', dest_path: '' }), tr, fmt),
    ).toEqual([
      { label: 'Audible account', value: 'acct0001' },
      { label: 'Destination', value: 'Automatic' },
    ]);
    expect(detailLines(ev('bridge.audible.account', { template: '' }), tr, fmt)).toEqual([
      { label: 'Placement template', value: 'Automatic' },
    ]);
    // Elsewhere an empty value is still none.
    expect(detailLines(ev('settings.save', { template: '' }), tr, fmt)).toEqual([
      { label: 'Placement template', value: 'none' },
    ]);
  });

  it('words an answer to the support card', () => {
    const tr = i18n.getFixedT('en');
    const snooze = ev('settings.support', {
      choice: 'snoozed',
      returns_at: '2027-04-09T10:00:00Z',
    });
    expect(actionText(snooze, tr)).toBe('Answered the support card');
    expect(detailLines(snooze, tr, fmt)).toEqual([
      { label: 'Answer', value: 'Not now' },
      { label: 'Shows again', value: 'date(2027-04-09T10:00:00Z)' },
    ]);
    expect(detailLines(ev('settings.support', { choice: 'donated' }), tr, fmt)).toEqual([
      { label: 'Answer', value: "I've donated" },
    ]);
  });

  it('words imports: the source by name and listening as a length', () => {
    const tr = i18n.getFixedT('en');
    const start = ev('import.start', { import: 7, source: 'abs' });
    expect(actionText(start, tr)).toBe('Started an import');
    expect(detailLines(start, tr, fmt)).toEqual([
      { label: 'Import', value: '7' },
      { label: 'From', value: 'Audiobookshelf' },
    ]);
    const apply = ev('import.apply', { import: 7, sessions: 1204, listened: 98_280 });
    expect(actionText(apply, tr)).toBe('Applied an import');
    expect(detailLines(apply, tr, fmt)).toEqual([
      { label: 'Import', value: '7' },
      { label: 'Sessions', value: '1,204' },
      { label: 'Listened', value: '98280s' },
    ]);
    expect(detailLines(ev('import.apply', { listened: 0 }), tr, fmt)).toEqual([
      { label: 'Listened', value: 'none' },
    ]);
    expect(actionText(ev('import.undo', { import: 7 }), tr)).toBe('Undid an import');
  });

  it('words household member events and the member fields of an account change', () => {
    const tr = i18n.getFixedT('en');
    const create = ev('member.create', {
      member: 'evie',
      kind: 'kid',
      access: 'collections',
      sign_in_here: true,
    });
    expect(actionText(create, tr)).toBe('Added a household member');
    expect(detailLines(create, tr, fmt)).toEqual([
      { label: 'Member', value: 'evie' },
      { label: 'Kind', value: 'kid' },
      { label: 'Access', value: 'shared collections' },
      { label: "Signed in on the owner's device", value: 'yes' },
    ]);
    expect(actionText(ev('member.device_revoke', {}), tr)).toBe(
      "Signed out a household member's device",
    );
    const readerRevoke = ev('member.reader_revoke', { member: 'evie', token_id: 41 });
    expect(actionText(readerRevoke, tr)).toBe("Ended a household member's e-reader token");
    expect(detailLines(readerRevoke, tr, fmt)).toEqual([
      { label: 'Member', value: 'evie' },
      { label: 'E-reader token', value: '41' },
    ]);
    const update = ev('user.update', {
      managed_by: 'adam',
      member_kind: 'grownup',
      member_access: 'all',
      can_add_members: false,
    });
    expect(detailLines(update, tr, fmt)).toEqual([
      { label: 'Managed by', value: 'adam' },
      { label: 'Kid or grown-up', value: 'grown-up' },
      { label: 'What they can listen to', value: 'everything their owner can listen to' },
      { label: 'Can add household members', value: 'no' },
    ]);
    expect(
      detailLines(ev('user.delete', { members_deleted: 1, members_kept: ['ellis'] }), tr, fmt),
    ).toEqual([
      { label: 'Household members deleted', value: '1' },
      { label: 'Household members kept', value: 'ellis' },
    ]);
  });

  it('words a one-book edit, a library by name, a LibriVox project and ids ungrouped (server#674)', () => {
    const tr = i18n.getFixedT('en');
    expect(actionText(ev('book.bulk_edit', { books: 1, merged: ['J. L. Mullins'] }), tr)).toBe(
      'Edited a book',
    );
    expect(actionText(ev('book.bulk_edit', { books: 2 }), tr)).toBe('Edited several books');
    const names = { ...fmt, library: (id: number) => (id === 1 ? 'Audiobooks' : undefined) };
    expect(
      detailLines(
        ev('bridge.job', { job: 5963, kind: 'librivox.fetch', library: 1, librivox_id: 5349 }),
        tr,
        names,
      ),
    ).toEqual([
      { label: 'Job', value: '5963' },
      { label: 'Kind', value: tr('bridge.kind.librivox.fetch') },
      { label: 'Library', value: 'Audiobooks' },
      { label: 'Recording', value: 'LibriVox project 5349' },
    ]);
    // A library the console doesn't have (deleted since) reads as its id; a
    // share's library is a name already; library_id reads as Library.
    expect(detailLines(ev('bridge.job', { library_id: 1204 }), tr, names)).toEqual([
      { label: 'Library', value: '1204' },
    ]);
    expect(detailLines(ev('share.grant', { library: 'Kids' }), tr, names)).toEqual([
      { label: 'Library', value: 'Kids' },
    ]);
    // A count is still grouped.
    expect(detailLines(ev('book.match_apply', { books: 1200 }), tr, names)).toEqual([
      { label: 'Books', value: '1,200' },
    ]);
  });

  it('words a password reset from the command line', () => {
    const tr = i18n.getFixedT('en');
    const e = {
      ...ev('user.password_reset_cli', { sessions_ended: 3, auth_code_revoked: true }),
      via: 'system' as const,
      actor_id: null,
      actor_name: '',
      target: 'chris',
    };
    expect(actionText(e, tr)).toBe('Reset an admin password from the command line');
    expect(detailLines(e, tr, fmt)).toEqual([
      { label: 'Sessions signed out', value: '3' },
      { label: 'Printed auth code ended', value: 'yes' },
    ]);
  });

  it('words a printed auth code ended by a command-line reset that set no password', () => {
    const tr = i18n.getFixedT('en');
    const e = {
      ...ev('user.auth_code_revoked_cli', {}),
      via: 'system' as const,
      actor_id: null,
      actor_name: '',
      target: 'chris',
    };
    expect(actionText(e, tr)).toBe(
      "Ended the printed auth code from the command line (the new password wasn't set)",
    );
    expect(detailLines(e, tr, fmt)).toEqual([]);
  });
});
