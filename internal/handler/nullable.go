package handler

import "encoding/json"

// nullable tells null, which clears a value, from a field that a PATCH omits.
type nullable[T any] struct {
	provided bool
	value    *T
	err      error
}

// UnmarshalJSON keeps the error for decodeJSON, because encoding/json does not
// add the name of the field to an error from here.
func (v *nullable[T]) UnmarshalJSON(data []byte) error {
	v.provided = true
	v.err = json.Unmarshal(data, &v.value)
	return nil
}

func (v *nullable[T]) decodeErr() error { return v.err }
