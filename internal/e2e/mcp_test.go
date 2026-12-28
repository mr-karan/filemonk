package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/middleware"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

const mcpBase = "http://localhost:8080"

// mcpAgent is an MCP client connected with one access token.
type mcpAgent struct {
	t       *testing.T
	env     *testutil.TestEnv
	url     string
	session *mcp.ClientSession
	token   *model.PersonalAccessToken
	raw     string
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func connectAgent(t *testing.T, env *testutil.TestEnv, user *model.User, scope model.PATScope) *mcpAgent {
	t.Helper()
	ctx := context.Background()
	token, raw, err := env.PATRepo.Create(ctx, user.ID, "agent", nil, scope, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(env.Router)
	t.Cleanup(server.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "Test Client", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: server.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{raw}}, MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return &mcpAgent{t: t, env: env, url: server.URL, session: session, token: token, raw: raw}
}

type toolArgs map[string]any

func (a *mcpAgent) try(tool string, args toolArgs) (map[string]any, string) {
	a.t.Helper()
	result, err := a.session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		a.t.Fatalf("%s: %v", tool, err)
	}
	text := result.Content[0].(*mcp.TextContent).Text
	if result.IsError {
		return nil, text
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		a.t.Fatalf("%s returned text that is not JSON: %s", tool, text)
	}
	return out, ""
}

func (a *mcpAgent) call(tool string, args toolArgs) map[string]any {
	a.t.Helper()
	out, refusal := a.try(tool, args)
	if refusal != "" {
		a.t.Fatalf("%s %v was refused: %s", tool, args, refusal)
	}
	return out
}

func (a *mcpAgent) refused(tool string, args toolArgs, want string) {
	a.t.Helper()
	out, refusal := a.try(tool, args)
	if refusal == "" || !strings.Contains(refusal, want) {
		a.t.Errorf("%s %v: got %v, refusal %q; want a refusal with %q", tool, args, out, refusal, want)
	}
}

// transfer uses a link without credentials.
func (a *mcpAgent) transfer(method string, link any, body []byte) (int, string) {
	a.t.Helper()
	path, ok := strings.CutPrefix(link.(string), mcpBase)
	if !ok {
		a.t.Fatalf("link %v does not start with the base URL", link)
	}
	req, err := http.NewRequest(method, a.url+path, bytes.NewReader(body))
	if err != nil {
		a.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		a.t.Fatal(err)
	}
	return resp.StatusCode, string(got)
}

func values(list any, key string) []string {
	var got []string
	items, _ := list.([]any)
	for _, item := range items {
		value, _ := item.(map[string]any)[key].(string)
		got = append(got, value)
	}
	return got
}

func TestMCPAcceptsOnlyAccessTokens(t *testing.T) {
	env := testutil.NewTestEnv(t)
	user := env.CreateUser("ana@example.com", "Ana", false)
	agent := connectAgent(t, env, user, model.PATScope{})

	post := func(prepare func(*http.Request)) *httptest.ResponseRecorder {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		prepare(r)
		w := httptest.NewRecorder()
		env.Router.ServeHTTP(w, r)
		return w
	}
	session := env.GetToken(user)
	for name, prepare := range map[string]func(*http.Request){
		"no credentials": func(*http.Request) {},
		"session token":  func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+session) },
		"unknown token":  func(r *http.Request) { r.Header.Set("Authorization", "Bearer fm_pat_unknown") },
		"session cookie": func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: middleware.SessionCookie, Value: session})
			r.Header.Set("Origin", mcpBase)
		},
	} {
		w := post(prepare)
		if w.Code != http.StatusUnauthorized || !strings.HasPrefix(w.Header().Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: got %d %q", name, w.Code, w.Header().Get("WWW-Authenticate"))
		}
	}
	withToken := func(r *http.Request) { r.Header.Set("Authorization", "bearer "+agent.raw) }
	if w := post(withToken); w.Code != http.StatusOK {
		t.Errorf("an access token got %d: %s", w.Code, w.Body)
	}
	if err := env.PATRepo.Revoke(context.Background(), agent.token.ID, user.ID, nil); err != nil {
		t.Fatal(err)
	}
	if w := post(withToken); w.Code != http.StatusUnauthorized {
		t.Errorf("a revoked token got %d", w.Code)
	}
}

