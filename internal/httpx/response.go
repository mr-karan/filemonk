package httpx

import (
	"bytes"
	"encoding/json"
	"net/http"
)

type Failure struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

// JSON sends an empty body if data cannot be encoded.
func JSON(w http.ResponseWriter, status int, data any) {
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(data)
	_ = WriteBody(w, status, "application/json", buf.Bytes())
}

func Error(w http.ResponseWriter, status int, message string) {
	JSON(w, status, Failure{Error: message})
}
