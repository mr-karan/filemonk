package service

import (
	"bytes"
	_ "embed"
	"fmt"
	"html/template"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type fact struct{ Label, Value string }

type section struct {
	Heading   string
	Facts     []fact
	Link, URL string
}

type message struct {
	Subject, Preheader, Heading string
	Paragraphs                  []string
	Facts                       []fact
	Sections                    []section
	Button, URL, Reason         string
	TokenLink                   bool
	Preferences                 string
}

func mailName(v string) string {
	r := []rune(strings.Join(strings.Fields(v), " "))
	if len(r) > 60 {
		return string(r[:59]) + "…"
	}
	return string(r)
}

func (s *MailService) invitation(token string, ttl time.Duration) message {
	return message{
		Subject:    "Your invitation to FileMonk",
		Preheader:  "Choose a password to join.",
		Heading:    "You’re invited to FileMonk",
		Paragraphs: []string{"Choose a password to finish setting up your account. This link works once and expires in " + expiryDuration(ttl) + "."},
		Button:     "Set password",
		URL:        s.InviteLink(token),
		TokenLink:  true,
		Reason:     "An administrator invited this address to FileMonk.",
	}
}

func (s *MailService) passwordReset(token string, ttl time.Duration) message {
	return message{
		Subject:    "Reset your FileMonk password",
		Preheader:  "This link works once and expires in " + expiryDuration(ttl) + ".",
		Heading:    "Reset your password",
		Paragraphs: []string{"Choose a new password. This signs you out on every device. The link works once and expires in " + expiryDuration(ttl) + ".", "If you didn’t request a reset, ignore this email. Your password hasn’t changed."},
		Button:     "Reset password",
		URL:        s.baseURL + "/reset#" + token,
		TokenLink:  true,
		Reason:     "Someone requested a password reset for your account.",
	}
}

func (s *MailService) passwordChanged(at time.Time) message {
	return message{
		Subject:    "Your FileMonk password changed",
		Preheader:  "Contact your administrator if this wasn’t you.",
		Heading:    "Your password changed",
		Paragraphs: []string{"If this wasn’t you, choose “Forgot your password?” on the sign-in page and contact your administrator now."},
		Facts:      []fact{{"Changed", mailTime(at)}},
		Button:     "Go to sign-in",
		URL:        s.baseURL + "/login",
		Reason:     "This is the address on the account whose password changed.",
	}
}

func mailTime(t time.Time) string { return t.UTC().Format("2 Jan 2006 at 15:04 UTC") }

func (s *MailService) approvalRequest(person, email string) message {
	person = mailName(person)
	if person == "" {
		person = mailName(email)
	}
	return message{
		Subject:   person + " asked to join FileMonk",
		Preheader: "Review this sign-up before the person can sign in.",
		Heading:   "A sign-up needs your approval",
		Facts:     []fact{{"Name", person}, {"Email", strings.Join(strings.Fields(email), " ")}},
		Button:    "Review sign-ups",
		URL:       s.baseURL + "/admin/users?status=pending",
		Reason:    "You administer this FileMonk instance.",
	}
}

func (s *MailService) approved() message {
	return message{
		Subject:    "Your FileMonk account is ready",
		Preheader:  "An administrator approved your sign-up.",
		Heading:    "Your account is ready",
		Paragraphs: []string{"An administrator approved your sign-up."},
		Button:     "Sign in",
		URL:        s.baseURL + "/login",
		Reason:     "You asked to join FileMonk with this address.",
	}
}

func (s *MailService) testMessage() message {
	return message{
		Subject:    "FileMonk test message",
		Preheader:  "Your mail relay delivered this test.",
		Heading:    "Your mail relay works",
		Paragraphs: []string{"FileMonk sent this test through the configured relay."},
		Button:     "Review mail settings",
		URL:        s.baseURL + "/admin/settings/mail",
		Reason:     "An administrator selected your address for a delivery test.",
	}
}

func (s *MailService) projectAdded(actor, project, role, slug string) message {
	heading := mailName(actor) + " added you to " + mailName(project)
	return message{
		Subject:     heading,
		Preheader:   "Your project role is " + mailName(role) + ".",
		Heading:     heading,
		Facts:       []fact{{"Role", mailName(role)}},
		Button:      "Open project",
		URL:         s.projectURL(slug),
		Reason:      "You’re now a member of this project.",
		Preferences: s.baseURL + "/account",
	}
}

func (s *MailService) projectURL(slug string) string {
	return s.baseURL + "/p/" + url.PathEscape(slug) + "/"
}

func (s *MailService) shared(actor, project, kind, item, id string) message {
	if item == "" {
		item = project
	}
	heading := mailName(actor) + " shared \"" + mailName(item) + "\" with you"
	button, link := "View shared files", s.baseURL+"/shared"
	if kind == "folder" {
		button, link = "Open folder", link+"/folders/"+id
	}
	return message{
		Subject:     heading,
		Preheader:   "You have access to a " + kind + " in " + mailName(project) + ".",
		Heading:     heading,
		Facts:       []fact{{"Project", mailName(project)}},
		Button:      button,
		URL:         link,
		Reason:      "Someone shared this " + kind + " directly with your account.",
		Preferences: s.baseURL + "/account",
	}
}

func (s *MailService) dropped(project, slug, folder, id string, count int64, files []string) message {
	if folder == "" {
		folder = project
	}
	heading := countFiles(count, "file") + " arrived in " + mailName(folder)
	facts := []fact{{"Project", mailName(project)}, {"Folder", mailName(folder)}}
	for _, f := range files {
		facts = append(facts, fact{"File", mailName(f)})
	}
	return message{
		Subject:     heading,
		Preheader:   "New files arrived through your file drop.",
		Heading:     heading,
		Facts:       facts,
		Button:      "Open folder",
		URL:         s.projectURL(slug) + "folders/" + id,
		Reason:      "You created the file-drop link for this folder.",
		Preferences: s.baseURL + "/account",
	}
}

func countFiles(count int64, one string) string {
	if count == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %ss", count, one)
}

// newFiles is what one watched folder adds to an email. Names can hold fewer
// files than Count.
type newFiles struct {
	Folder, Page string
	Count        int64
	Names        []string
}

func (f newFiles) facts() []fact {
	facts := make([]fact, 0, len(f.Names)+1)
	for _, name := range f.Names {
		facts = append(facts, fact{"File", mailName(name)})
	}
	if more := f.Count - int64(len(f.Names)); more > 0 {
		facts = append(facts, fact{"Not listed", countFiles(more, "more file")})
	}
	return facts
}

// watched has no projectPage for a person who only has folders shared with them.
func (s *MailService) watched(project, projectPage string, folders []newFiles) message {
	m := message{
		Preheader:   "People added files to a folder you watch.",
		Reason:      "You watch this folder.",
		Preferences: s.baseURL + "/account",
	}
	for i := range folders {
		if folders[i].Folder == "" {
			folders[i].Folder = project
		}
	}
	if len(folders) == 1 {
		folder := folders[0]
		m.Heading = countFiles(folder.Count, "new file") + " in " + mailName(folder.Folder)
		m.Facts = append([]fact{{"Project", mailName(project)}}, folder.facts()...)
		m.Button, m.URL = "Open folder", s.baseURL+folder.Page
	} else {
		var total int64
		for _, folder := range folders {
			total += folder.Count
			m.Sections = append(m.Sections, section{
				Heading: countFiles(folder.Count, "new file") + " in " + mailName(folder.Folder),
				Facts:   folder.facts(), Link: "Open folder", URL: s.baseURL + folder.Page,
			})
		}
		m.Heading = countFiles(total, "new file") + " in " + mailName(project)
		m.Preheader = "People added files to folders you watch."
		m.Reason = "You watch these folders."
		m.Button, m.URL = "View shared files", s.baseURL+"/shared"
		if projectPage != "" {
			m.Button, m.URL = "Open project", s.baseURL+projectPage
		}
	}
	m.Subject = m.Heading
	return m
}

func (s *MailService) tokenExpiry(token, account, serviceID string, expiry time.Time) message {
	reason, link := "This access token belongs to your account.", s.baseURL+"/tokens"
	facts := []fact{{"Expires", mailTime(expiry)}}
	if serviceID != "" {
		reason = "You administer the instance that manages this service account."
		link = s.baseURL + "/admin/service-accounts/" + serviceID + "/tokens"
		facts = append(facts, fact{"Service account", mailName(account)})
	}
	heading := "Access token \"" + mailName(token) + "\" expires soon"
	return message{
		Subject:     heading,
		Preheader:   "Replace the token before " + mailTime(expiry) + ".",
		Heading:     heading,
		Paragraphs:  []string{"Create a replacement and update any apps that use this token before it expires."},
		Facts:       facts,
		Button:      "Manage tokens",
		URL:         link,
		Reason:      reason,
		Preferences: s.baseURL + "/account",
	}
}

func (s *MailService) storageWarning(project, slug string) message {
	heading := mailName(project) + " has used at least 90% of its storage"
	return message{
		Subject:     heading,
		Preheader:   "Free up space before uploads stop.",
		Heading:     heading,
		Paragraphs:  []string{"Remove files you no longer need or ask for a higher limit. Uploads stop when the storage is full."},
		Button:      "Review files",
		URL:         s.projectURL(slug),
		Reason:      "You manage these files.",
		Preferences: s.baseURL + "/account",
	}
}

//go:embed mail.html
var mailLayout string

// Names can look like an address, and mail clients turn those into links. A
// tag inside the address stops that, and unlike a zero-width space it does not
// end up in copied text or look like hidden text to a spam filter.
var addressPart = regexp.MustCompile(`([.@:])([^[:space:]])`)

var mailHTML = template.Must(template.New("mail").Funcs(template.FuncMap{
	"unlinked": func(text string) template.HTML {
		return template.HTML(addressPart.ReplaceAllString(template.HTMLEscapeString(text), "<span>$1</span>$2")) //nolint:gosec // Escaped above.
	},
	// html/template removes literal comments, including Outlook's width fallback.
	"outlookStart": func() template.HTML {
		return `<!--[if mso]><table role="presentation" width="560"><tr><td><![endif]-->`
	},
	"outlookEnd": func() template.HTML { return `<!--[if mso]></td></tr></table><![endif]-->` },
}).Parse(mailLayout))

func writeFacts(plain *strings.Builder, facts []fact) {
	for _, row := range facts {
		fmt.Fprintf(plain, "%s: %s\n", row.Label, row.Value)
	}
	if len(facts) > 0 {
		plain.WriteString("\n")
	}
}

func (m message) render(host string) (string, string, error) {
	var plain strings.Builder
	fmt.Fprintf(&plain, "%s\n\n", m.Heading)
	for _, p := range m.Paragraphs {
		fmt.Fprintf(&plain, "%s\n\n", p)
	}
	writeFacts(&plain, m.Facts)
	for _, part := range m.Sections {
		fmt.Fprintf(&plain, "%s\n\n", part.Heading)
		writeFacts(&plain, part.Facts)
		fmt.Fprintf(&plain, "%s\n%s\n\n", part.Link, part.URL)
	}
	fmt.Fprintf(&plain, "%s\n%s\n\nFileMonk at %s\n%s\n", m.Button, m.URL, host, m.Reason)
	if m.Preferences != "" {
		fmt.Fprintf(&plain, "Turn off these emails: %s\n", m.Preferences)
	}
	var html bytes.Buffer
	err := mailHTML.Execute(&html, struct {
		message
		Host string
	}{m, host})
	return plain.String(), html.String(), err
}
