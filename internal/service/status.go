package service

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/mr-karan/filemonk/internal/metrics"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/storage"
)

const (
	// statusTimeout is how long a request waits for one part of the status.
	statusTimeout = 2 * time.Second
	// statusTotalsAge is how long totals that read whole tables are kept.
	statusTotalsAge = time.Minute
	// statusTotalsTimeout is the most that reading them may take.
	statusTotalsTimeout = 30 * time.Second
	// statusTotalsOldest is how old they may be while newer ones are not there.
	statusTotalsOldest = 10 * time.Minute

	statusLargestProjects = 10
	statusAddedDays       = 30
	// almostFull is the share of a disk or a storage limit that is a problem.
	almostFull = 0.9
)

// Status is how the instance is doing. It never holds an address, a path or
// the text of an error, because those can name internal systems.
type Status struct {
	CheckedAt time.Time    `json:"checked_at"`
	Health    StatusHealth `json:"health"`
	Server    StatusServer `json:"server"`
	// Each of these is nil if its totals could not be read in time.
	Storage  *StatusStorage  `json:"storage"`
	Database *StatusDatabase `json:"database"`
	Activity *StatusActivity `json:"activity_last_7_days"`
	People   *StatusPeople   `json:"people"`
}

type StatusHealth struct {
	Healthy  bool            `json:"healthy"`
	Checks   []StatusCheck   `json:"checks"`
	Problems []StatusProblem `json:"problems"`
}

type StatusCheck struct {
	Name    string `json:"name"`
	Healthy bool   `json:"healthy"`
	Detail  string `json:"detail"`
}

// StatusProblem says what is wrong and which page helps.
type StatusProblem struct {
	Title    string `json:"title"`
	Detail   string `json:"detail,omitempty"`
	URL      string `json:"url,omitempty"`
	URLLabel string `json:"-"`
}

// StatusServer describes the server that answered. Other replicas have their
// own numbers.
type StatusServer struct {
	Version   string    `json:"version"`
	StartedAt time.Time `json:"started_at"`
	// The system may not say how much memory or CPU a process uses.
	MemoryBytes      int64    `json:"memory_bytes,omitempty"`
	MemoryLimitBytes int64    `json:"memory_limit_bytes,omitempty"`
	CPUPercent       *float64 `json:"cpu_percent,omitempty"`
	CPUs             int      `json:"cpus"`
	// Connections are to the database.
	ConnectionsInUse  int32 `json:"connections_in_use"`
	ConnectionsLimit  int32 `json:"connections_limit"`
	UploadsInProgress int64 `json:"uploads_in_progress"`
}

func (s StatusServer) MemoryPercent() float64 { return percentOf(s.MemoryBytes, s.MemoryLimitBytes) }
func (s StatusServer) ConnectionsPercent() float64 {
	return percentOf(int64(s.ConnectionsInUse), int64(s.ConnectionsLimit))
}

type StatusStorage struct {
	TotalsAt time.Time `json:"totals_at"`
	// The four sizes: files as they are now, their old versions, and the trash
	// with its old versions. Added counts files whose content is from the last
	// 30 days.
	Current     StatusSize       `json:"current"`
	OldVersions StatusSize       `json:"old_versions"`
	Trash       StatusSize       `json:"trash"`
	Added       StatusSize       `json:"added_last_30_days"`
	Projects    []StatusProject  `json:"largest_projects"`
	Locations   []StatusLocation `json:"locations"`
	full        []StatusProject
}

type StatusSize struct {
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
}

// StatusProject is a project or a personal workspace. Its size is what counts
// toward its limit: files and their old versions.
type StatusProject struct {
	Name       string  `json:"name"`
	Slug       string  `json:"slug"`
	Personal   bool    `json:"personal"`
	Files      int64   `json:"files"`
	Bytes      int64   `json:"bytes"`
	LimitBytes int64   `json:"limit_bytes,omitempty"`
	Percent    float64 `json:"percent_of_total"`
}

// StatusLocation is a place where files are stored. Its size includes old
// versions and trash.
type StatusLocation struct {
	Type     model.StorageBackend `json:"type"`
	Projects int64                `json:"projects"`
	Files    int64                `json:"files"`
	Bytes    int64                `json:"bytes"`
	// Object storage has no size of its own.
	FreeBytes *int64 `json:"free_bytes,omitempty"`
	DiskBytes *int64 `json:"disk_bytes,omitempty"`
}

func (l StatusLocation) Label() string { return storageLabel(l.Type) }

