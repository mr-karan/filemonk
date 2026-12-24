const formatLocalTime = new Intl.DateTimeFormat(undefined, {
  year: 'numeric',
  month: 'short',
  day: 'numeric',
  hour: 'numeric',
  minute: '2-digit',
  second: '2-digit',
  timeZoneName: 'short',
});

for (const time of document.querySelectorAll('[data-audit-time]')) {
  const local = formatLocalTime.format(new Date(time.dateTime));
  time.title = local;
  time.setAttribute('aria-label', `${time.textContent}, ${local}`);
}

for (const time of document.querySelectorAll('[data-audit-local]')) {
  time.textContent = formatLocalTime.format(new Date(time.dateTime));
  time.closest('[data-audit-local-row]').hidden = false;
}

const compact = window.matchMedia('(max-width: 900px)');
const detailCells = document.querySelectorAll('[data-audit-detail-cell]');
const columns = detailCells[0]?.colSpan;

function resizeDetailCells() {
  for (const cell of detailCells) {
    cell.colSpan = compact.matches ? 3 : columns;
  }
}

resizeDetailCells();
compact.addEventListener('change', resizeDetailCells);
