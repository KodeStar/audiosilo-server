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

  it('starts from a later style, and is null when none loads', async () => {
    const load = vi.fn(async (c: { style: string }) => `img:${c.style}`);
    expect(await firstPortrait(choices, 2, load)).toEqual({ src: 'img:flat', at: 2 });
    expect(await firstPortrait(choices, 3, load)).toBeNull();
    const failing = vi.fn(async () => Promise.reject(new Error('404')));
    expect(await firstPortrait(choices, 0, failing)).toBeNull();
    expect(failing).toHaveBeenCalledTimes(3);
  });
});