func (l StatusLocation) FreePercent() float64 {
	if l.FreeBytes == nil || l.DiskBytes == nil {
		return 0
	}
	return percentOf(*l.FreeBytes, *l.DiskBytes)
}

func storageLabel(backend model.StorageBackend) string {
	if backend == model.StorageBackendLocal {
		return "Local disk"
	}
	return "S3"
}

func percentOf(part, whole int64) float64 {
	if whole <= 0 {
		return 0
	}
	return 100 * float64(part) / float64(whole)
}

type StatusDeps struct {
	Totals   *repository.StatusRepository
	Jobs     *repository.JobRepository
	Backends *storage.Manager
	Audit    *AuditService
	Mail     *MailService
	Logger   *slog.Logger
	Version  string
}

// StatusService builds the Status page and its API answer.
type StatusService struct {
	deps      StatusDeps
	startedAt time.Time
	cpu       *cpuMeter
	running   context.Context //nolint:containedctx // Reads outlive the request that started them.
	stop      context.CancelFunc
	loads     singleflight.Group
	storage   keptTotals[StatusStorage]
	database  keptTotals[StatusDatabase]
	activity  keptTotals[StatusActivity]
	people    keptTotals[StatusPeople]
}

func NewStatusService(deps StatusDeps) *StatusService {
	running, stop := context.WithCancel(context.Background())
	return &StatusService{deps: deps, startedAt: time.Now(), cpu: startCPUMeter(), running: running, stop: stop}
}

// Close ends reads that still run, because the database waits for them to close.
func (s *StatusService) Close() {
	s.stop()
	s.cpu.Close()
}

// Status reads every part at the same time. A part that fails or takes too
// long is reported, and the rest is still there.
func (s *StatusService) Status(ctx context.Context) Status {
	status := Status{CheckedAt: time.Now(), Server: s.server()}

	var (
		wait       sync.WaitGroup
		database   = StatusCheck{Name: "Database", Healthy: true, Detail: "Answers"}
		jobs       = StatusCheck{Name: "Jobs", Healthy: true}
		files      = StatusCheck{Name: "Files", Healthy: true, Detail: "None missing"}
		dbProblems []StatusProblem
		jobProblem []StatusProblem
		filProblem []StatusProblem
		stores     []storeState
	)
	wait.Go(func() { dbProblems = s.checkDatabase(ctx) })
	wait.Go(func() { stores = s.checkStores(ctx) })
	wait.Go(func() { jobs.Detail, jobProblem = s.checkJobs(ctx) })
	wait.Go(func() { files.Detail, filProblem = s.checkFiles(ctx) })
	wait.Go(func() { status.Storage = loadTotals(ctx, s, "storage", &s.storage, s.storageTotals) })
	wait.Go(func() { status.Database = loadTotals(ctx, s, "database totals", &s.database, s.databaseTotals) })
	wait.Go(func() { status.Activity = loadTotals(ctx, s, "activity", &s.activity, s.activityTotals) })
	wait.Go(func() { status.People = loadTotals(ctx, s, "people", &s.people, s.peopleTotals) })
	wait.Wait()

	storageCheck := StatusCheck{Name: "Storage", Healthy: true, Detail: "Answers"}
	var storeProblems, roomProblems []StatusProblem
	if status.Storage != nil {
		for _, location := range status.Storage.Locations {
			// A store whose settings do not load is not in the manager.
			if !slices.ContainsFunc(stores, func(store storeState) bool { return store.backend == location.Type }) {
				stores = append(stores, storeState{backend: location.Type})
			}
		}
	}
	for _, store := range stores {
		if !store.answers {
			storeProblems = append(storeProblems, StatusProblem{
				Title: storageLabel(store.backend) + " does not answer", Detail: "Files there cannot be opened or uploaded.",
				URL: "/admin/settings/storage", URLLabel: "Open storage settings",
			})
		}
		if used := store.space.TotalBytes - store.space.FreeBytes; float64(used) > almostFull*float64(store.space.TotalBytes) {
			roomProblems = append(roomProblems, StatusProblem{
				Title:  "The local disk is almost full",
				Detail: fmt.Sprintf("%.0f%% is used.", percentOf(used, store.space.TotalBytes)),
				URL:    "/admin/settings/storage", URLLabel: "Open storage settings",
			})
		}
	}
	if status.Storage != nil {
		status.Storage.addSpace(stores)
		roomProblems = append(roomProblems, fullProjects(status.Storage.full)...)
	} else {
		roomProblems = append(roomProblems, StatusProblem{Title: "Storage limits could not be checked", Detail: "The database took too long or did not answer."})
	}

	lost, lossProblems := s.checkLosses()
	database.Healthy, storageCheck.Healthy = len(dbProblems) == 0, len(storeProblems) == 0
	jobs.Healthy, files.Healthy = len(jobProblem) == 0, len(filProblem) == 0
	if !database.Healthy {
		database.Detail = "Does not answer"
	}
	if !storageCheck.Healthy {
		storageCheck.Detail = "Does not answer"
	}
	status.Health = StatusHealth{
		Checks:   []StatusCheck{database, storageCheck, jobs, files, lost},
		Problems: slices.Concat(dbProblems, storeProblems, jobProblem, filProblem, lossProblems, roomProblems),
	}
	status.Health.Healthy = len(status.Health.Problems) == 0
	if status.Health.Healthy {
		status.Health.Problems = []StatusProblem{}
	}
	return status
}

