package httpx

import (
	"encoding/json"
	"net/http"
)

type Failure struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

// JSON writes a response. An encoding error after headers have been sent
// cannot be reported to the client by a second response.
func JSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func Error(w http.ResponseWriter, status int, message string) {
	JSON(w, status, Failure{Error: message})
}
