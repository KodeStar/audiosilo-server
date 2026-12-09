import { render } from '@testing-library/react';
import { overflowEdges, useOverflowEdges } from './use-overflow-edges';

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

function Strip() {
  return (
    <nav ref={useOverflowEdges()} data-testid="strip">
      <a href="#a">A</a>
    </nav>
  );
}

describe('useOverflowEdges', () => {
  it('marks the strip and follows its scroll', () => {
    const scrollWidth = vi.spyOn(HTMLElement.prototype, 'scrollWidth', 'get').mockReturnValue(502);
    const clientWidth = vi.spyOn(HTMLElement.prototype, 'clientWidth', 'get').mockReturnValue(356);
    const { getByTestId } = render(<Strip />);
    const nav = getByTestId('strip');
    expect(nav).toHaveAttribute('data-more-end');
    expect(nav).not.toHaveAttribute('data-more-start');
    nav.scrollLeft = 146;
    nav.dispatchEvent(new Event('scroll'));
    expect(nav).toHaveAttribute('data-more-start');
    expect(nav).not.toHaveAttribute('data-more-end');
    scrollWidth.mockRestore();
    clientWidth.mockRestore();
  });
});
