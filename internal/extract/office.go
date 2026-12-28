package extract

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"strconv"
	"strings"
	"time"
)

// office reads the ZIP of XML parts behind Word, Excel and PowerPoint files.
type office struct {
	ctx   context.Context
	parts map[string]*zip.File
	left  int64
}

func officeText(ctx context.Context, ext string, data []byte) (string, error) {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", ErrUnreadable
	}
	doc := &office{ctx: ctx, parts: make(map[string]*zip.File, len(archive.File)), left: maxUnpacked}
	for _, file := range archive.File {
		doc.parts[strings.TrimPrefix(file.Name, "/")] = file
	}
	var text textBuilder
	switch ext {
	case ".docx":
		err = doc.word(&text)
	case ".xlsx":
		err = doc.excel(&text)
	case ".pptx":
		err = doc.powerPoint(&text)
	default:
		return "", ErrUnavailable
	}
	switch {
	case err == nil:
		return text.result()
	case ctx.Err() != nil:
		return "", ctx.Err()
	case errors.Is(err, ErrTooLarge):
		return "", ErrTooLarge
	default:
		return "", ErrUnreadable
	}
}

var errMissingPart = errors.New("document part is missing")

// walk calls the functions for each element and text run of one part.
func (o *office) walk(name string, start func(xml.StartElement), end func(string), text func(string)) error {
	file := o.parts[name]
	if file == nil {
		return errMissingPart
	}
	body, err := file.Open()
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	decoder := xml.NewDecoder(&budgetReader{ctx: o.ctx, r: body, left: &o.left})
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch t := token.(type) {
		case xml.StartElement:
			// Fallback repeats a shape for old readers.
			if t.Name.Local == "Fallback" {
				if err := decoder.Skip(); err != nil {
					return err
				}
				continue
			}
			start(t)
		case xml.EndElement:
			end(t.Name.Local)
		case xml.CharData:
			text(string(t))
		}
	}
}

func attribute(element xml.StartElement, name string) string {
	for _, attr := range element.Attr {
		if attr.Name.Local == name {
			return attr.Value
		}
	}
	return ""
}

// relations maps the relation IDs of a part to the names of other parts.
func (o *office) relations(part string) (map[string]string, error) {
	targets := make(map[string]string)
	name := path.Join(path.Dir(part), "_rels", path.Base(part)+".rels")
	err := o.walk(name, func(e xml.StartElement) {
		if e.Name.Local != "Relationship" {
			return
		}
		target := attribute(e, "Target")
		if strings.HasPrefix(target, "/") {
			target = strings.TrimPrefix(target, "/")
		} else {
			target = path.Join(path.Dir(part), target)
		}
		targets[attribute(e, "Id")] = target
	}, func(string) {}, func(string) {})
	return targets, err
}

func (o *office) word(out *textBuilder) error {
	inText, inTabStops, cells := false, false, 0
	return o.walk("word/document.xml", func(e xml.StartElement) {
		switch e.Name.Local {
		case "t":
			inText = true
		case "tabs":
			inTabStops = true
		case "tab":
			if !inTabStops {
				out.add("\t")
			}
		case "br", "cr":
			out.add("\n")
		case "tc":
			cells++
		case "pStyle":
			level, err := strconv.Atoi(strings.TrimPrefix(attribute(e, "val"), "Heading"))
			if err == nil && level >= 1 && level <= 6 {
				out.add(strings.Repeat("#", level) + " ")
			}
		}
	}, func(name string) {
		switch name {
		case "t":
			inText = false
		case "tabs":
			inTabStops = false
		case "p":
			if cells > 0 {
				out.add(" ")
			} else {
				out.add("\n")
			}
		case "tc":
			cells--
			out.add("\t")
		case "tr":
			out.add("\n")
		}
	}, func(s string) {
		if inText {
			out.add(s)
		}
	})
}

func (o *office) powerPoint(out *textBuilder) error {
	const deck = "ppt/presentation.xml"
	targets, err := o.relations(deck)
	if err != nil {
		return err
	}
	var slides []string
	if err := o.walk(deck, func(e xml.StartElement) {
		if e.Name.Local == "sldId" {
			for _, attr := range e.Attr {
				if attr.Name.Local == "id" && attr.Name.Space != "" {
					slides = append(slides, targets[attr.Value])
				}
			}
		}
	}, func(string) {}, func(string) {}); err != nil {
		return err
	}
	for i, slide := range slides {
		out.add(fmt.Sprintf("## Slide %d\n", i+1))
		inText := false
		if err := o.walk(slide, func(e xml.StartElement) {
			switch e.Name.Local {
			case "t":
				inText = true
			case "br":
				out.add("\n")
			}
		}, func(name string) {
			switch name {
			case "t":
				inText = false
			case "p":
				out.add("\n")
			}
		}, func(s string) {
			if inText {
				out.add(s)
			}
		}); err != nil {
			return err
		}
		out.add("\n")
	}
	return nil
}

type sheet struct{ name, part string }

type workbook struct {
	sheets  []sheet
	strings []string
	// dates tells whether a cell style shows its number as a date.
	dates []bool
	epoch time.Time
}

func (o *office) excel(out *textBuilder) error {
	book, err := o.workbook()
	if err != nil {
		return err
	}
	for _, sheet := range book.sheets {
		out.add("## Sheet: " + sheet.name + "\n")
		if err := o.sheet(book, sheet.part, out); err != nil {
			return err
		}
		out.add("\n")
	}
	return nil
}

