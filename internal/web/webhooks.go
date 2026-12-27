package web

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

var webhookVerbs = map[string]string{
	"uploaded": "uploaded", "version_created": "given a new version", "created": "created",
	"renamed": "renamed", "moved": "moved", "copied": "copied",
	"trashed": "moved to trash", "restored": "restored", "purged": "deleted for good",
}

type webhookEventGroup struct {
	Title  string
	Events []selectOption
}

var webhookEventGroups = []webhookEventGroup{
	{Title: "Files", Events: webhookEventOptions("file")},
	{Title: "Folders", Events: webhookEventOptions("folder")},
}

func webhookEventOptions(kind string) []selectOption {
	var options []selectOption
	for _, eventType := range model.FileEventTypes {
		if verb, ok := strings.CutPrefix(eventType, kind+"."); ok {
			options = append(options, selectOption{Value: eventType, Label: upperFirst(webhookVerbs[verb])})
		}
	}
	return options
}

// Types lists the group's event types, for its "Select all" button.
func (g webhookEventGroup) Types() []string {
	types := make([]string, 0, len(g.Events))
	for _, event := range g.Events {
		types = append(types, event.Value)
	}
	return types
}

type webhookRow struct{ repository.WebhookEndpoint }

// Events summarises the chosen event types, for example "Files: uploaded,
// renamed · Folders: all".
func (w webhookRow) Events() string {
	if len(w.EventTypes) == len(model.FileEventTypes) {
		return "All events"
	}
	var parts []string
	for _, group := range webhookEventGroups {
		var chosen []string
		for _, event := range group.Events {
			if slices.Contains(w.EventTypes, event.Value) {
				chosen = append(chosen, strings.ToLower(event.Label))
			}
		}
		switch len(chosen) {
		case 0:
		case len(group.Events):
			parts = append(parts, group.Title+": all")
		default:
			parts = append(parts, group.Title+": "+strings.Join(chosen, ", "))
		}
	}
	return strings.Join(parts, " · ")
}

type webhooksView struct {
	ProjectView
	Webhooks    []webhookRow
	EventGroups []webhookEventGroup
	Limit       int
	CanSign     bool
}

func (s *Server) WebhooksPage(w http.ResponseWriter, r *http.Request) {
	view, webhooks, err := s.projectWebhooks(r, "Webhooks")
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	rows := make([]webhookRow, 0, len(webhooks))
	for _, webhook := range webhooks {
		rows = append(rows, webhookRow{webhook})
	}
	s.render(w, r, "page-webhooks", webhooksView{
		ProjectView: view, Webhooks: rows, EventGroups: webhookEventGroups,
		Limit: repository.MaxWebhookEndpoints, CanSign: s.deps.Webhooks.CanSign(),
	})
}

type webhookDeliveryRow struct{ repository.WebhookDelivery }

func (d webhookDeliveryRow) Event() string {
	kind, verb, _ := strings.Cut(*d.EventType, ".")
	return upperFirst(kind) + " " + webhookVerbs[verb]
}

func (d webhookDeliveryRow) IsFolder() bool { return strings.HasPrefix(*d.EventType, "folder.") }

// ReasonText names the answer's status only for a delivery that failed: a
// cancelled one keeps the status of its last attempt.
func (d webhookDeliveryRow) ReasonText() string {
	if d.Reason == nil {
		return ""
	}
	reason := upperFirst(strings.Replace(*d.Reason, "endpoint", "webhook", 1))
	if d.ResponseStatus != nil && d.Status != "not_sent" {
		reason += fmt.Sprintf(" (%d)", *d.ResponseStatus)
	}
	return reason
}

// The template compares and counts with int.
func (d webhookDeliveryRow) AttemptCount() int { return int(d.Attempts) }
func (d webhookDeliveryRow) Skipped() int      { return int(d.SkippedCount) }

// CanRetry is false for the line that counts what a full queue left out.
func (d webhookDeliveryRow) CanRetry() bool {
	return d.EventID != nil && (d.Status == "failed" || d.Status == "not_sent")
}

type webhookDeliveriesView struct {
	ProjectView
	Webhook    webhookRow
	Deliveries []webhookDeliveryRow
	Page       pageNav
}

func (v webhookDeliveriesView) Active() bool { return v.Webhook.Enabled && v.Webhook.PausedAt == nil }

func (v webhookDeliveriesView) HasRetry() bool {
	return slices.ContainsFunc(v.Deliveries, webhookDeliveryRow.CanRetry)
}

func (s *Server) WebhookDeliveriesPage(w http.ResponseWriter, r *http.Request) {
	view, webhooks, err := s.projectWebhooks(r, "Webhook deliveries")
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	i := slices.IndexFunc(webhooks, func(webhook repository.WebhookEndpoint) bool { return webhook.ID == id })
	if err != nil || i < 0 {
		s.handleError(w, r, errNotFound)
		return
	}
	page := pageNumber(r)
	deliveries, total, err := s.deps.WebhookRepo.Deliveries(r.Context(), view.Project.ID, id, pageSize, (page-1)*pageSize)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	rows := make([]webhookDeliveryRow, 0, len(deliveries))
	for _, delivery := range deliveries {
		rows = append(rows, webhookDeliveryRow{delivery})
	}
	nav := makePageNav(r, page, total, pageSize)
	nav.PreviousLabel, nav.NextLabel = "Newer", "Older"
	s.render(w, r, "page-webhook-deliveries", webhookDeliveriesView{
		ProjectView: view, Webhook: webhookRow{webhooks[i]}, Deliveries: rows, Page: nav,
	})
}

func (s *Server) projectWebhooks(r *http.Request, title string) (ProjectView, []repository.WebhookEndpoint, error) {
	project, permissions, err := s.projectContext(r)
	if err != nil {
		return ProjectView{}, nil, err
	}
	if !permissions.CanManageWebhooks {
		return ProjectView{}, nil, errForbidden
	}
	webhooks, err := s.deps.WebhookRepo.List(r.Context(), project.ID)
	if err != nil {
		return ProjectView{}, nil, err
	}
	return s.projectPage(r, title+" | "+project.Name, "project."+project.Slug, project, permissions), webhooks, nil
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