func (s *StatusService) server() StatusServer {
	server := StatusServer{
		Version: s.deps.Version, StartedAt: s.startedAt, CPUPercent: s.cpu.percent(), CPUs: runtime.GOMAXPROCS(0),
		UploadsInProgress: int64(metrics.ActiveUploads.Get()),
	}
	server.MemoryBytes, server.MemoryLimitBytes = processMemory(os.DirFS("/"))
	server.ConnectionsInUse, server.ConnectionsLimit = s.deps.Totals.Connections()
	return server
}

func (s *StatusService) checkDatabase(ctx context.Context) []StatusProblem {
	_, err := load(ctx, s, "database", statusTimeout, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, s.deps.Totals.Ping(ctx)
	})
	if err != nil {
		return []StatusProblem{{Title: "The database does not answer"}}
	}
	return nil
}

type storeState struct {
	backend model.StorageBackend
	answers bool
	space   storage.Space
}

// checkStores asks each store on its own, so that one that hangs does not
// hide the state of another.
func (s *StatusService) checkStores(ctx context.Context) []storeState {
	names := s.deps.Backends.Configured()
	states := make([]storeState, len(names))
	var wait sync.WaitGroup
	for i, name := range names {
		wait.Go(func() {
			kind := model.StorageBackend(name)
			state, err := load(ctx, s, "store:"+name, statusTimeout, func(ctx context.Context) (storeState, error) {
				backend := s.deps.Backends.GetBackend(kind)
				if err := storage.Probe(ctx, backend); err != nil {
					return storeState{}, err
				}
				state := storeState{answers: true}
				if disk, ok := backend.(storage.SpaceReporter); ok {
					var err error
					if state.space, err = disk.Space(); err != nil {
						s.deps.Logger.Warn("could not read free disk space", "error", err)
					}
				}
				return state, nil
			})
			if err != nil {
				state = storeState{}
			}
			state.backend = kind
			states[i] = state
		})
	}
	wait.Wait()
	return states
}

func (s *StatusService) checkJobs(ctx context.Context) (string, []StatusProblem) {
	list, err := load(ctx, s, "jobs", statusTimeout, s.deps.Jobs.ListJobs)
	if err != nil {
		return "Not checked", []StatusProblem{{Title: "Background jobs could not be checked", URL: "/admin/jobs", URLLabel: "Open jobs"}}
	}
	healthy := 0
	var failing []string
	for _, job := range list {
		switch {
		case !job.Enabled:
		case job.LastError != nil:
			failing = append(failing, "“"+job.Description+"”")
		default:
			healthy++
		}
	}
	if len(failing) == 0 {
		return fmt.Sprintf("%d healthy", healthy), nil
	}
	return fmt.Sprintf("%d failing", len(failing)), []StatusProblem{{
		Title: counted(int64(len(failing)), "background job is failing", "background jobs are failing"), Detail: shortList(failing),
		URL: "/admin/jobs", URLLabel: "Open jobs",
	}}
}

