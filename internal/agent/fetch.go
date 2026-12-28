package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mr-karan/filemonk/internal/extract"
	"github.com/mr-karan/filemonk/internal/files"
	"github.com/mr-karan/filemonk/internal/listing"
)

const (
	// maxInline is how much text one call returns. Claude Code moves results
	// above 50,000 characters out of the conversation.
	maxInline = 40 << 10
	// maxTextFile is the largest text file to read in parts.
	maxTextFile = 20 << 20
	maxImage    = 3 << 20
)

type fetchIn struct {
	ID        string `json:"id" jsonschema:"file to read"`
	StartLine int    `json:"start_line,omitempty" jsonschema:"first line to return, from 1"`
	MaxLines  int    `json:"max_lines,omitempty" jsonschema:"most lines to return"`
	Version   string `json:"version,omitempty" jsonschema:"older version to read, from browse"`
	Link      bool   `json:"link,omitempty" jsonschema:"return only a download link, for example to save the file unchanged"`
}

// fetchOut follows the document shape that ChatGPT expects from a fetch tool.
type fetchOut struct {
	ID       string            `json:"id"`
	Title    string            `json:"title"`
	Text     string            `json:"text"`
	URL      string            `json:"url"`
	Metadata map[string]string `json:"metadata"`

	Version       string `json:"version,omitempty" jsonschema:"pass this to write_file to replace the file"`
	StartLine     int    `json:"start_line,omitempty"`
	EndLine       int    `json:"end_line,omitempty"`
	TotalLines    int    `json:"total_lines,omitempty"`
	NextStartLine int    `json:"next_start_line,omitempty" jsonschema:"set when there is more to read"`
	DownloadURL   string `json:"download_url,omitempty" jsonschema:"works for five minutes without signing in; do not show it to other people"`
	Note          string `json:"note,omitempty"`

	image *mcp.ImageContent
}

func (o fetchOut) attached() []mcp.Content {
	if o.image == nil {
		return nil
	}
	return []mcp.Content{o.image}
}

func (s *session) fetch(ctx context.Context, in fetchIn) (fetchOut, error) {
	at, err := s.open(ctx, in.ID)
	if err != nil {
		return fetchOut{}, err
	}
	entry := s.entry(at)
	out := fetchOut{
		ID: entry.ID, Title: entry.Name, URL: entry.URL, Version: entry.Version,
		Metadata: map[string]string{"path": entry.Path, "type": entry.Type, "modified": entry.Modified},
	}
	if !at.isFile() {
		return s.fetchFolder(ctx, at, out)
	}

	download, revision, err := s.download(ctx, at, in.Version)
	if err != nil {
		return fetchOut{}, err
	}
	content := download.Content
	out.Title, out.Metadata["mime_type"], out.Metadata["size_bytes"] = content.Name, content.MimeType, strconv.FormatInt(content.SizeBytes, 10)
	if revision != uuid.Nil {
		out.Version = revision.String()
		out.Note = "This is an older version."
	}
	if in.Link {
		return s.asLink(out, at, revision, "")
	}

	if err := s.acquire(ctx); err != nil {
		return fetchOut{}, err
	}
	defer func() { <-s.reading }()
	reason, err := s.readInto(ctx, &out, download, in)
	if err != nil {
		return fetchOut{}, err
	}
	if reason != "" {
		return s.asLink(out, at, revision, reason)
	}
	return out, download.Record(ctx, "", 0)
}

