// Package extract turns documents into plain text for AI agents. Files come
// from anyone who can upload, so every format has a size and time limit.
package extract

import (
	"context"
	"errors"
	"io"
	"path"
	"strings"
)

var (
	// ErrUnreadable means the file is damaged, encrypted or not what its name says.
	ErrUnreadable = errors.New("the document cannot be read")
	// ErrTooLarge means the document holds more than the limits allow.
	ErrTooLarge = errors.New("the document is too large to read as text")
	// ErrUnavailable means this server has no reader for the format.
	ErrUnavailable = errors.New("this server cannot read text from this format")
)

// MaxInput is the largest document to pass to Text.
const MaxInput = 20 << 20

const (
	maxUnpacked = 64 << 20
	maxText     = 8 << 20
)

// Supported reports whether Text reads files with this name.
func Supported(name string) bool {
	switch extension(name) {
	case ".docx", ".xlsx", ".pptx", ".pdf":
		return true
	}
	return false
}

func extension(name string) string { return strings.ToLower(path.Ext(name)) }

// Text reads a whole document. The error is one of the package's errors, or
// the context's.
func Text(ctx context.Context, name string, data []byte) (string, error) {
	if len(data) > MaxInput {
		return "", ErrTooLarge
	}
	if extension(name) == ".pdf" {
		return pdfText(ctx, data)
	}
	return officeText(ctx, extension(name), data)
}

// textBuilder refuses to grow past maxText, so a small file cannot expand
// without end.
type textBuilder struct {
	strings.Builder
	full bool
}

func (b *textBuilder) add(s string) {
	if b.Len()+len(s) > maxText {
		b.full = true
		return
	}
	b.WriteString(s)
}

func (b *textBuilder) result() (string, error) {
	if b.full {
		return "", ErrTooLarge
	}
	return strings.TrimSpace(b.String()), nil
}

// budgetReader stops at a shared unpacked size and when the context ends.
type budgetReader struct {
	ctx  context.Context
	r    io.Reader
	left *int64
}

func (b *budgetReader) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	if *b.left <= 0 {
		return 0, ErrTooLarge
	}
	if int64(len(p)) > *b.left {
		p = p[:*b.left]
	}
	n, err := b.r.Read(p)
	*b.left -= int64(n)
	return n, err
}
