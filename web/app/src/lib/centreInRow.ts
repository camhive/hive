/** Scrolls a row sideways until `item` is in its middle. Only the row: `scrollIntoView` would move the page too. The row must be positioned, so that offsets count from it. */
export function centreInRow(row: HTMLElement, item: HTMLElement): void {
  row.scrollLeft = item.offsetLeft - (row.clientWidth - item.offsetWidth) / 2;
}
