---
title: File previews
description: >-
  Open images, video, audio, PDF, Markdown, CSV, JSON, text, and ZIP files from
  FileMonk in the browser, and learn the size limits of each preview.
---

# File previews

Select a file in a project or in **Shared with me** to preview it. The arrow keys
move to the next file, and Escape closes the preview. **Download** always gives you
the original file.

| Type | What you see |
|---|---|
| Images, video, and audio | The file, played or shown by your browser |
| PDF | The document |
| Markdown | Formatted text |
| CSV and TSV | A table that you can sort |
| JSON | A tree that you can fold |
| Other text and code | The text |
| ZIP | The list of files inside, each with its own download button |

The page at a public link lists files and downloads them, but does not preview
them.

![A one-page PDF open in the preview dialog](../screenshots/15-pdf-preview.png){ width="1760" height="1180" }

## Tables, Markdown, and JSON

![A CSV file shown as a table, with an option to use the first row as the header](../screenshots/17-csv-preview.png){ width="1760" height="1180" }

Select **Show source** to see the text itself. FileMonk also shows the source when
it cannot parse the file.

- A table shows up to 200 rows and 50 columns, and a notice says when there is
  more. Sorting covers only the rows shown.
- Markdown and JSON are formatted up to 256 KiB. Larger files open as source.
- No text preview loads more than 2 MiB.

Markdown previews do not run HTML or load images. Links open only if they are full
`http` or `https` addresses.

## ZIP files

You can download one file from a ZIP without downloading the archive. FileMonk reads
only the parts it needs and never unpacks the archive on the server.

This works for ordinary ZIP files under 4 GiB with up to 1,000 entries. A single
file inside can be at most 32 MiB. Encrypted files, ZIP64, and split archives are
not supported.

### Through the API

Add these to the address of a file download:

- `?archive=list` returns the entries in `data`. Each entry has an `index`, `name`, `size`,
  `compressed_size`, and a `reason` if it cannot be downloaded.
- `?archive=entry&entry=0` downloads the entry with that index.

They work with a public link too, but not with a file drop. Listing does not use up
a link's download limit. Downloading an entry uses one download.

## Safety

Files come from people you may not trust, so FileMonk limits what a preview can do.

- Only PDF files are served for display in the page, in a sandboxed frame. HTML
  and SVG files are always sent as downloads.
- Tables, Markdown, and JSON are parsed in a separate worker that stops after three
  seconds. Their content is inserted as text and cannot run a script.
