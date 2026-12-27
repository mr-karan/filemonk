package service

import (
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func examples() map[string]message {
	s := MailService{baseURL: "https://files.example.com"}
	at := time.Date(2027, 1, 19, 14, 5, 0, 0, time.UTC)
	return map[string]message{
		"invitation":       s.invitation("example-invitation", 7*24*time.Hour),
		"reset":            s.passwordReset("example-reset", 45*time.Minute),
		"password-changed": s.passwordChanged(at),
		"approval-request": s.approvalRequest("Zoë Example", "zoe@example.com"),
		"approved":         s.approved(),
		"test":             s.testMessage(),
		"project":          s.projectAdded("Priya", "Finance", "Editor", "finance"),
		"share-folder":     s.shared("Sam", "Finance", "folder", "Contracts", "d3a34995-e714-4282-9736-260667974e9a"),
		"share-file":       s.shared("Sam", "Finance", "file", "Invoice.pdf", ""),
		"file-drop":        s.dropped("Finance", "finance", "Invoices", "d3a34995-e714-4282-9736-260667974e9a", 3, []string{"January.pdf", "February.pdf", "March.pdf"}),
		"watched-folder":   s.watched("Finance", "/p/finance/", []newFiles{{"Reports", "/p/finance/folders/d3a34995-e714-4282-9736-260667974e9a", 12, []string{"January.pdf", "February.pdf"}}}),
		"watched-folders": s.watched("Finance", "", []newFiles{
			{"Reports", "/shared/folders/d3a34995-e714-4282-9736-260667974e9a", 1, []string{"January.pdf"}},
			{"Invoices", "/shared/folders/32598f2f-f807-4470-a2f1-47f953f4455c", 2, []string{"One.pdf", "Two.pdf"}},
		}),
		"personal-token": s.tokenExpiry("Desktop backup", "", "", at),
		"service-token":  s.tokenExpiry("Reports", "Accounting", "32598f2f-f807-4470-a2f1-47f953f4455c", at),
		"storage":        s.storageWarning("Finance", "finance"),
	}
}

func TestMailPreview(t *testing.T) {
	dir := os.Getenv("MAIL_PREVIEW_DIR")
	if dir == "" {
		t.Skip("use just mail-preview DIR")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for key, m := range examples() {
		plain, html, err := m.render("files.example.com")
		if err != nil {
			t.Fatal(err)
		}
		for ext, body := range map[string]string{".html": html, ".txt": plain} {
			if err := os.WriteFile(filepath.Join(dir, key+ext), []byte(body), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestMailAlternatives(t *testing.T) {
	seen := map[string]bool{}
	for key, m := range examples() {
		t.Run(key, func(t *testing.T) {
			raw, err := buildMessage("Équipe", "files@example.com", "alex@example.com", "files.example.com", m)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(raw, "\r\n") {
				if len(line) > 998 {
					t.Fatal("oversized line")
				}
			}
			msg, err := mail.ReadMessage(strings.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			h := msg.Header
			id := h.Get("Message-ID")
			if seen[id] || !strings.HasPrefix(id, "<") || !strings.HasSuffix(id, "@example.com>") || h.Get("Auto-Submitted") != "auto-generated" || h.Get("Bcc") != "" {
				t.Fatalf("unexpected headers: %v", h)
			}
			seen[id] = true
			subject, err := new(mime.WordDecoder).DecodeHeader(h.Get("Subject"))
			if err != nil || subject != m.Subject {
				t.Fatalf("subject %q: %v", subject, err)
			}
			from, err := h.AddressList("From")
			if err != nil || len(from) != 1 || from[0].Name != "Équipe" {
				t.Fatalf("from %v: %v", from, err)
			}
			want := "<https://files.example.com/account>"
			switch key {
			case "invitation", "reset", "password-changed", "approval-request", "approved", "test":
				want = ""
			}
			if h.Get("List-Unsubscribe") != want || h.Get("List-Unsubscribe-Post") != "" {
				t.Fatalf("wrong unsubscribe headers: %v", h)
			}
			kind, params, err := mime.ParseMediaType(h.Get("Content-Type"))
			if err != nil || kind != "multipart/alternative" {
				t.Fatalf("content type %s: %v", kind, err)
			}
			reader := multipart.NewReader(msg.Body, params["boundary"])
			for _, media := range []string{"text/plain", "text/html"} {
				part, err := reader.NextRawPart()
				if err != nil {
					t.Fatal(err)
				}
				if part.Header.Get("Content-Type") != media+"; charset=utf-8" || part.Header.Get("Content-Transfer-Encoding") != "quoted-printable" {
					t.Fatalf("part headers %v", part.Header)
				}
				data, err := io.ReadAll(quotedprintable.NewReader(part))
				if err != nil {
					t.Fatal(err)
				}
				body := string(data)
				fragments := []string{m.Button, m.URL, "FileMonk at files.example.com", m.Reason}
				for _, part := range m.Sections {
					fragments = append(fragments, part.Heading, part.Facts[0].Label, part.Link, part.URL)
				}
				for _, fragment := range fragments {
					if !strings.Contains(body, fragment) {
						t.Fatalf("missing %q in %s", fragment, media)
					}
				}
				if media == "text/html" {
					n := 1
					if key == "reset" || key == "invitation" {
						n = 2
					}
					if strings.Count(body, `"`+m.URL+`"`)+strings.Count(body, ">"+m.URL+"<") != n || strings.Contains(body, "<img") || strings.Contains(body, "<script") || strings.Contains(body, "Turn off these emails") != (want != "") {
						t.Errorf("unexpected markup: %s", body)
					}
				}
			}
			if _, err := reader.NextPart(); !errors.Is(err, io.EOF) {
				t.Fatal("expected two parts")
			}
		})
	}
}

func TestMailNamesStayText(t *testing.T) {
	s := MailService{baseURL: "https://files.example.com"}
	m := s.projectAdded("Zoë\r\nBcc:  other@example.com", "https://bad.example.com/<a>", "\t"+strings.Repeat("界", 100), "finance")
	raw, err := buildMessage("FileMonk", "files@example.com", "alex@example.com", "files.example.com", m)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if err != nil || msg.Header.Get("Bcc") != "" || subject != "Zoë Bcc: other@example.com added you to https://bad.example.com/<a>" {
		t.Fatalf("headers %v: %v", msg.Header, err)
	}
	plain, html, err := m.render("files.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(html, "bad.example.com") || strings.Contains(html, "<a>") || strings.Contains(html, "other@example.com") || !strings.Contains(html, "&lt;a&gt;") || !strings.Contains(plain, strings.Repeat("界", 59)+"…") {
		t.Fatalf("unsafe name: %s", html)
	}
}

func TestWatchedFolderNamesStayText(t *testing.T) {
	s := MailService{baseURL: "https://files.example.com"}
	hostile := "<b>https://bad.example.com</b>"
	for _, folders := range [][]newFiles{
		{{hostile, "/one", 1, []string{hostile}}},
		{{hostile, "/one", 1, []string{hostile}}, {"", "/two", 1, []string{hostile}}},
	} {
		plain, html, err := s.watched(hostile, "", folders).render("files.example.com")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(html, "<b>") || strings.Contains(html, "bad.example.com") || !strings.Contains(html, "&lt;b&gt;") || !strings.Contains(plain, hostile) {
			t.Errorf("unsafe name: %s", html)
		}
	}
}
