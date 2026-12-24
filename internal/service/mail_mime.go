package service

import (
	"fmt"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"
	"time"

	"github.com/google/uuid"
)

func buildMessage(fromName, fromAddr, to, host string, m message) (string, error) {
	for label, v := range map[string]string{
		"sender name": fromName, "sender address": fromAddr,
		"recipient": to, "subject": m.Subject, "unsubscribe link": m.Preferences,
	} {
		if strings.ContainsAny(v, "\r\n") {
			return "", fmt.Errorf("refusing to send: the %s contains a line break", label)
		}
	}
	from, err := mail.ParseAddress(fromAddr)
	if err != nil || from.Address != fromAddr {
		return "", fmt.Errorf("invalid sender address")
	}
	from.Name = mailName(fromName)
	rcpt, err := mail.ParseAddress(to)
	if err != nil || rcpt.Address != to {
		return "", fmt.Errorf("invalid recipient address")
	}
	plain, html, err := m.render(host)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	parts := multipart.NewWriter(&b)
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\n", strings.ReplaceAll(from.String(), "?= =?", "?=\r\n =?"), rcpt.String())
	// A name must not decode into a different subject.
	literal := strings.ReplaceAll(m.Subject, "=?", "= ?")
	subject := mime.BEncoding.Encode("UTF-8", literal)
	if subject != literal {
		subject = strings.ReplaceAll(subject, " ", "\r\n ")
	}
	fmt.Fprintf(&b, "Subject: %s\r\nDate: %s\r\n", subject, time.Now().Format(time.RFC1123Z))
	domain := fromAddr[strings.LastIndexByte(fromAddr, '@')+1:]
	fmt.Fprintf(&b, "Message-ID: <%s@%s>\r\nAuto-Submitted: auto-generated\r\n", uuid.New(), domain)
	if m.Preferences != "" {
		fmt.Fprintf(&b, "List-Unsubscribe: <%s>\r\n", m.Preferences)
	}
	fmt.Fprintf(&b, "MIME-Version: 1.0\r\nContent-Type: multipart/alternative;\r\n boundary=%q\r\n\r\n", parts.Boundary())
	for _, line := range strings.Split(b.String(), "\r\n") {
		if len(line) > 998 {
			return "", fmt.Errorf("mail header exceeds 998 bytes")
		}
	}
	for _, part := range []struct{ kind, body string }{{"text/plain", plain}, {"text/html", html}} {
		h := textproto.MIMEHeader{}
		h.Set("Content-Type", part.kind+"; charset=utf-8")
		h.Set("Content-Transfer-Encoding", "quoted-printable")
		w, err := parts.CreatePart(h)
		if err != nil {
			return "", err
		}
		enc := quotedprintable.NewWriter(w)
		if _, err := enc.Write([]byte(part.body)); err != nil {
			return "", err
		}
		if err := enc.Close(); err != nil {
			return "", err
		}
	}
	if err := parts.Close(); err != nil {
		return "", err
	}
	return b.String(), nil
}
