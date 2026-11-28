package httpx

import (
	"encoding/json"
	"net/http"
)

type Failure struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

// JSON cannot report an encoding failure after committing the HTTP status.
func JSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func Error(w http.ResponseWriter, status int, message string) {
	JSON(w, status, Failure{Error: message})
}
