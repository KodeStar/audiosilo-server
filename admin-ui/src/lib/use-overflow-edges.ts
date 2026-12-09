import { useCallback } from 'react';

/** Below a pixel of room past an edge is none (scroll positions are fractional). */
const SLACK = 1;

/** Which edges of a side-scrolling strip have more past them. */
export function overflowEdges(
  el: Pick<HTMLElement, 'scrollLeft' | 'scrollWidth' | 'clientWidth'>,
): {
  start: boolean;
  end: boolean;
} {
  const room = el.scrollWidth - el.clientWidth;
  if (room <= SLACK) return { start: false, end: false };
  return { start: el.scrollLeft > SLACK, end: el.scrollLeft < room - SLACK };
}

/**
 * A ref callback that marks a side-scrolling strip's edges with more past them
 * (`data-more-start`, `data-more-end`), kept current as it scrolls and resizes,
 * so the `fade-edges` class fades them out (server#675: on a phone, a strip cut
 * off at a tab's edge read as all there is). A callback, so a strip mounted
 * later (the sub bar's sections after a book page's crumbs) is marked too.
 */
export function useOverflowEdges() {
  return useCallback((el: HTMLElement | null) => {
    if (!el) return;
    const mark = () => {
      const { start, end } = overflowEdges(el);
      el.toggleAttribute('data-more-start', start);
      el.toggleAttribute('data-more-end', end);
    };
    mark();
    el.addEventListener('scroll', mark, { passive: true });
    // The strip and its items: a label or a badge that changes size moves the edge.
    const ro = new ResizeObserver(mark);
    ro.observe(el);
    for (const child of el.children) ro.observe(child);
    return () => {
      el.removeEventListener('scroll', mark);
      ro.disconnect();
    };
  }, []);
}
