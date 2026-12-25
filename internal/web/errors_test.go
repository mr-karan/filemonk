package web

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestErrorLogsHideShareTokens(t *testing.T) {
	token := strings.Repeat("aB3_-xYz", 5)
	renderer, err := NewRenderer("", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	for name, fail := range map[string]func(*Server, http.ResponseWriter, *http.Request){
		"page failed": func(s *Server, w http.ResponseWriter, r *http.Request) {
			s.handleError(w, r, errors.New("database is down"))
		},
		"failed to render page": func(s *Server, w http.ResponseWriter, r *http.Request) {
			s.render(w, r, "no-such-page", nil)
		},
	} {
		var logs bytes.Buffer
		s := &Server{deps: Deps{Logger: slog.New(slog.NewTextHandler(&logs, nil))}, renderer: renderer}
		fail(s, httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/s/"+token, nil))
		if out := logs.String(); !strings.Contains(out, name) || strings.Contains(out, token) {
			t.Errorf("%s: log should name the failure and hide the token:\n%s", name, out)
		}
	}
}
