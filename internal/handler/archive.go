package handler

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/storage"
)

const (
	maxArchiveEntries   = 1000
	maxArchiveDirectory = 2 << 20
	maxArchiveMember    = 32 << 20
	archiveReadBlock    = 64 << 10
	maxArchiveRequests  = 64
	// archiveDescriptorSize is the optional data descriptor that can follow a
	// member's compressed bytes; the member stream is sized to include it.
	archiveDescriptorSize = 16
)

type archiveEntry struct {
	Index          int    `json:"index"`
	Name           string `json:"name"`
	CompressedSize uint64 `json:"compressed_size"`
	Size           uint64 `json:"size"`
	Reason         string `json:"reason"`
}

// archiveReaderAt owns one request's range reads and I/O budget. It is used
// sequentially by zip.Reader and never reads the complete storage object.
//
// Two shapes of read are served. Small structural reads (the directory, a
// local header) come from one cached range. The selected member's bytes come
// from a single open range stream, so a 32 MiB member costs one request and a
// few kilobytes of memory rather than hundreds of block reads or a full
// in-memory copy.
type archiveReaderAt struct {
	ctx       context.Context
	backend   storage.RangeReader
	key       string
	size      int64
	remaining int64
	requests  int

	offset int64
	cache  []byte

	stream    io.ReadCloser
	streamPos int64
	streamEnd int64
}

func (r *archiveReaderAt) budget(length int64) error {
	if length > r.remaining || r.requests >= maxArchiveRequests {
		return fmt.Errorf("archive read budget exceeded")
	}
	r.remaining -= length
	r.requests++
	return nil
}

// fetch replaces the cache with one range read of length bytes at offset.
func (r *archiveReaderAt) fetch(offset, length int64) error {
	length = min(length, r.size-offset)
	if err := r.budget(length); err != nil {
		return err
	}
	reader, err := r.backend.GetRange(r.ctx, r.key, offset, length)
	if err != nil {
		return fmt.Errorf("reading archive range: %w", err)
	}
	r.cache = make([]byte, length)
	_, readErr := io.ReadFull(reader, r.cache)
	if err := errors.Join(readErr, reader.Close()); err != nil {
		r.cache = nil
		return fmt.Errorf("reading archive range: %w", err)
	}
	r.offset = offset
	return nil
}

// openStream starts the single sequential read that serves a member's bytes.
func (r *archiveReaderAt) openStream(offset, length int64) error {
	length = min(length, r.size-offset)
	if err := r.budget(length); err != nil {
		return err
	}
	stream, err := r.backend.GetRange(r.ctx, r.key, offset, length)
	if err != nil {
		return fmt.Errorf("reading archive member: %w", err)
	}
	r.stream, r.streamPos, r.streamEnd = stream, offset, offset+length
	return nil
}

func (r *archiveReaderAt) close() {
	if r.stream != nil {
		_ = r.stream.Close()
		r.stream = nil
	}
	r.cache = nil
}