func TestMCPCanBeTurnedOff(t *testing.T) {
	env := testutil.NewTestEnv(t, func(c *config.Config) { c.Features.EnableMCP = false })
	_, raw, err := env.PATRepo.Create(context.Background(), env.CreateUser("ana@example.com", "Ana", false).ID, "agent", nil, model.PATScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if w := env.Request(http.MethodPost, "/mcp", nil, raw); w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
		t.Errorf("got %d with MCP off", w.Code)
	}
}

func TestMCPReadOnlyTokensSeeNoWriteTools(t *testing.T) {
	env := testutil.NewTestEnv(t)
	user := env.CreateUser("ana@example.com", "Ana", false)
	names := func(agent *mcpAgent) []string {
		list, err := agent.session.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tool := range list.Tools {
			names = append(names, tool.Name)
			if reads := slices.Contains([]string{"browse", "search", "fetch"}, tool.Name); tool.Annotations.ReadOnlyHint != reads {
				t.Errorf("%s: read-only hint is %v", tool.Name, tool.Annotations.ReadOnlyHint)
			}
		}
		slices.Sort(names)
		return names
	}
	if got, want := names(connectAgent(t, env, user, model.PATScope{ReadOnly: true})), []string{"browse", "fetch", "search"}; !slices.Equal(got, want) {
		t.Errorf("a read-only token sees %v", got)
	}
	want := []string{"browse", "create_folder", "fetch", "move", "restore", "search", "share", "trash", "unshare", "write_file"}
	if got := names(connectAgent(t, env, user, model.PATScope{})); !slices.Equal(got, want) {
		t.Errorf("a read-write token sees %v", got)
	}
	agent := connectAgent(t, env, user, model.PATScope{ReadOnly: true})
	if _, err := agent.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "trash", Arguments: toolArgs{"id": "x"}}); err == nil {
		t.Error("a read-only token could call trash")
	}
}