func (o *office) workbook() (*workbook, error) {
	const part = "xl/workbook.xml"
	targets, err := o.relations(part)
	if err != nil {
		return nil, err
	}
	// Excel counts days from 1899-12-30, which allows for its false leap day.
	book := &workbook{epoch: time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)}
	if err := o.walk(part, func(e xml.StartElement) {
		switch e.Name.Local {
		case "workbookPr":
			if v := attribute(e, "date1904"); v == "1" || v == "true" {
				book.epoch = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)
			}
		case "sheet":
			target := targets[attribute(e, "id")]
			// Chart sheets have no cells.
			if strings.Contains(target, "worksheets/") {
				book.sheets = append(book.sheets, sheet{attribute(e, "name"), target})
			}
		}
	}, func(string) {}, func(string) {}); err != nil {
		return nil, err
	}

	var current strings.Builder
	inText, phonetic := false, false
	err = o.walk("xl/sharedStrings.xml", func(e xml.StartElement) {
		switch e.Name.Local {
		case "t":
			inText = !phonetic
		case "rPh":
			phonetic = true
		}
	}, func(name string) {
		switch name {
		case "t":
			inText = false
		case "rPh":
			phonetic = false
		case "si":
			book.strings = append(book.strings, current.String())
			current.Reset()
			if len(book.strings) > maxStrings {
				o.left = 0 // the next read reports ErrTooLarge
			}
		}
	}, func(s string) {
		if inText {
			current.WriteString(s)
		}
	})
	if err != nil && !errors.Is(err, errMissingPart) {
		return nil, err
	}

	formats, inCellStyles := map[string]string{}, false
	err = o.walk("xl/styles.xml", func(e xml.StartElement) {
		switch e.Name.Local {
		case "numFmt":
			formats[attribute(e, "numFmtId")] = attribute(e, "formatCode")
		case "cellXfs":
			inCellStyles = true
		case "xf":
			if inCellStyles {
				id := attribute(e, "numFmtId")
				book.dates = append(book.dates, isDateFormat(id, formats[id]))
			}
		}
	}, func(name string) {
		if name == "cellXfs" {
			inCellStyles = false
		}
	}, func(string) {})
	if err != nil && !errors.Is(err, errMissingPart) {
		return nil, err
	}
	return book, nil
}

func isDateFormat(id, code string) bool {
	if code == "" {
		n, err := strconv.Atoi(id)
		return err == nil && (n >= 14 && n <= 22 || n >= 45 && n <= 47)
	}
	quoted, bracket := false, false
	for i := 0; i < len(code); i++ {
		switch c := code[i]; {
		case c == '\\' || c == '_' || c == '*':
			i++
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == '[':
			bracket = true
		case c == ']':
			bracket = false
		case bracket:
		case strings.IndexByte("yYdDhHsS", c) >= 0:
			return true
		}
	}
	return false
}

// maxStrings bounds the memory for the texts that cells share.
const maxStrings = 2_000_000

// maxColumns is the width of an Excel sheet.
const maxColumns = 16_384

func (o *office) sheet(book *workbook, part string, out *textBuilder) error {
	var cellType string
	var value strings.Builder
	var style, column, written int
	inValue := false
	return o.walk(part, func(e xml.StartElement) {
		switch e.Name.Local {
		case "row":
			column, written = 0, 0
		case "c":
			cellType = attribute(e, "t")
			value.Reset()
			style, _ = strconv.Atoi(attribute(e, "s"))
			column++
			if at := columnNumber(attribute(e, "r")); at > 0 {
				column = at
			}
		case "v", "t":
			inValue = true
		}
	}, func(name string) {
		switch name {
		case "v", "t":
			inValue = false
		case "c":
			shown := book.cell(cellType, value.String(), style)
			if shown == "" || column > maxColumns {
				return
			}
			out.add(strings.Repeat("\t", max(0, column-1-written)) + shown)
			written = max(written, column-1)
		case "row":
			if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
				out.add("\n")
			}
		}
	}, func(s string) {
		if inValue {
			value.WriteString(s)
		}
	})
}

func columnNumber(reference string) int {
	n := 0
	for _, c := range reference {
		if c < 'A' || c > 'Z' || n > maxColumns {
			break
		}
		n = n*26 + int(c-'A') + 1
	}
	return n
}

var oneLine = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ")

func (b *workbook) cell(kind, value string, style int) string {
	switch kind {
	case "s":
		i, err := strconv.Atoi(value)
		if err != nil || i < 0 || i >= len(b.strings) {
			return ""
		}
		return oneLine.Replace(b.strings[i])
	case "b":
		if value == "1" {
			return "TRUE"
		}
		return "FALSE"
	case "", "n":
		if style < 0 || style >= len(b.dates) || !b.dates[style] {
			return value
		}
		days, err := strconv.ParseFloat(value, 64)
		if err != nil || days < 0 || days > 2_958_465 {
			return value
		}
		seconds := math.Round((days - math.Trunc(days)) * 86_400)
		at := b.epoch.AddDate(0, 0, int(days)).Add(time.Duration(seconds) * time.Second)
		switch {
		case days < 1:
			return at.Format("15:04:05")
		case days == math.Trunc(days):
			return at.Format("2006-01-02")
		default:
			return at.Format("2006-01-02 15:04:05")
		}
	default:
		return oneLine.Replace(value)
	}
}
