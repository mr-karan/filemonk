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
)

type archiveEntry struct {
	Index          int    `json:"index"`
	Name           string `json:"name"`
	CompressedSize uint64 `json:"compressed_size"`
	Size           uint64 `json:"size"`
	Reason         string `json:"reason"`
}

// archiveReaderAt owns one request's range cache and I/O budget. It is used
// sequentially by zip.Reader and never reads the complete storage object.
type archiveReaderAt struct {
	ctx       context.Context
	backend   storage.RangeReader
	key       string
	size      int64
	remaining int64
	requests  int
	offset    int64
	cache     []byte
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
		if len(r.cache) == 0 || offset < r.offset || offset >= r.offset+int64(len(r.cache)) {
			length := min(int64(archiveReadBlock), r.size-offset)
			if length > r.remaining || r.requests >= 1024 {
				return n, fmt.Errorf("archive read budget exceeded")
			}
			r.remaining -= length
			r.requests++
			reader, err := r.backend.GetRange(r.ctx, r.key, offset, length)
			if err != nil {
				return n, fmt.Errorf("reading archive range: %w", err)
			}
			r.cache = make([]byte, length)
			_, readErr := io.ReadFull(reader, r.cache)
			closeErr := reader.Close()
			if err := errors.Join(readErr, closeErr); err != nil {
				r.cache = nil
				return n, fmt.Errorf("reading archive range: %w", err)
			}
			r.offset = offset
		}
		copied := copy(p, r.cache[offset-r.offset:])
		p = p[copied:]
		offset += int64(copied)
		n += copied
	}
	return n, nil
}

// Check directory bounds before zip.NewReader can allocate from archive
// headers. ZIP64 and split archives are intentionally unsupported here.
func checkArchiveDirectory(reader io.ReaderAt, size int64) error {
	if size < 22 || size >= 1<<32 {
		return zip.ErrFormat
	}
	tail := make([]byte, min(size, 65535+22))
	if _, err := reader.ReadAt(tail, size-int64(len(tail))); err != nil {
		return fmt.Errorf("reading archive directory footer: %w", err)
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
			return zip.ErrFormat
		}
		return nil
	}
	return zip.ErrFormat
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
	if err := checkArchiveDirectory(reader, file.SizeBytes); err != nil {
		BadRequest(w, "ZIP directory is invalid or exceeds preview limits; ZIP64 and split archives are not supported")
		return true
	}
	archive, err := zip.NewReader(reader, file.SizeBytes)
	if (err != nil && !errors.Is(err, zip.ErrInsecurePath)) || len(archive.File) > maxArchiveEntries {
		BadRequest(w, "ZIP archive is invalid or exceeds preview limits")
		return true
	}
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
	reader.remaining = maxArchiveMember + archiveReadBlock
	contents, err := entry.Open()
	if err != nil {
		BadRequest(w, "ZIP entry cannot be opened")
		return true
	}
	defer func() { _ = contents.Close() }()
	// Buffer one bounded member so CRC/size failures never become a successful
	// download of corrupt bytes. Nothing is extracted to the filesystem.
	data, err := io.ReadAll(io.LimitReader(contents, maxArchiveMember+1))
	if err != nil || len(data) > maxArchiveMember || uint64(len(data)) != entry.UncompressedSize64 || ctx.Err() != nil {
		BadRequest(w, "ZIP entry is corrupt or exceeds preview limits")
		return true
	}
	if !admit(entry.Name) {
		return true
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", storage.AttachmentDisposition(path.Base(entry.Name)))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
	return true
}
