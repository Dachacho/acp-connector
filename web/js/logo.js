/* Two offset links, drawn on a 24-unit grid. */
export function logoMark(size = 20) {
  const ns = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(ns, 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('width', String(size));
  svg.setAttribute('height', String(size));
  svg.setAttribute('aria-hidden', 'true');
  svg.setAttribute('class', 'logo-mark');
  svg.setAttribute('fill', 'none');
  svg.setAttribute('stroke', 'currentColor');
  svg.setAttribute('stroke-width', '2.6');
  svg.setAttribute('stroke-linecap', 'round');
  for (const rotation of [0, 180]) {
    const path = document.createElementNS(ns, 'path');
    path.setAttribute('d', 'M9 13.5a5 5 0 0 1 0-7l3-3a5 5 0 0 1 7 7l-1.5 1.5');
    path.setAttribute('transform', 'rotate(' + rotation + ' 12 12)');
    svg.appendChild(path);
  }
  return svg;
}
