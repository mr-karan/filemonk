---
title: File previews
---

# File previews

Click a file in a project or authenticated shared-file listing to open its
preview. The folder stays open behind the dialog. Arrow keys select adjacent
files, and Escape closes the dialog.

## PDF previews

Files whose stored MIME type is `application/pdf` open inside a same-origin
preview frame.

![Inline PDF preview dialog in the file browser](../screenshots/15-pdf-preview.png)

When the browser requests a download URL with `?preview=1` for an
`application/pdf` file, FileMonk streams the bytes through the server instead
of redirecting to an S3 presigned URL and sets:

- `Content-Disposition: inline`
- `X-Frame-Options: SAMEORIGIN`
- `Content-Security-Policy: object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'self'; sandbox`

Every other file type keeps `Content-Disposition: attachment` and
`frame-ancestors 'none'` even when `?preview=1` is passed. HTML and SVG files
are never served inline.

## Structured documents

| Format | Preview |
|---|---|
| CSV and TSV | Table with sortable columns and a first-row header checkbox. Disable the checkbox for headerless files. |
| Markdown | Rendered headings, tables, lists, links, and fenced code. |
| JSON | Collapsible objects and arrays. Numbers retain their original spelling and precision. |

Use **Show source** to inspect the original text. Parsing errors or document
limits select the source view automatically. Downloads always retain the
original bytes.

CSV and TSV previews show at most 200 rows, 50 columns, and 2,000 characters
per cell. A notice identifies truncated previews. Sorting affects only the
displayed sample. Cells remain text, including values that resemble spreadsheet
formulas. The preview keeps duplicate headers and uneven row widths as-is.

Text fetching stops at 2 MiB. Markdown and JSON rendering has an additional
256 KiB input limit, a 2,000-element limit, and a nesting limit of 32.
Parsing runs in a worker with a three-second deadline. Closing the preview
or selecting another file terminates the worker and cancels the fetch.

Markdown does not interpret raw HTML. Images display as labels without network
requests. Only absolute HTTP and HTTPS links are interactive. They open in a new
tab without an opener or referrer. Relative links remain text. Source files,
table cells, JSON keys, and JSON values cannot execute scripts or Alpine directives.

## ZIP archives

The ZIP preview lists entry paths, sizes, and compressed sizes. Use an entry's
**Download** button to retrieve that file. Directory entries and entries with
unsafe paths, unsupported compression, or encryption have no download action.

The server reads archive metadata and selected entries through storage ranges.
It never extracts an archive to the filesystem. It supports ordinary ZIP files
with Store or Deflate compression. ZIP64, split archives, and self-extracting
archives with adjusted offsets are outside this preview's supported formats.

Limits apply before or during processing:

- Archive size below 4 GiB, at most 1,000 entries, and a central directory at most 2 MiB.
- At most 128 KiB of entry names in a listing.
- At most 32 MiB of compressed and uncompressed data for a selected entry.
- A maximum compression ratio of 1,000 to 1.
- Bounded storage reads and a 15-second processing deadline.

The server verifies the selected entry's size and CRC in one bounded streaming
pass, then streams it as an attachment in a second pass. It never buffers the
entry whole. Corrupt entries return an error. The original archive remains
available through the dialog's main **Download** button.

### API access and share limits

The existing file download endpoints accept these query parameters:

- `archive=list` returns `data.entries`, with `index`, `name`, `size`, `compressed_size`, and `reason` fields.
- `archive=entry&entry=0` downloads the entry with index zero. A nonempty `reason` means an entry is unavailable for download.

These operations use the parent file's existing project, grant, or public-link
authorization. Public links still require their password, active status, valid
expiry, and remaining downloads. Write-only links cannot browse archives.

Listing does not increment the public-link download count. Downloading an entry
consumes one download and records the parent file and entry path in the audit
event. Concurrent requests cannot exceed the link's download limit. These API
operations do not add a preview dialog to the anonymous share page.

## Dependencies

The browser uses pinned Papa Parse 5.7.0 for quoted CSV/TSV fields and markdown-it
15.0.1 with raw HTML disabled for Markdown. Both parsers load in the worker when
a structured preview opens. ZIP processing uses Go's standard `archive/zip` package.