func (r *archiveReaderAt) ReadAt(p []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, zip.ErrFormat
	}
	n := 0
	for len(p) > 0 {
		if err := r.ctx.Err(); err != nil {
			return n, err
		}
		if offset >= r.size {
			return n, io.EOF
		}
		var copied int
		var err error
		switch {
		case r.stream != nil && offset >= r.streamPos && offset < r.streamEnd:
			copied, err = r.readStream(p, offset)
		default:
			if len(r.cache) == 0 || offset < r.offset || offset >= r.offset+int64(len(r.cache)) {
				if err := r.fetch(offset, max(int64(archiveReadBlock), int64(len(p)))); err != nil {
					return n, err
				}
			}
			copied = copy(p, r.cache[offset-r.offset:])
		}
		p = p[copied:]
		offset += int64(copied)
		n += copied
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// readStream serves the part of p that falls inside the open member stream.
// zip reads a member front to back, so a gap is skipped and a rewind is a
// format error rather than a second request.
func (r *archiveReaderAt) readStream(p []byte, offset int64) (int, error) {
	if offset > r.streamPos {
		if _, err := io.CopyN(io.Discard, r.stream, offset-r.streamPos); err != nil {
			return 0, fmt.Errorf("reading archive member: %w", err)
		}
		r.streamPos = offset
	}
	want := min(int64(len(p)), r.streamEnd-offset)
	n, err := io.ReadFull(r.stream, p[:want])
	r.streamPos += int64(n)
	if err != nil {
		return n, fmt.Errorf("reading archive member: %w", err)
	}
	return n, nil
}

// checkArchiveDirectory validates the end-of-central-directory record before
// zip.NewReader can allocate from archive headers, and returns where the
// directory starts. ZIP64 and split archives are intentionally unsupported.
func checkArchiveDirectory(reader io.ReaderAt, size int64) (int64, error) {
	if size < 22 || size >= 1<<32 {
		return 0, zip.ErrFormat
	}
	tail := make([]byte, min(size, 65535+22))
	if _, err := reader.ReadAt(tail, size-int64(len(tail))); err != nil {
		return 0, fmt.Errorf("reading archive directory footer: %w", err)
	}
	for index := len(tail) - 22; index >= 0; index-- {
		footer := tail[index:]
		if !bytes.Equal(footer[:4], []byte{'P', 'K', 5, 6}) || int(binary.LittleEndian.Uint16(footer[20:22])) != len(footer)-22 {
			continue
		}
		entries := binary.LittleEndian.Uint16(footer[10:12])
		directorySize := int64(binary.LittleEndian.Uint32(footer[12:16]))
		directoryOffset := int64(binary.LittleEndian.Uint32(footer[16:20]))
		footerOffset := size - int64(len(tail)) + int64(index)
		if binary.LittleEndian.Uint32(footer[4:8]) != 0 || entries > maxArchiveEntries ||
			binary.LittleEndian.Uint16(footer[8:10]) != entries || directorySize > maxArchiveDirectory ||
			directoryOffset+directorySize != footerOffset {
			return 0, zip.ErrFormat
		}
		return directoryOffset, nil
	}
	return 0, zip.ErrFormat
}

func archiveEntryReason(file *zip.File) string {
	name := strings.TrimSuffix(file.Name, "/")
	if !utf8.ValidString(name) || !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:") ||
		strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "Unsafe entry path"
	}
	if file.Mode().IsDir() {
		return "Directory"
	}
	if !file.Mode().IsRegular() {
		return "Not a regular file"
	}
	if file.Flags&1 != 0 {
		return "Encrypted entries are not supported"
	}
	if file.Method != zip.Store && file.Method != zip.Deflate {
		return "Unsupported compression method"
	}
	if file.UncompressedSize64 > maxArchiveMember || file.CompressedSize64 > maxArchiveMember {
		return "Entry exceeds the 32 MiB limit"
	}
	if file.UncompressedSize64 > max(file.CompressedSize64, 1)*1000 {
		return "Compression ratio exceeds the preview limit"
	}
	return ""
}