func (s *session) acquire(ctx context.Context) error {
	select {
	case s.reading <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// download authorizes one version of a file. The revision is empty for the
// current one.
func (s *session) download(ctx context.Context, at *place, version string) (*files.Download, uuid.UUID, error) {
	if version == "" || version == at.File.RevisionID.String() {
		download, err := s.Files.Download(ctx, at.actor, at.project, at.File, at.Parent.Path)
		return download, uuid.Nil, err
	}
	missing := refuse("This file has no such version. Call browse with its id to list the versions.")
	id, err := uuid.Parse(version)
	if err != nil || at.actor.Access == files.SharedAccess {
		return nil, uuid.Nil, missing
	}
	revision, err := s.Tree.RevisionObject(ctx, at.project.ID, at.File.ID, id)
	if err != nil {
		return nil, uuid.Nil, err
	}
	if revision == nil {
		return nil, uuid.Nil, missing
	}
	download, err := s.Files.DownloadRevision(ctx, at.actor, at.project, revision)
	return download, id, err
}

// asLink leaves the audit entry to the download itself.
func (s *session) asLink(out fetchOut, at *place, revision uuid.UUID, reason string) (fetchOut, error) {
	link, err := s.downloadLink(at, revision)
	if err != nil {
		return fetchOut{}, err
	}
	out.DownloadURL = link
	out.Note = strings.TrimSpace(out.Note + " " + reason)
	return out, nil
}

func (s *session) fetchFolder(ctx context.Context, at *place, out fetchOut) (fetchOut, error) {
	read, err := s.Files.ReadFolderPage(ctx, at.actor, at.project, at.Folder, &listing.Page{Limit: maxPage})
	if err != nil {
		return fetchOut{}, err
	}
	var text strings.Builder
	for _, folder := range read.Folders {
		text.WriteString(folder.Name + "/\n")
	}
	for _, file := range read.Files {
		text.WriteString(file.Name + "\n")
	}
	out.Text, out.Note = text.String(), "This is a folder. Call browse to get the id of each item."
	return out, nil
}

// readInto fills out from the file, or returns why a link must do.
func (s *session) readInto(ctx context.Context, out *fetchOut, download *files.Download, in fetchIn) (reason string, err error) {
	content := download.Content
	if content.SizeBytes > maxTextFile {
		return "The file is too large to read here.", nil
	}
	reader, err := download.Open(ctx, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = reader.Close() }()

	if extract.Supported(content.Name) {
		data, err := io.ReadAll(io.LimitReader(reader, extract.MaxInput))
		if err != nil {
			return "", err
		}
		text, err := extract.Text(ctx, content.Name, data)
		switch {
		case errors.Is(err, extract.ErrUnreadable), errors.Is(err, extract.ErrTooLarge), errors.Is(err, extract.ErrUnavailable):
			return "FileMonk could not read text from this document.", nil
		case err != nil:
			return "", err
		case text == "":
			return "The document has no text. It may be a scan.", nil
		}
		return "", out.setLines(strings.NewReader(text), in)
	}

	buffered := bufio.NewReaderSize(reader, 64<<10)
	head, err := buffered.Peek(8 << 10)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	switch kind := http.DetectContentType(head); {
	case kind == "image/png" || kind == "image/jpeg" || kind == "image/gif" || kind == "image/webp":
		if content.SizeBytes > maxImage {
			return "The image is too large to show here.", nil
		}
		data, err := io.ReadAll(buffered)
		if err != nil {
			return "", err
		}
		out.image = &mcp.ImageContent{Data: data, MIMEType: kind}
		out.Text = "The image follows."
		return "", nil
	case bytes.HasPrefix(head, []byte{0xff, 0xfe}), bytes.HasPrefix(head, []byte{0xfe, 0xff}):
		data, err := io.ReadAll(buffered)
		if err != nil {
			return "", err
		}
		return "", out.setLines(strings.NewReader(decodeUTF16(data)), in)
	case bytes.IndexByte(head, 0) >= 0:
		return "The file is not text.", nil
	}
	return "", out.setLines(buffered, in)
}

func decodeUTF16(data []byte) string {
	var order binary.ByteOrder = binary.LittleEndian
	if data[0] == 0xfe {
		order = binary.BigEndian
	}
	units := make([]uint16, 0, len(data)/2)
	for i := 2; i+1 < len(data); i += 2 {
		units = append(units, order.Uint16(data[i:]))
	}
	return string(utf16.Decode(units))
}

func (o *fetchOut) setLines(r io.Reader, in fetchIn) error {
	part, err := readLines(r, max(1, in.StartLine), in.MaxLines, maxInline)
	if err != nil {
		return err
	}
	if part.total > 0 && part.end == 0 {
		return refuse("The file has only " + strconv.Itoa(part.total) + " lines.")
	}
	o.Text, o.TotalLines, o.EndLine, o.NextStartLine = part.text, part.total, part.end, part.next
	if part.end > 0 {
		o.StartLine = max(1, in.StartLine)
	}
	if part.cut {
		o.Note = strings.TrimSpace(o.Note + " Line " + strconv.Itoa(part.end) + " is cut off. Set link to get the whole file.")
	}
	return nil
}

// lines is a part of a text. next is 0 at the end of it.
type lines struct {
	text             string
	end, total, next int
	cut              bool
}

// readLines returns whole lines from start on, up to count lines (0 for no
// limit) and limit bytes. A single line above the limit is cut. It holds no
// more than limit bytes of any line.
func readLines(r io.Reader, start, count, limit int) (lines, error) {
	var out strings.Builder
	var part lines
	var line []byte
	full := false
	buffered := bufio.NewReaderSize(r, 64<<10)

	finish := func() {
		part.total++
		if full || part.total < start {
			return
		}
		if out.Len()+len(line) > limit {
			full, part.next = true, part.total
			if out.Len() > 0 {
				return
			}
			line, part.cut, part.next = line[:limit], true, part.total+1
		}
		out.Write(line)
		part.end = part.total
		if count > 0 && part.total == start+count-1 {
			full, part.next = true, part.total+1
		}
	}
	for {
		chunk, err := buffered.ReadSlice('\n')
		if !full && part.total+1 >= start {
			line = append(line, chunk[:min(len(chunk), max(0, limit+1-len(line)))]...)
		}
		partial := len(chunk) > 0 && chunk[len(chunk)-1] != '\n'
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err == io.EOF:
			if partial || len(line) > 0 {
				finish()
			}
			if part.next > part.total {
				part.next = 0
			}
			part.text = strings.ToValidUTF8(out.String(), "\uFFFD")
			return part, nil
		case err != nil:
			return lines{}, err
		}
		finish()
		line = line[:0]
	}
}
