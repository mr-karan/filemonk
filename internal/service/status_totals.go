package service

import (
	"context"
	"strings"
	"time"
)

const (
	statusLargestTables = 5
	statusLargestPeople = 5
	statusActivityDays  = 7
)

type StatusDatabase struct {
	TotalsAt time.Time     `json:"totals_at"`
	Bytes    int64         `json:"bytes"`
	Tables   []StatusTable `json:"largest_tables"`
}

// StatusTable is a database table with its indexes.
type StatusTable struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

// Label names the tables that grow the way the rest of the interface does.
func (t StatusTable) Label() string {
	switch t.Name {
	case "audit_logs":
		return "Audit log"
	case "job_runs":
		return "Job history"
	case "file_revisions":
		return "Old versions"
	default:
		words := strings.ReplaceAll(t.Name, "_", " ")
		return strings.ToUpper(words[:1]) + words[1:]
	}
}

// StatusActivity holds totals of the last seven days, never what one person did.
type StatusActivity struct {
	TotalsAt     time.Time `json:"totals_at"`
	People       int64     `json:"people"`
	Uploads      int64     `json:"uploads"`
	Downloads    int64     `json:"downloads"`
	AgentActions int64     `json:"agent_actions"`
	// ConnectedApps are the apps that have access now.
	ConnectedApps int64 `json:"connected_apps"`
}

// StatusPeople counts accounts. Only ServiceAccounts counts service accounts.
type StatusPeople struct {
	TotalsAt           time.Time `json:"totals_at"`
	CanSignIn          int64     `json:"can_sign_in"`
	SignedIn7Days      int64     `json:"signed_in_last_7_days"`
	SignedIn30Days     int64     `json:"signed_in_last_30_days"`
	NeverSignedIn      int64     `json:"never_signed_in"`
	WaitingForApproval int64     `json:"waiting_for_approval"`
	Deactivated        int64     `json:"deactivated"`
	ServiceAccounts    int64     `json:"service_accounts"`

	Largest []StatusPerson `json:"largest"`
}

// StatusPerson is someone whose current files use much space.
type StatusPerson struct {
	Name         string     `json:"name"`
	Files        int64      `json:"files"`
	Bytes        int64      `json:"bytes"`
	LastSignInAt *time.Time `json:"last_sign_in_at"`
}

func (s *StatusService) databaseTotals(ctx context.Context) (StatusDatabase, error) {
	now := time.Now()
	size, largest, err := s.deps.Totals.DatabaseSize(ctx, statusLargestTables)
	if err != nil {
		return StatusDatabase{}, err
	}
	tables := make([]StatusTable, len(largest))
	for i, table := range largest {
		tables[i] = StatusTable(table)
	}
	return StatusDatabase{TotalsAt: now, Bytes: size, Tables: tables}, nil
}

func (s *StatusService) activityTotals(ctx context.Context) (StatusActivity, error) {
	now := time.Now()
	row, err := s.deps.Totals.Activity(ctx, now.AddDate(0, 0, -statusActivityDays))
	if err != nil {
		return StatusActivity{}, err
	}
	return StatusActivity{
		TotalsAt: now, People: row.People, Uploads: row.Uploads, Downloads: row.Downloads,
		AgentActions: row.AgentActions, ConnectedApps: row.ConnectedApps,
	}, nil
}

func (s *StatusService) peopleTotals(ctx context.Context) (StatusPeople, error) {
	now := time.Now()
	row, err := s.deps.Totals.People(ctx, now.AddDate(0, 0, -7), now.AddDate(0, 0, -30))
	if err != nil {
		return StatusPeople{}, err
	}
	largest, err := s.deps.Totals.LargestUploaders(ctx, statusLargestPeople)
	if err != nil {
		return StatusPeople{}, err
	}
	people := StatusPeople{
		TotalsAt: now, CanSignIn: row.CanSignIn, SignedIn7Days: row.SignedIn7Days, SignedIn30Days: row.SignedIn30Days,
		NeverSignedIn: row.NeverSignedIn, WaitingForApproval: row.Waiting, Deactivated: row.Deactivated,
		ServiceAccounts: row.ServiceAccounts, Largest: make([]StatusPerson, len(largest)),
	}
	for i, person := range largest {
		people.Largest[i] = StatusPerson{Name: person.Name, Files: person.Files, Bytes: person.Bytes, LastSignInAt: person.LastSignInAt}
	}
	return people, nil
}

// TotalsAt is when the oldest totals were read. It is zero if none loaded.
func (s Status) TotalsAt() (oldest time.Time) {
	consider := func(at time.Time) {
		if oldest.IsZero() || at.Before(oldest) {
			oldest = at
		}
	}
	if s.Storage != nil {
		consider(s.Storage.TotalsAt)
	}
	if s.Database != nil {
		consider(s.Database.TotalsAt)
	}
	if s.Activity != nil {
		consider(s.Activity.TotalsAt)
	}
	if s.People != nil {
		consider(s.People.TotalsAt)
	}
	return oldest
}
