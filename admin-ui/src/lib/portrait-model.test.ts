import { ApiError } from '@/api/client';
import type { PersonPortraits } from '@/api/types';
import {
  findPortraits,
  firstPortrait,
  indexPortraits,
  portraitChoices,
  portraitSize,
  portraitVersions,
} from './portrait-model';

const fry: PersonPortraits = {
  name: 'Stephen Fry',
  role: 'narrator',
  person_id: 'p1',
  portraits: { flat: 'f1', engraved: 'e1' },
};

describe('findPortraits', () => {
  const index = indexPortraits({
    people: [fry, { ...fry, role: 'author', person_id: 'p2', portraits: { painted: 'x' } }],
  });

  it('finds a person by exact name and role', () => {
    expect(findPortraits(index, 'Stephen Fry', 'narrator')?.person_id).toBe('p1');
    expect(findPortraits(index, 'Stephen Fry', 'author')?.person_id).toBe('p2');
  });

  it('finds nobody for another spelling, another role, or no index', () => {
    expect(findPortraits(index, 'stephen fry', 'narrator')).toBeUndefined();
    expect(
      findPortraits(indexPortraits({ people: [fry] }), 'Stephen Fry', 'author'),
    ).toBeUndefined();
    expect(findPortraits(undefined, 'Stephen Fry', 'narrator')).toBeUndefined();
  });
});

describe('portraitChoices', () => {
  it('orders the styles painted, engraved, flat, skipping one with no version', () => {
    expect(portraitChoices(fry)).toEqual([
      { style: 'engraved', v: 'e1' },
      { style: 'flat', v: 'f1' },
    ]);
    expect(
      portraitChoices({ ...fry, portraits: { flat: 'f', painted: 'p', engraved: 'e' } }).map(
        (c) => c.style,
      ),
    ).toEqual(['painted', 'engraved', 'flat']);
  });

  it('keys the versions so a replaced portrait is a new key', () => {
    expect(portraitVersions({ ...fry, portraits: { ...fry.portraits, flat: 'f2' } })).not.toBe(
      portraitVersions(fry),
    );
  });
});

describe('portraitSize', () => {
  it('picks the smallest thumbnail at least the rendered size in device pixels', () => {
    expect(portraitSize(46, 1)).toBe(96);
    expect(portraitSize(46, 2)).toBe(96);
    expect(portraitSize(46, 3)).toBe(160);
    expect(portraitSize(148, 1)).toBe(160);
    expect(portraitSize(148, 2)).toBe(320);
    expect(portraitSize(160, 2)).toBe(320);
  });

  it('takes the largest when none is big enough, and reads a missing ratio as 1', () => {
    expect(portraitSize(148, 5)).toBe(640);
    expect(portraitSize(148, 0)).toBe(160);
  });
});

describe('firstPortrait', () => {
  const choices = portraitChoices({
    ...fry,
    portraits: { painted: 'p', engraved: 'e', flat: 'f' },
  });

  it('starts from a later style, and is null when none can be had', async () => {
    const load = vi.fn(async (c: { style: string }) => `img:${c.style}`);
    expect(await firstPortrait(choices, 2, load)).toEqual({ src: 'img:flat', at: 2 });
    expect(await firstPortrait(choices, 3, load)).toBeNull();
    const gone = vi.fn(async () => Promise.reject(new ApiError(404, 'no such portrait')));
    expect(await firstPortrait(choices, 0, gone)).toBeNull();
    expect(gone).toHaveBeenCalledTimes(3);
  });

  it('fails, rather than answering null, when a style failed only for now', async () => {
    const busy = new ApiError(502, 'unavailable', 'cover_unavailable');
    const load = vi.fn(async (c: { style: string }) =>
      Promise.reject(c.style === 'engraved' ? busy : new ApiError(404, 'no such portrait')),
    );
    await expect(firstPortrait(choices, 0, load)).rejects.toBe(busy);
    expect(load).toHaveBeenCalledTimes(3);
    const offline = new TypeError('Failed to fetch');
    await expect(firstPortrait(choices, 0, async () => Promise.reject(offline))).rejects.toBe(
      offline,
    );
  });

  it('stops at once when given up on', async () => {
    const ctl = new AbortController();
    const load = vi.fn(async () => {
      ctl.abort();
      return Promise.reject(new DOMException('aborted', 'AbortError'));
    });
    await expect(firstPortrait(choices, 0, load, ctl.signal)).rejects.toThrow('aborted');
    expect(load).toHaveBeenCalledTimes(1);
  });
});
