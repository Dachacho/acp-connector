/* The ramen bowl: a chili bowl, a noodle wave and chopsticks, on a 24-unit grid. */
export function logoMark(size = 20) {
  const ns = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(ns, 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('width', String(size));
  svg.setAttribute('height', String(size));
  svg.setAttribute('aria-hidden', 'true');
  svg.setAttribute('class', 'logo-mark');
  svg.setAttribute('fill', 'none');
  svg.setAttribute('stroke-linecap', 'round');
  const parts = [
    ['logo-bowl', 'M2.5 11h19c0 5.25-4.25 9.5-9.5 9.5S2.5 16.25 2.5 11z'],
    ['logo-noodle', 'M5 11c2.3-1.8 4.7 1.8 7 0s4.7 1.8 7 0'],
    ['logo-sticks', 'M15.6 2.4 12 11M18.6 3.6 13.4 11'],
  ];
  for (const [cls, d] of parts) {
    const path = document.createElementNS(ns, 'path');
    path.setAttribute('class', cls);
    path.setAttribute('d', d);
    svg.appendChild(path);
  }
  return svg;
}
