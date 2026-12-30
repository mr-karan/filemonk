package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/mr-karan/filemonk/internal/httpx"
)

// decodeJSON reads the request body into dst. It refuses a field that dst does
// not have, because a misspelled one would otherwise change nothing silently.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(dst)
	if err == nil {
		if _, err = decoder.Token(); errors.Is(err, io.EOF) {
			field := invalidNullable(dst)
			if field == "" {
				return true
			}
			err = &json.UnmarshalTypeError{Field: field}
		}
	}
	writeDecodeError(w, err)
	return false
}

// invalidNullable returns the JSON name of a nullable field with a bad value.
func invalidNullable(dst any) string {
	request := reflect.Indirect(reflect.ValueOf(dst))
	if request.Kind() != reflect.Struct {
		return ""
	}
	for i := range request.NumField() {
		if !request.Type().Field(i).IsExported() {
			continue
		}
		if field, ok := request.Field(i).Addr().Interface().(interface{ decodeErr() error }); ok && field.decodeErr() != nil {
			name, _, _ := strings.Cut(request.Type().Field(i).Tag.Get("json"), ",")
			return name
		}
	}
	return ""
}

func writeDecodeError(w http.ResponseWriter, err error) {
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		Error(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	if wrongType, ok := errors.AsType[*json.UnmarshalTypeError](err); ok && wrongType.Field != "" {
		httpx.Fail(w, http.StatusBadRequest, "", wrongType.Field+" has the wrong type", map[string]string{"field": wrongType.Field})
		return
	}
	_, malformed := errors.AsType[*json.SyntaxError](err)
	if err != nil && !malformed && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		// encoding/json has no error type for this.
		if field, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			field = strings.Trim(field, `"`)
			httpx.Fail(w, http.StatusBadRequest, "unknown_field", "unknown field: "+field, map[string]string{"field": field})
			return
		}
		// Such as an ID that is not a UUID.
		BadRequest(w, "invalid request body: "+strings.TrimPrefix(err.Error(), "json: "))
		return
	}
	BadRequest(w, "invalid request body: send one JSON object")
}