func (s *StatusService) checkFiles(ctx context.Context) (string, []StatusProblem) {
	type findings struct {
		repository.FileFindings
		stuck int64
	}
	found, err := load(ctx, s, "files", statusTimeout, func(ctx context.Context) (f findings, err error) {
		if f.FileFindings, err = s.deps.Totals.FileFindings(ctx); err != nil {
			return f, err
		}
		f.stuck, err = s.deps.Totals.FailedDeletions(ctx)
		return f, err
	})
	if err != nil {
		return "Not checked", []StatusProblem{{Title: "Files could not be checked", URL: "/admin/jobs", URLLabel: "Open jobs"}}
	}

	detail := "None missing"
	var problems []StatusProblem
	switch found.Scan {
	case repository.ScanNotStarted:
		detail = "Not checked yet"
	case repository.ScanRunning:
		detail = "None missing so far"
	case repository.ScanUnread:
		detail = "Not all checked"
		problems = append(problems, StatusProblem{
			Title:  "Some files could not be checked",
			Detail: "Storage did not return them during the last check.", URL: "/admin/jobs", URLLabel: "Open jobs",
		})
	}
	var counts []string
	if found.Missing > 0 {
		counts = append(counts, fmt.Sprintf("%d missing", found.Missing))
		problems = append(problems, StatusProblem{
			Title:  counted(found.Missing, "file has no content in storage", "files have no content in storage"),
			Detail: "The server log names them. Restore them from a backup.", URL: "/admin/jobs", URLLabel: "Open jobs",
		})
	}
	if found.Damaged > 0 {
		counts = append(counts, fmt.Sprintf("%d damaged", found.Damaged))
		problems = append(problems, StatusProblem{
			Title:  counted(found.Damaged, "file is damaged", "files are damaged"),
			Detail: "The server log names them. Restore them from a backup.", URL: "/admin/jobs", URLLabel: "Open jobs",
		})
	}
	if len(counts) > 0 {
		detail = strings.Join(counts, ", ")
	}
	if found.stuck > 0 {
		problems = append(problems, StatusProblem{
			Title:  counted(found.stuck, "deleted file cannot be removed from storage", "deleted files cannot be removed from storage"),
			Detail: "FileMonk keeps trying.", URL: "/admin/settings/storage", URLLabel: "Open storage settings",
		})
	}
	return detail, problems
}

func (s *StatusService) checkLosses() (StatusCheck, []StatusProblem) {
	check := StatusCheck{Name: "Audit and email", Healthy: true, Detail: "Nothing lost"}
	var problems []StatusProblem
	if lost := s.deps.Audit.Lost(); lost > 0 {
		problems = append(problems, StatusProblem{
			Title: counted(lost, "audit entry was lost", "audit entries were lost"), Detail: "Since this server started.",
			URL: "/admin/audit", URLLabel: "Open audit log",
		})
	}
	if dropped := int64(metrics.MailDropped.Total()) + s.deps.Mail.Undelivered(); dropped > 0 {
		problems = append(problems, StatusProblem{
			Title: counted(dropped, "email was not sent", "emails were not sent"), Detail: "Since this server started.",
			URL: "/admin/settings/mail", URLLabel: "Open mail settings",
		})
	}
	if len(problems) > 0 {
		check.Healthy, check.Detail = false, "Some were lost"
	}
	return check, problems
}

// fullProjects has one problem for projects and one for personal workspaces,
// because different pages manage them.
func fullProjects(full []StatusProject) (problems []StatusProblem) {
	for _, group := range []struct {
		personal           bool
		many, url, urlText string
	}{
		{false, "projects", "/admin/projects", "Open projects"},
		{true, "personal workspaces", "/admin/personal-workspaces", "Open workspaces"},
	} {
		var names []string
		var used float64
		reached := 0
		for _, project := range full {
			if project.Personal != group.personal {
				continue
			}
			names, used = append(names, project.Name), percentOf(project.Bytes, project.LimitBytes)
			if project.Bytes >= project.LimitBytes {
				reached++
			}
		}
		state := "almost full"
		if reached == len(names) {
			state = "full"
		} else if reached > 0 {
			state = "full or almost full"
		}
		problem := StatusProblem{URL: group.url, URLLabel: group.urlText}
		switch len(names) {
		case 0:
			continue
		case 1:
			problem.Title, problem.Detail = names[0]+" is "+state, fmt.Sprintf("%.0f%% of its limit is used.", used)
		default:
			problem.Title, problem.Detail = fmt.Sprintf("%d %s are %s", len(names), group.many, state), shortList(names)
		}
		problems = append(problems, problem)
	}
	return problems
}

