package search

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const PageSize = 50
const MaxOffset = 9999

type Filters struct {
	Query          string
	Kind           string
	MIME           string
	Uploader       *uuid.UUID
	FolderID       *uuid.UUID
	ModifiedFrom   *time.Time
	ModifiedBefore *time.Time
	MinSize        *int64
	MaxSize        *int64
	Limit          int
	Offset         int
	Active         bool
}

func (f Filters) FileOnly() bool {
	return f.MIME != "" || f.Uploader != nil || f.MinSize != nil || f.MaxSize != nil
}

func Parse(values url.Values) (Filters, error) {
	f := Filters{Query: strings.TrimSpace(values.Get("q")), Kind: values.Get("type"), MIME: strings.ToLower(strings.TrimSpace(values.Get("mime"))), Limit: PageSize}
	if len(f.Query) > 200 {
		return f, fmt.Errorf("name query must be at most 200 bytes")
	}
	if f.Kind != "" && f.Kind != "file" && f.Kind != "folder" {
		return f, fmt.Errorf("type must be file or folder")
	}
	if f.MIME != "" {
		parts := strings.Split(f.MIME, "/")
		if len(parts) != 2 || len(f.MIME) > 127 || parts[0] == "" || parts[1] == "" {
			return f, fmt.Errorf("file type must be a MIME type such as application/pdf or image/*")
		}
		for index, part := range parts {
			if index == 1 && part == "*" {
				continue
			}
			for _, char := range part {
				valid := char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || strings.ContainsRune("!#$&^_.+-", char)
				if !valid {
					return f, fmt.Errorf("invalid MIME type")
				}
			}
		}
	}
	for name, target := range map[string]**uuid.UUID{"uploader": &f.Uploader, "folder_id": &f.FolderID} {
		if value := values.Get(name); value != "" {
			id, err := uuid.Parse(value)
			if err != nil {
				return f, fmt.Errorf("%s must be a valid UUID", name)
			}
			*target = &id
		}
	}
	for name, target := range map[string]**time.Time{"modified_from": &f.ModifiedFrom, "modified_to": &f.ModifiedBefore} {
		if value := values.Get(name); value != "" {
			date, err := time.Parse("2006-01-02", value)
			if err != nil {
				return f, fmt.Errorf("%s must be a date in YYYY-MM-DD format", name)
			}
			if name == "modified_to" {
				date = date.AddDate(0, 0, 1)
			}
			*target = &date
		}
	}
	if f.ModifiedFrom != nil && f.ModifiedBefore != nil && !f.ModifiedFrom.Before(*f.ModifiedBefore) {
		return f, fmt.Errorf("modified-from date must not be after modified-to date")
	}
	for name, target := range map[string]**int64{"min_size": &f.MinSize, "max_size": &f.MaxSize} {
		if value := values.Get(name); value != "" {
			size, err := strconv.ParseInt(value, 10, 64)
			if err != nil || size < 0 {
				return f, fmt.Errorf("%s must be a nonnegative whole number of bytes", name)
			}
			*target = &size
		}
	}
	if f.MinSize != nil && f.MaxSize != nil && *f.MinSize > *f.MaxSize {
		return f, fmt.Errorf("minimum size must not exceed maximum size")
	}
	if f.Kind == "folder" && f.FileOnly() {
		return f, fmt.Errorf("file type, uploader, and size filters cannot be combined with type=folder")
	}
	for name, target := range map[string]*int{"limit": &f.Limit, "offset": &f.Offset} {
		if value := values.Get(name); value != "" {
			number, err := strconv.Atoi(value)
			if err != nil || number < 0 {
				return f, fmt.Errorf("%s must be a nonnegative integer", name)
			}
			*target = number
		}
	}
	if f.Limit < 1 || f.Limit > 200 {
		return f, fmt.Errorf("limit must be between 1 and 200")
	}
	if f.Offset > MaxOffset {
		return f, fmt.Errorf("search is limited to the first 10000 results; narrow your filters")
	}
	f.Active = values.Get("search") == "1" || f.Query != "" || f.Kind != "" || f.FileOnly() || f.ModifiedFrom != nil || f.ModifiedBefore != nil
	return f, nil
}