func TestMCPWorksWithFiles(t *testing.T) {
	env := testutil.NewTestEnv(t)
	user := env.CreateUser("ana@example.com", "Ana", false)
	env.CreateProject(user, "Reports", "reports")
	agent := connectAgent(t, env, user, model.PATScope{})

	if got := values(agent.call("browse", nil)["entries"], "id"); !slices.Equal(got, []string{"reports"}) {
		t.Fatalf("projects: %v", got)
	}
	agent.refused("write_file", toolArgs{"path": "reports/2026/q1/plan.md", "content": "x"}, "create_folder")
	if made := agent.call("create_folder", toolArgs{"path": "reports/2026/q1"}); made["created"] != true {
		t.Errorf("create_folder: %v", made)
	}
	if again := agent.call("create_folder", toolArgs{"path": "reports/2026/q1/"}); again["created"] != false {
		t.Errorf("creating the folder again: %v", again)
	}

	written := agent.call("write_file", toolArgs{"path": "reports/2026/q1/plan.md", "content": "first\nsecond\n"})["file"].(map[string]any)
	id, version := written["id"], written["version"]
	read := agent.call("fetch", toolArgs{"id": id})
	if read["text"] != "first\nsecond\n" || read["version"] != version || read["title"] != "plan.md" || read["total_lines"] != 2.0 {
		t.Errorf("fetch: %v", read)
	}
	if !strings.HasPrefix(read["url"].(string), mcpBase+"/p/reports/folders/") {
		t.Errorf("url: %v", read["url"])
	}
	if part := agent.call("fetch", toolArgs{"id": "reports/2026/q1/plan.md", "start_line": 2}); part["text"] != "second\n" {
		t.Errorf("second line: %v", part)
	}

	agent.refused("write_file", toolArgs{"path": "reports/2026/q1/plan.md", "content": "x"}, "pass its version")
	replaced := agent.call("write_file", toolArgs{"path": id, "content": "new", "version": version})
	if replaced["replaced"] != true {
		t.Errorf("replace: %v", replaced)
	}
	agent.refused("write_file", toolArgs{"path": id, "content": "late", "version": version}, "changed")
	if old := agent.call("fetch", toolArgs{"id": id, "version": version}); old["text"] != "first\nsecond\n" {
		t.Errorf("old version: %v", old)
	}
	if versions := values(agent.call("browse", toolArgs{"id": id})["versions"], "version"); len(versions) != 2 || !slices.Contains(versions, version.(string)) {
		t.Errorf("versions: %v", versions)
	}
	agent.call("restore", toolArgs{"id": id, "version": version})
	if back := agent.call("fetch", toolArgs{"id": id}); back["text"] != "first\nsecond\n" {
		t.Errorf("restored version: %v", back)
	}

	agent.call("create_folder", toolArgs{"path": "reports/archive"})
	moved := agent.call("move", toolArgs{"id": id, "to": "reports/archive"})["item"].(map[string]any)
	if moved["path"] != "reports/archive/plan.md" || moved["id"] != id {
		t.Errorf("move into a folder: %v", moved)
	}
	moved = agent.call("move", toolArgs{"id": id, "to": "reports/2026/final plan.md"})["item"].(map[string]any)
	if moved["path"] != "reports/2026/final plan.md" {
		t.Errorf("move and rename: %v", moved)
	}
	agent.call("write_file", toolArgs{"path": "reports/2026/other.md", "content": "o"})
	agent.refused("move", toolArgs{"id": "reports/2026/other.md", "to": "reports/2026/final plan.md"}, "exists")

	gone := agent.call("trash", toolArgs{"id": id})
	agent.refused("fetch", toolArgs{"id": id}, "nothing at")
	trash := agent.call("browse", toolArgs{"id": "reports", "trash": true})
	if got := values(trash["trash"], "id"); !slices.Equal(got, []string{gone["restore_id"].(string)}) {
		t.Errorf("trash: %v, want %v", got, gone["restore_id"])
	}
	restored := agent.call("restore", toolArgs{"id": gone["restore_id"]})["item"].(map[string]any)
	if restored["id"] != id || restored["path"] != "reports/2026/final plan.md" {
		t.Errorf("restore: %v", restored)
	}
	agent.refused("trash", toolArgs{"id": "reports"}, "root")
	notes := agent.call("write_file", toolArgs{"path": "reports/notes.unknown", "content": "n"})["file"].(map[string]any)
	if notes["mime_type"] != "text/plain; charset=utf-8" {
		t.Errorf("text with an unknown extension has type %v", notes["mime_type"])
	}
	agent.refused("browse", toolArgs{"id": "reports/../other"}, `".."`)
}

func TestMCPAuditNamesTheAgent(t *testing.T) {
	env := testutil.NewTestEnv(t)
	user := env.CreateUser("ana@example.com", "Ana", false)
	env.CreateProject(user, "Reports", "reports")
	agent := connectAgent(t, env, user, model.PATScope{})
	file := agent.call("write_file", toolArgs{"path": "reports/a.txt", "content": "a"})["file"].(map[string]any)
	agent.call("fetch", toolArgs{"id": file["id"]})

	for _, action := range []model.AuditAction{model.AuditFileUpload, model.AuditFileDownload} {
		var via, client, token, actor string
		deadline := time.Now().Add(5 * time.Second)
		for {
			err := env.DB.Pool.QueryRow(context.Background(),
				`SELECT metadata->>'via', metadata->>'client', metadata->>'token_id', actor_label FROM audit_logs WHERE action = $1`, string(action)).
				Scan(&via, &client, &token, &actor)
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %v", action, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if via != "mcp" || client != "Test Client" || token != agent.token.ID.String() || actor != user.Email {
			t.Errorf("%s: via %q, client %q, token %q, actor %q", action, via, client, token, actor)
		}
	}
}

