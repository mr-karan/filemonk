package handler

import "encoding/json"

// nullableLimit distinguishes inheritance (null) from a field omitted in a PATCH.
type nullableLimit[T int | int64] struct {
	provided bool
	value    *T
}

func (v *nullableLimit[T]) UnmarshalJSON(data []byte) error {
	v.provided = true
	return json.Unmarshal(data, &v.value)
}
