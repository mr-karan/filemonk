// Reusable behaviour for server-rendered tables: row selection, plus
// client-side sorting and filtering.
//
// The table markup stays plain HTML, and everything here is an enhancement on
// top of it. With JavaScript off the table still renders, in the order the
// server chose, which is why none of this lives in the template.
//
// It only ever reorders and hides rows that are already in the DOM. That is
// correct for the tables it is used on because they are not paginated: every
// row is on the page. Do not put it on a paginated table, where sorting one
// page of results reads as sorting the whole set and is a lie.
//
// The markup contract:
//
//   <div x-data="table({ sort: 'name' })" @change="onChange($event)">
//     <input type="search" x-model="query">
//     <table>
//       <thead><tr>
//         <th><button data-sort="name" @click="sortBy('name')">Name</button></th>
//       </tr></thead>
//       <tbody>
//         <tr data-search="ada lovelace ada@example.com"
//             data-name="ada lovelace" data-size="4096">
//         <tr data-table-skip x-show="matches === 0">Nothing matched.</tr>
//       </tbody>
//     </table>
//   </div>
//
// Sort keys name a row `dataset` entry, so `data-last-used` is `lastUsed`.
// Sort values must be machine-comparable rather than what the cell displays:
// ISO timestamps, not "3 days ago"; byte counts, not "4.0 KB". Rows missing
// the key sort last in both directions.
//
// Filtering combines the free-text query, matched against `data-search` and
// falling back to the row's text, with one facet per data attribute. Rows
// hidden by a filter are unchecked, so a bulk action only ever touches what
// is on screen.

function Table({
  idSelector = 'input[name="id"]',
  toggleSelector = 'thead input[type="checkbox"]',
  sort = '',
  dir = 'asc',
  group = '',
} = {}) {
  return {
    root: null,
    selected: [],
    query: '',
    facets: {},
    sortKey: sort,
    sortDir: dir === 'desc' ? 'desc' : 'asc',
    // An optional key that outranks the sort column and never reverses. The
    // file browser sets it so folders stay above files however you sort,
    // which is the convention the server already renders and which sorting
    // by size would otherwise scatter.
    groupKey: group,
    // The server's order, so clearing the sort can restore it.
    naturalOrder: [],
    matches: 0,
    total: 0,

    init(root) {
      this.root = root || this.$el || document;

      const body = this.tbody();
      if (body) {
        // Only data rows. A row marked data-table-skip is furniture, such as
        // the "nothing matched" row, and must not be sorted, hidden, or
        // counted: it was getting filtered out by the very filter it exists to
        // report on.
        this.naturalOrder = Array.from(body.querySelectorAll(':scope > tr:not([data-table-skip])'));
        this.total = this.naturalOrder.length;
        this.matches = this.total;
      }

      this.clear();

      // x-model on the search box only writes the property; the work happens
      // here so a facet select and a programmatic change go the same route.
      this.$watch('query', () => this.apply());
      this.$watch('facets', () => this.apply());

      if (this.sortKey) {
        this.apply();
      } else {
        this.reflectHeaders();
      }
    },

    tbody() {
      return this.root ? this.root.querySelector('tbody') : null;
    },

    // ── Selection ──────────────────────────────────────────────────────

    // Single delegated @change handler on the table wrapper.
    onChange(event) {
      const el = event.target;
      if (!el.matches('input[type="checkbox"]')) {
        return;
      }

      if (el.matches(this.toggleSelector)) {
        // Only what is visible, so "select all" under a filter means "all of
        // these", not "all of them".
        this.visibleBoxes().forEach((box) => {
          box.checked = el.checked;
        });
      } else if (!el.matches(idSelector)) {
        return;
      }

      this.syncSelection();
    },

    clear() {
      this.root.querySelectorAll(`${idSelector}, ${toggleSelector}`).forEach((box) => {
        box.checked = false;
        box.indeterminate = false;
      });
      this.selected = [];
    },

    get numSelected() {
      return this.selected.length;
    },

    get toggleSelector() {
      return toggleSelector;
    },

    // Boxes on rows the filter is currently showing.
    visibleBoxes() {
      return Array.from(this.root.querySelectorAll(idSelector)).filter((box) => {
        const row = box.closest('tr');
        return !row || !row.hidden;
      });
    },

    syncSelection() {
      this.selected = this.visibleBoxes()
        .filter((box) => box.checked)
        .map((box) => box.value);
      this.syncToggle();
    },

    // Reflect partial selection on the header checkbox.
    syncToggle() {
      const boxes = this.visibleBoxes();
      const checked = boxes.filter((b) => b.checked).length;

      this.root.querySelectorAll(toggleSelector).forEach((el) => {
        el.checked = boxes.length > 0 && checked === boxes.length;
        el.indeterminate = checked > 0 && checked < boxes.length;
      });
    },

    // ── Sorting ────────────────────────────────────────────────────────

    // Clicking the active column flips direction; a new column starts
    // ascending, which is what somebody reaching for a name column wants.
    sortBy(key) {
      if (this.sortKey === key) {
        this.sortDir = this.sortDir === 'asc' ? 'desc' : 'asc';
      } else {
        this.sortKey = key;
        this.sortDir = 'asc';
      }
      this.apply();
    },

    sortIndicator(key) {
      if (this.sortKey !== key) {
        return 'none';
      }
      return this.sortDir === 'asc' ? 'ascending' : 'descending';
    },

    // aria-sort belongs on the cell, not the button inside it.
    reflectHeaders() {
      this.root.querySelectorAll('th [data-sort]').forEach((el) => {
        const th = el.closest('th');
        if (th) {
          th.setAttribute('aria-sort', this.sortIndicator(el.dataset.sort));
        }
      });
    },

    // ── Filtering, sorting, and putting the rows back ──────────────────

    apply() {
      const body = this.tbody();
      if (!body) {
        return;
      }

      const tokens = String(this.query || '')
        .toLowerCase()
        .split(/\s+/)
        .filter(Boolean);

      let shown = 0;
      this.naturalOrder.forEach((row) => {
        const show = rowMatches(row, tokens, this.facets);
        row.hidden = !show;
        if (show) {
          shown += 1;
        } else {
          // Leaving a hidden row checked would let a bulk action reach a row
          // nobody can see.
          row.querySelectorAll(idSelector).forEach((box) => {
            box.checked = false;
          });
        }
      });
      this.matches = shown;

      let order = this.naturalOrder;
      if (this.sortKey) {
        const key = this.sortKey;
        const dir = this.sortDir;
        const groupKey = this.groupKey;
        // Array.sort is stable, so equal rows keep the server's order.
        order = this.naturalOrder.slice().sort((a, b) => {
          if (groupKey) {
            const g = compareValues(a.dataset[groupKey], b.dataset[groupKey]);
            if (g !== 0) {
              return g;
            }
          }
          return directionalCompare(a.dataset[key], b.dataset[key], dir);
        });
      }

      // Re-appending in order is a move, not a re-render: focus and any
      // inline editing state on a row survive it.
      const frag = document.createDocumentFragment();
      order.forEach((row) => frag.appendChild(row));
      body.appendChild(frag);

      // Appending the data rows puts them after any furniture, so send the
      // furniture back to the end where it belongs.
      body.querySelectorAll(':scope > tr[data-table-skip]').forEach((row) => {
        body.appendChild(row);
      });

      this.reflectHeaders();
      this.syncSelection();
    },

    setFacet(key, value) {
      // Replaced rather than mutated so $watch fires.
      this.facets = { ...this.facets, [key]: value };
    },

    resetFilters() {
      this.query = '';
      this.facets = {};
    },

    get filtered() {
      return this.matches !== this.total;
    },

    get hasFilters() {
      return Boolean(this.query) || Object.values(this.facets).some((v) => v !== '' && v != null);
    },
  };
}

