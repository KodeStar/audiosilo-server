import { render, waitFor } from '@testing-library/react';
import { markOverflowEdges, overflowEdges } from './overflow-edges';

// jsdom lays nothing out: the strip's widths and scroll are set by hand.

describe('overflowEdges', () => {
  it('flags the edges with more past them', () => {
    const strip = (scrollLeft: number) => ({ scrollLeft, scrollWidth: 502, clientWidth: 356 });
    expect(overflowEdges(strip(0))).toEqual({ start: false, end: true });
    expect(overflowEdges(strip(70))).toEqual({ start: true, end: true });
    expect(overflowEdges(strip(146))).toEqual({ start: true, end: false });
    // A fractional scroll a hair short of the end is at the end.
    expect(overflowEdges(strip(145.5))).toEqual({ start: true, end: false });
    // All of it fits: nothing to fade.
    expect(overflowEdges({ scrollLeft: 0, scrollWidth: 356, clientWidth: 356 })).toEqual({
      start: false,
      end: false,
    });
  });
});

function Strip({
  items = ['A'],
  overflowX = 'auto',
}: {
  items?: string[];
  overflowX?: 'auto' | 'visible';
}) {
  return (
    <nav ref={markOverflowEdges} data-testid="strip" style={{ overflowX }}>
      {items.map((s) => (
        <a key={s} href={`#${s}`}>
          {s}
        </a>
      ))}
    </nav>
  );
}

describe('markOverflowEdges', () => {
  afterEach(() => vi.restoreAllMocks());

  const widths = (scroll: number, client: number) => {
    vi.spyOn(HTMLElement.prototype, 'scrollWidth', 'get').mockReturnValue(scroll);
    vi.spyOn(HTMLElement.prototype, 'clientWidth', 'get').mockReturnValue(client);
  };

  it('marks the strip and follows its scroll', () => {
    widths(502, 356);
    const { getByTestId } = render(<Strip />);
    const nav = getByTestId('strip');
    expect(nav).toHaveAttribute('data-more-end');
    expect(nav).not.toHaveAttribute('data-more-start');
    nav.scrollLeft = 146;
    nav.dispatchEvent(new Event('scroll'));
    expect(nav).toHaveAttribute('data-more-start');
    expect(nav).not.toHaveAttribute('data-more-end');
  });

  it('marks again when items come while the strip stays', async () => {
    widths(356, 356);
    const { getByTestId, rerender } = render(<Strip />);
    const nav = getByTestId('strip');
    expect(nav).not.toHaveAttribute('data-more-end');
    widths(502, 356);
    rerender(<Strip items={['A', 'B', 'C']} />);
    await waitFor(() => expect(nav).toHaveAttribute('data-more-end'));
  });

  it('marks no edge on a strip that does not scroll at this width', () => {
    widths(502, 356);
    const { getByTestId } = render(<Strip overflowX="visible" />);
    const nav = getByTestId('strip');
    expect(nav).not.toHaveAttribute('data-more-end');
    expect(nav).not.toHaveAttribute('data-more-start');
  });
});