func (s *StatusService) storageTotals(ctx context.Context) (StatusStorage, error) {
	now := time.Now()
	usage, err := s.deps.Totals.ProjectUsage(ctx, now.AddDate(0, 0, -statusAddedDays))
	if err != nil {
		return StatusStorage{}, err
	}
	totals := StatusStorage{TotalsAt: now, Projects: []StatusProject{}, Locations: []StatusLocation{}}
	var limited int64
	for _, project := range usage {
		limited += project.LimitedBytes()
	}
	for _, name := range s.deps.Backends.Configured() {
		totals.Locations = append(totals.Locations, StatusLocation{Type: model.StorageBackend(name)})
	}
	for _, row := range usage {
		totals.Current.add(row.LiveFiles, row.LiveBytes)
		totals.OldVersions.add(row.Versions, row.VersionBytes)
		totals.Trash.add(row.TrashFiles, row.TrashBytes)
		totals.Added.add(row.AddedFiles, row.AddedBytes)
		at := slices.IndexFunc(totals.Locations, func(l StatusLocation) bool { return l.Type == row.Backend })
		if at < 0 {
			at = len(totals.Locations)
			totals.Locations = append(totals.Locations, StatusLocation{Type: row.Backend})
		}
		location := &totals.Locations[at]
		location.Projects++
		location.Files += row.LiveFiles
		location.Bytes += row.LimitedBytes() + row.TrashBytes

		project := StatusProject{
			Name: row.Name, Slug: row.Slug, Personal: row.Personal, Files: row.LiveFiles, Bytes: row.LimitedBytes(),
			LimitBytes: row.LimitBytes, Percent: percentOf(row.LimitedBytes(), limited),
		}
		if row.Personal {
			project.Name = row.OwnerName + "'s workspace"
		}
		if len(totals.Projects) < statusLargestProjects && project.Bytes > 0 {
			totals.Projects = append(totals.Projects, project)
		}
		if project.LimitBytes > 0 && float64(project.Bytes) > almostFull*float64(project.LimitBytes) {
			totals.full = append(totals.full, project)
		}
	}
	return totals, nil
}

func (size *StatusSize) add(files, bytes int64) {
	size.Files += files
	size.Bytes += bytes
}

// addSpace works on a copy of the locations: the totals are shared.
func (t *StatusStorage) addSpace(stores []storeState) {
	t.Locations = slices.Clone(t.Locations)
	for _, store := range stores {
		for i := range t.Locations {
			if t.Locations[i].Type == store.backend && store.space.TotalBytes > 0 {
				t.Locations[i].FreeBytes, t.Locations[i].DiskBytes = &store.space.FreeBytes, &store.space.TotalBytes
			}
		}
	}
}

func counted(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// shortList names the first three.
func shortList(names []string) string {
	if len(names) > 3 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:3], ", "), len(names)-3)
	}
	return strings.Join(names, ", ")
}

// keptTotals holds totals that are too expensive to read for each request.
type keptTotals[T any] struct {
	mu     sync.Mutex
	value  T
	readAt time.Time
}

func (k *keptTotals[T]) get() (*T, time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	value := k.value
	return &value, time.Since(k.readAt)
}

// loadTotals returns nil if there are no totals yet. A read that takes longer
// than a request waits goes on, so that a later request finds its result.
func loadTotals[T any](ctx context.Context, s *StatusService, name string, kept *keptTotals[T], read func(context.Context) (T, error)) *T {
	if value, age := kept.get(); age < statusTotalsAge {
		return value
	}
	value, err := load(ctx, s, name, statusTotalsTimeout, func(ctx context.Context) (T, error) {
		value, err := read(ctx)
		if err == nil {
			kept.mu.Lock()
			kept.value, kept.readAt = value, time.Now()
			kept.mu.Unlock()
		}
		return value, err
	})
	if err == nil {
		return &value
	}
	if value, age := kept.get(); age < statusTotalsOldest {
		return value
	}
	return nil
}

// load runs read once for everyone who asks at the same time, for at most
// limit. The request waits no longer than statusTimeout, even if read ignores
// its context as a hung disk does. The next request then waits for that read
// instead of adding another.
func load[T any](ctx context.Context, s *StatusService, name string, limit time.Duration, read func(context.Context) (T, error)) (T, error) {
	done := s.loads.DoChan(name, func() (any, error) {
		// Not the context of the request: whoever asked first may leave while
		// others wait.
		ctx, cancel := context.WithTimeout(s.running, limit)
		defer cancel()
		value, err := read(ctx)
		if err != nil {
			s.deps.Logger.Warn("a status check failed", "check", name, "error", err)
		}
		return value, err
	})

	var zero T
	timeout := time.NewTimer(statusTimeout)
	defer timeout.Stop()
	select {
	case result := <-done:
		if result.Err != nil {
			return zero, result.Err
		}
		return result.Val.(T), nil
	case <-timeout.C:
		return zero, context.DeadlineExceeded
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}