func TestMCPKeepsToTheUsersAccess(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.com", "Owner", false)
	reports := env.CreateProject(owner, "Reports", "reports")
	secret := env.CreateProject(owner, "Secret", "secret")
	folder := env.CreateFolder(reports, owner, "public", nil)
	file := env.CreateFile(folder, owner, "notes.txt", []byte("hello"))
	hidden := env.CreateFile(env.GetRootFolder(secret), owner, "notes-hidden.txt", []byte("no"))

	// An instance administrator's token gives an agent no extra reach.
	admin := env.CreateUser("admin@example.com", "Admin", true)
	root := connectAgent(t, env, admin, model.PATScope{Admin: true})
	if got := root.call("browse", nil); got["total"] != 0.0 {
		t.Errorf("an administrator's agent sees %v", got)
	}
	missing := func(id string) string { return `There is nothing at "` + id + `", or the user cannot open it.` }
	for _, id := range []string{"secret", "secret/notes-hidden.txt", "secret/none.txt", "none", "file:" + hidden.ID.String(), "folder:" + folder.ID.String()} {
		if _, refusal := root.try("fetch", toolArgs{"id": id}); refusal != missing(id) {
			t.Errorf("%s: %q", id, refusal)
		}
	}

	// A viewer reads and cannot write.
	viewer := env.CreateUser("viewer@example.com", "Viewer", false)
	env.AddMember(reports.ID, viewer.ID, model.Role("viewer"))
	reader := connectAgent(t, env, viewer, model.PATScope{})
	fileID := "file:" + file.ID.String()
	if got := reader.call("fetch", toolArgs{"id": fileID}); got["text"] != "hello" {
		t.Errorf("viewer: %v", got)
	}
	for tool, args := range map[string]toolArgs{
		"write_file":    {"path": "reports/public/new.txt", "content": "x"},
		"create_folder": {"path": "reports/new"},
		"move":          {"id": fileID, "to": "reports/moved.txt"},
		"trash":         {"id": fileID},
		"share":         {"id": fileID, "with": []string{"admin@example.com"}},
	} {
		reader.refused(tool, args, "role does not allow")
	}
	reader.refused("write_file", toolArgs{"path": "reports/public/new.bin", "upload_link": true}, "role does not allow")

	// A shared folder opens itself and nothing around it.
	guest := env.CreateUser("guest@example.com", "Guest", false)
	if err := env.CreateShareGrant(context.Background(), &model.ShareGrant{
		ProjectID: reports.ID, ResourceType: model.ResourceTypeFolder, ResourceID: folder.ID,
		SubjectType: model.ShareSubjectUser, SubjectID: guest.ID, Role: "uploader", CreatedBy: owner.ID,
	}); err != nil {
		t.Fatal(err)
	}
	shared := connectAgent(t, env, guest, model.PATScope{})
	folderID := "folder:" + folder.ID.String()
	if got := values(shared.call("browse", nil)["entries"], "id"); !slices.Equal(got, []string{folderID}) {
		t.Errorf("guest sees %v", got)
	}
	if got := shared.call("fetch", toolArgs{"id": folderID + "/notes.txt"}); got["text"] != "hello" {
		t.Errorf("guest: %v", got)
	}
	if _, refusal := shared.try("browse", toolArgs{"id": "reports"}); refusal != missing("reports") {
		t.Errorf("guest browses the project: %q", refusal)
	}
	added := shared.call("write_file", toolArgs{"path": folderID + "/added.txt", "content": "x"})["file"].(map[string]any)
	shared.refused("trash", toolArgs{"id": added["id"]}, "role does not allow")
	if got := values(shared.call("search", toolArgs{"query": "notes"})["results"], "id"); !slices.Equal(got, []string{fileID}) {
		t.Errorf("guest finds %v", got)
	}

	// A token for one project reaches nothing else, not even shared items.
	env.AddMember(secret.ID, guest.ID, model.Role("viewer"))
	limited := connectAgent(t, env, guest, model.PATScope{ProjectID: &secret.ID})
	if got := values(limited.call("browse", nil)["entries"], "id"); !slices.Equal(got, []string{"secret"}) {
		t.Errorf("a token for one project sees %v", got)
	}
	limited.refused("fetch", toolArgs{"id": fileID}, "nothing at")
	if got := values(limited.call("search", toolArgs{"query": "notes"})["results"], "title"); !slices.Equal(got, []string{"notes-hidden.txt"}) {
		t.Errorf("a token for one project finds %v", got)
	}
}