export function register(Alpine) {
  Alpine.data('table', (options = {}) => Table(options));
}

const isBlank = (v) => v === undefined || v === null || v === '';

// Compare for a sort in `dir`, keeping blanks at the bottom either way.
//
// Negating compareValues would be enough for the direction, but it would also
// flip the blanks to the top: descending "Last signed in" would lead with
// every account that has never signed in. A blank is absent, not small, so it
// is held out of the reversal.
export function directionalCompare(a, b, dir = 'asc') {
  const aBlank = isBlank(a);
  const bBlank = isBlank(b);
  if (aBlank && bBlank) {
    return 0;
  }
  if (aBlank) {
    return 1;
  }
  if (bBlank) {
    return -1;
  }
  return (dir === 'desc' ? -1 : 1) * compareValues(a, b);
}

// Sort comparator for a column, ascending. Empty values sort last. Values
// numeric on both sides compare numerically so 9 precedes 10. For a sort with
// a direction use directionalCompare, which keeps blanks last either way.
export function compareValues(a, b) {
  const left = a === undefined || a === null ? "" : String(a);
  const right = b === undefined || b === null ? "" : String(b);
  if (left === right) {
    return 0;
  }
  if (left === "") {
    return 1;
  }
  if (right === "") {
    return -1;
  }
  const numLeft = Number(left);
  const numRight = Number(right);
  if (!Number.isNaN(numLeft) && !Number.isNaN(numRight)) {
    return numLeft - numRight;
  }
  return left.localeCompare(right, undefined, { numeric: true, sensitivity: "base" });
}

// Does a row survive the current filters? The free-text query matches against
// data-search, falling back to the row's text; each facet key must equal the
// row's matching data attribute.
export function rowMatches(row, tokens, facets) {
  const data = row.dataset || {};
  if (tokens.length > 0) {
    const haystack = data.search ? data.search : row.textContent || "";
    const lower = haystack.toLowerCase();
    for (const token of tokens) {
      if (lower.indexOf(token) === -1) {
        return false;
      }
    }
  }
  const keys = Object.keys(facets);
  for (const key of keys) {
    const want = facets[key];
    if (want !== "" && want !== null && want !== undefined && data[key] !== want) {
      return false;
    }
  }
  return true;
}