// serveArchive runs only after the caller authorizes access to the parent
// file. admit records the selected entry download before bytes are returned.
func serveArchive(w http.ResponseWriter, r *http.Request, file *model.File, backend storage.Backend, admit func(string) bool) bool {
	mode := r.URL.Query().Get("archive")
	if mode == "" {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if mode != "list" && mode != "entry" {
		BadRequest(w, "invalid archive operation")
		return true
	}
	rangeBackend, ok := backend.(storage.RangeReader)
	if !ok {
		BadRequest(w, "ZIP preview requires storage range support")
		return true
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	reader := &archiveReaderAt{ctx: ctx, backend: rangeBackend, key: file.StorageKey, size: file.SizeBytes, remaining: 4 << 20}
	defer reader.close()
	directoryOffset, err := checkArchiveDirectory(reader, file.SizeBytes)
	if err != nil {
		BadRequest(w, "ZIP directory is invalid or exceeds preview limits; ZIP64 and split archives are not supported")
		return true
	}
	// One read covers the whole central directory, so parsing it is not one
	// request per 64 KiB.
	if err := reader.fetch(directoryOffset, file.SizeBytes-directoryOffset); err != nil {
		BadRequest(w, "ZIP directory could not be read")
		return true
	}
	archive, err := zip.NewReader(reader, file.SizeBytes)
	if (err != nil && !errors.Is(err, zip.ErrInsecurePath)) || len(archive.File) > maxArchiveEntries {
		BadRequest(w, "ZIP archive is invalid or exceeds preview limits")
		return true
	}
	reader.cache = nil
	if mode == "list" {
		entries := make([]archiveEntry, 0, len(archive.File))
		nameBytes := 0
		for index, entry := range archive.File {
			nameBytes += len(entry.Name)
			if nameBytes > 128<<10 {
				BadRequest(w, "ZIP entry names exceed the preview limit")
				return true
			}
			entries = append(entries, archiveEntry{Index: index, Name: entry.Name, CompressedSize: entry.CompressedSize64, Size: entry.UncompressedSize64, Reason: archiveEntryReason(entry)})
		}
		Success(w, struct {
			Entries []archiveEntry `json:"entries"`
		}{Entries: entries})
		return true
	}
	index, err := strconv.Atoi(r.URL.Query().Get("entry"))
	if err != nil || index < 0 || index >= len(archive.File) {
		BadRequest(w, "invalid ZIP entry index")
		return true
	}
	entry := archive.File[index]
	if reason := archiveEntryReason(entry); reason != "" {
		BadRequest(w, reason)
		return true
	}
	dataOffset, err := entry.DataOffset()
	if err != nil {
		BadRequest(w, "ZIP entry cannot be opened")
		return true
	}
	// Two passes over one bounded stream each: the first verifies the member's
	// size and CRC so corrupt bytes are refused before the download is
	// admitted or a declared length goes on the wire; the second sends it.
	// Memory stays at the decompressor's working set either way.
	memberLength := int64(entry.CompressedSize64) + archiveDescriptorSize
	reader.remaining = 2*memberLength + archiveReadBlock
	if err := reader.openStream(dataOffset, memberLength); err != nil {
		BadRequest(w, "ZIP entry could not be read")
		return true
	}
	if err := verifyArchiveMember(entry); err != nil {
		BadRequest(w, "ZIP entry is corrupt or exceeds preview limits")
		return true
	}
	reader.close()
	if !admit(entry.Name) {
		return true
	}
	if err := reader.openStream(dataOffset, memberLength); err != nil {
		BadRequest(w, "ZIP entry could not be read")
		return true
	}
	contents, err := entry.Open()
	if err != nil {
		BadRequest(w, "ZIP entry cannot be opened")
		return true
	}
	defer func() { _ = contents.Close() }()
	size := int64(entry.UncompressedSize64)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", storage.AttachmentDisposition(path.Base(entry.Name)))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if written, err := io.CopyN(w, contents, size); err != nil || written != size {
		// The storage object changed under us between the two passes. The
		// declared length is already on the wire, so dropping the connection is
		// the one outcome that cannot look like a complete download.
		panic(http.ErrAbortHandler)
	}
	return true
}

// verifyArchiveMember decompresses a member to nowhere so zip checks its
// length and CRC. Nothing is retained.
func verifyArchiveMember(entry *zip.File) error {
	contents, err := entry.Open()
	if err != nil {
		return err
	}
	defer func() { _ = contents.Close() }()
	n, err := io.Copy(io.Discard, io.LimitReader(contents, maxArchiveMember+1))
	if err != nil {
		return err
	}
	if n != int64(entry.UncompressedSize64) {
		return zip.ErrFormat
	}
	return nil
}