func TestMCPRefusalsDoNotTellWhatExists(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.com", "Owner", false)
	secret := env.CreateProject(owner, "Secret", "secret")
	env.CreateFolder(secret, owner, "x", nil)
	user := env.CreateUser("ana@example.com", "Ana", false)
	mine := env.CreateProject(user, "Mine", "mine")
	env.CreateFile(env.GetRootFolder(mine), user, "a.txt", []byte("x"))
	agent := connectAgent(t, env, user, model.PATScope{})

	deep := strings.Repeat("/d", 25)
	for _, path := range []string{"secret/x/y", "secret/n/y", "none/x/y", "secret" + deep, "none" + deep, "secret/x", "secret", "none"} {
		want := `There is nothing at "` + path + `", or the user cannot open it.`
		if _, got := agent.try("create_folder", toolArgs{"path": path}); got != want {
			t.Errorf("create_folder %s: %q", path, got)
		}
		if _, got := agent.try("move", toolArgs{"id": "mine/a.txt", "to": path}); got != want {
			t.Errorf("move to %s: %q", path, got)
		}
		if _, got := agent.try("write_file", toolArgs{"path": path, "content": "x"}); got != want {
			t.Errorf("write_file %s: %q", path, got)
		}
	}
}

func TestMCPSharedItemsAreRenamedAndNotMoved(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.com", "Owner", false)
	project := env.CreateProject(owner, "Reports", "reports")
	folder := env.CreateFolder(project, owner, "public", nil)
	inside := env.CreateFile(folder, owner, "notes.txt", []byte("x"))
	env.CreateFolder(project, owner, "private", nil)
	other := env.CreateFolder(project, owner, "other", nil)
	lone := env.CreateFile(env.GetRootFolder(project), owner, "a.txt", []byte("x"))
	guest := env.CreateUser("guest@example.com", "Guest", false)
	for _, grant := range []model.ShareGrant{
		{ResourceType: model.ResourceTypeFolder, ResourceID: folder.ID},
		{ResourceType: model.ResourceTypeFolder, ResourceID: other.ID},
		{ResourceType: model.ResourceTypeFile, ResourceID: lone.ID},
	} {
		grant.ProjectID, grant.SubjectType, grant.SubjectID = project.ID, model.ShareSubjectUser, guest.ID
		grant.Role, grant.CreatedBy = "editor", owner.ID
		if err := env.CreateShareGrant(context.Background(), &grant); err != nil {
			t.Fatal(err)
		}
	}
	agent := connectAgent(t, env, guest, model.PATScope{})
	renamed := func(id, to, want string) {
		t.Helper()
		if got := agent.call("move", toolArgs{"id": id, "to": to})["item"].(map[string]any)["path"]; got != want {
			t.Errorf("renaming %s to %s gives %v", id, to, got)
		}
	}
	loneID, insideID, folderID := "file:"+lone.ID.String(), "file:"+inside.ID.String(), "folder:"+folder.ID.String()
	renamed(loneID, "reports/b.txt", "reports/b.txt")
	renamed(insideID, folderID+"/renamed.txt", "reports/public/renamed.txt")
	renamed(folderID, "reports/open", "reports/open")

	const refusal = "The user can rename this item but not move it."
	for _, to := range []string{"folder:" + other.ID.String(), "reports/private", "reports/private/x.txt", "reports/none/x.txt", "none/x.txt", "reports"} {
		agent.refused("move", toolArgs{"id": insideID, "to": to}, refusal)
	}
	agent.refused("move", toolArgs{"id": loneID, "to": "folder:" + other.ID.String()}, refusal)

	version := agent.call("fetch", toolArgs{"id": loneID})["version"]
	agent.refused("write_file", toolArgs{"path": loneID, "content": "y", "version": version}, "role does not allow")
}

