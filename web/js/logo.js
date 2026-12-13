/* acp-connector web UI — logo module. Native ES module, zero build step. */

/* Two agents joined by a link, inside a rounded square: the left dot takes
   the surrounding ink colour, the right dot takes the accent. */
export function logoMark(size = 20) {
  const NS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(NS, 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('width', String(size));
  svg.setAttribute('height', String(size));
  svg.setAttribute('fill', 'none');
  svg.setAttribute('stroke', 'currentColor');
  svg.setAttribute('stroke-width', '1.6');
  svg.setAttribute('aria-hidden', 'true');
  svg.setAttribute('class', 'logo-mark');

  const outline = document.createElementNS(NS, 'rect');
  outline.setAttribute('x', '3');
  outline.setAttribute('y', '3');
  outline.setAttribute('width', '18');
  outline.setAttribute('height', '18');
  outline.setAttribute('rx', '6');
  outline.setAttribute('fill', 'none');
  outline.setAttribute('stroke', 'currentColor');
  outline.setAttribute('stroke-width', '1.6');
  svg.appendChild(outline);

  const link = document.createElementNS(NS, 'line');
  link.setAttribute('x1', '10');
  link.setAttribute('y1', '12');
  link.setAttribute('x2', '14');
  link.setAttribute('y2', '12');
  link.setAttribute('stroke', 'currentColor');
  link.setAttribute('stroke-width', '1.6');
  svg.appendChild(link);

  const left = document.createElementNS(NS, 'circle');
  left.setAttribute('cx', '7');
  left.setAttribute('cy', '12');
  left.setAttribute('r', '3.2');
  left.setAttribute('fill', 'currentColor');
  left.setAttribute('stroke', 'none');
  svg.appendChild(left);

  const right = document.createElementNS(NS, 'circle');
  right.setAttribute('cx', '17');
  right.setAttribute('cy', '12');
  right.setAttribute('r', '3.2');
  right.setAttribute('stroke', 'none');
  right.setAttribute('class', 'logo-dot');
  svg.appendChild(right);

  return svg;
}