func TestMCPSearchMatchesEveryWord(t *testing.T) {
	env := testutil.NewTestEnv(t)
	user := env.CreateUser("ana@example.com", "Ana", false)
	project := env.CreateProject(user, "Reports", "reports")
	folder := env.CreateFolder(project, user, "Quarterly", nil)
	env.CreateFile(folder, user, "plan.md", []byte("x"))
	env.CreateFile(env.GetRootFolder(project), user, "plan 100%.md", []byte("x"))
	env.CreateFile(env.GetRootFolder(project), user, "quarterly-plan-old.txt", []byte("x"))
	agent := connectAgent(t, env, user, model.PATScope{})
	for query, want := range map[string][]string{
		"PLAN quarterly plan": {"reports/quarterly-plan-old.txt", "reports/Quarterly/plan.md"},
		"100%":                {"reports/plan 100%.md"},
		"quarterly txt":       {"reports/quarterly-plan-old.txt"},
		"plan missing":        nil,
	} {
		if got := values(agent.call("search", toolArgs{"query": query})["results"], "path"); !slices.Equal(got, want) {
			t.Errorf("%q finds %v, want %v", query, got, want)
		}
	}

	// A word with more matches than one search reads does not hide the others.
	many := env.CreateFolder(project, user, "Many", nil)
	if _, err := env.DB.Pool.Exec(context.Background(), `INSERT INTO folders (project_id, parent_id, name, path, created_by)
		SELECT $1, $2, 'report ' || n, '/Many/report ' || n, $3 FROM generate_series(1000, 1300) n`, project.ID, many.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	env.CreateFile(many, user, "zz report q3.md", []byte("x"))
	out := agent.call("search", toolArgs{"query": "report q3"})
	if got := values(out["results"], "path"); !slices.Equal(got, []string{"reports/Many/zz report q3.md"}) || out["incomplete"] != true {
		t.Errorf("finds %v", out)
	}
	agent.refused("search", toolArgs{"query": " "}, "at least one word")
}

func TestMCPSharesWithPeopleAndTeams(t *testing.T) {
	env := testutil.NewTestEnv(t)
	owner := env.CreateUser("owner@example.com", "Owner", false)
	env.CreateUser("ben@example.com", "Ben", false)
	project := env.CreateProject(owner, "Reports", "reports")
	env.CreateFolder(project, owner, "public", nil)
	env.CreateGroup(owner, "Design")
	agent := connectAgent(t, env, owner, model.PATScope{})

	out := agent.call("share", toolArgs{"id": "reports/public", "with": []string{"Ben@example.com", "team:design"}, "role": "editor"})
	with := values(out["shared_with"], "with")
	slices.Sort(with)
	if !slices.Equal(with, []string{"ben@example.com", "team:Design"}) || !slices.Equal(values(out["shared_with"], "role"), []string{"editor", "editor"}) {
		t.Errorf("shared with %v", out["shared_with"])
	}
	out = agent.call("unshare", toolArgs{"id": "reports/public", "with": []string{"team: Design", "team:design"}})
	if got := values(out["shared_with"], "with"); !slices.Equal(got, []string{"ben@example.com"}) {
		t.Errorf("after unshare: %v", got)
	}
	agent.refused("unshare", toolArgs{"id": "reports/public", "with": []string{"team:Design"}}, "not shared with")
	agent.refused("share", toolArgs{"id": "reports/public", "with": []string{"nobody@example.com"}}, "Nobody on this server")
	agent.refused("share", toolArgs{"id": "reports/public", "with": []string{"team:None"}}, "no team")
	agent.refused("share", toolArgs{"id": "reports/public", "with": []string{"ben@example.com"}, "role": "owner"}, "invalid role")
	agent.refused("share", toolArgs{"id": "reports", "with": []string{"ben@example.com"}}, "whole project")
}

func TestMCPShowsImagesAndLinksToOtherFiles(t *testing.T) {
	env := testutil.NewTestEnv(t)
	user := env.CreateUser("ana@example.com", "Ana", false)
	project := env.CreateProject(user, "Reports", "reports")
	root := env.GetRootFolder(project)
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)
	env.CreateFile(root, user, "logo.png", png)
	binary := []byte("bin\x00ary")
	file := env.CreateFile(root, user, "data.bin", binary)
	utf16 := []byte{0xff, 0xfe, 'h', 0, 'i', 0}
	env.CreateFile(root, user, "windows.txt", utf16)
	agent := connectAgent(t, env, user, model.PATScope{ReadOnly: true})

	result, err := agent.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "fetch", Arguments: toolArgs{"id": "reports/logo.png"}})
	if err != nil || len(result.Content) != 2 {
		t.Fatalf("image: %v, %v", result, err)
	}
	if image, ok := result.Content[1].(*mcp.ImageContent); !ok || image.MIMEType != "image/png" || !bytes.Equal(image.Data, png) {
		t.Errorf("image content: %+v", result.Content[1])
	}
	if got := agent.call("fetch", toolArgs{"id": "reports/windows.txt"}); got["text"] != "hi" {
		t.Errorf("UTF-16 text: %v", got)
	}

	out := agent.call("fetch", toolArgs{"id": "reports/data.bin"})
	link := out["download_url"].(string)
	if status, body := agent.transfer(http.MethodGet, link, nil); status != http.StatusOK || body != string(binary) {
		t.Errorf("download: %d %q", status, body)
	}
	if redacted := middleware.RedactPath(strings.TrimPrefix(link, mcpBase)); redacted != "/mcp/files/[TOKEN]" {
		t.Errorf("the log shows %s", redacted)
	}
	forged := link[:len(link)-2] + "AA"
	if status, _ := agent.transfer(http.MethodGet, forged, nil); status != http.StatusNotFound {
		t.Errorf("a changed link got %d", status)
	}
	if status, _ := agent.transfer(http.MethodPut, link, []byte("x")); status != http.StatusNotFound {
		t.Errorf("a download link accepted an upload: %d", status)
	}

	// The link ends with the user's access, and with the token.
	if _, err := env.DB.Pool.Exec(context.Background(), `UPDATE files SET deleted_at = NOW() WHERE id = $1`, file.ID); err != nil {
		t.Fatal(err)
	}
	if status, _ := agent.transfer(http.MethodGet, link, nil); status != http.StatusNotFound {
		t.Errorf("a link to a deleted file got %d", status)
	}
	text := agent.call("fetch", toolArgs{"id": "reports/windows.txt", "link": true})["download_url"]
	if err := env.PATRepo.Revoke(context.Background(), agent.token.ID, user.ID, nil); err != nil {
		t.Fatal(err)
	}
	if status, _ := agent.transfer(http.MethodGet, text, nil); status != http.StatusNotFound {
		t.Errorf("a link from a revoked token got %d", status)
	}
}

func TestMCPUploadLinks(t *testing.T) {
	env := testutil.NewTestEnv(t)
	user := env.CreateUser("ana@example.com", "Ana", false)
	env.CreateProject(user, "Reports", "reports")
	agent := connectAgent(t, env, user, model.PATScope{})

	link := agent.call("write_file", toolArgs{"path": "reports/photo.bin", "upload_link": true})["upload_url"]
	status, body := agent.transfer(http.MethodPut, link, []byte("one\x00"))
	if status != http.StatusCreated {
		t.Fatalf("upload: %d %s", status, body)
	}
	var out struct{ File struct{ ID, Version string } }
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	// The link does not replace what it created.
	if status, _ := agent.transfer(http.MethodPut, link, []byte("two")); status != http.StatusConflict {
		t.Errorf("a second upload got %d", status)
	}
	replace := agent.call("write_file", toolArgs{"path": out.File.ID, "version": out.File.Version, "upload_link": true})["upload_url"]
	if status, body := agent.transfer(http.MethodPut, replace, []byte("two")); status != http.StatusOK {
		t.Errorf("replace: %d %s", status, body)
	}
	if status, _ := agent.transfer(http.MethodPut, replace, []byte("three")); status != http.StatusConflict {
		t.Errorf("replacing a changed file got %d", status)
	}
	if got := agent.call("fetch", toolArgs{"id": out.File.ID}); got["text"] != "two" {
		t.Errorf("contents: %v", got)
	}
}

func TestMCPLimitsCallsPerToken(t *testing.T) {
	env := testutil.NewTestEnv(t, func(c *config.Config) { c.RateLimit.AgentCalls = 2 })
	user := env.CreateUser("ana@example.com", "Ana", false)
	busy := connectAgent(t, env, user, model.PATScope{})
	busy.call("browse", nil)
	busy.call("browse", nil)
	busy.refused("browse", nil, "Too many calls")
	connectAgent(t, env, user, model.PATScope{}).call("browse", nil)
}
