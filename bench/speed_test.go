package e2e

import (
	"fmt"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestSpeed(t *testing.T) {
	mode := os.Getenv("SPEED_MODE")
	env := testutil.NewTestEnv(t, speedConfig(mode))
	owner := env.CreateUser("speed@example.test", "Speed", false)
	project := env.CreateProject(owner, "Speed", "speed")
	root := env.GetRootFolder(project)
	token := env.GetToken(owner)
	speedWebhook(t, env, mode, token)

	const warmup, count = 200, 1500
	measure := func(name string, one func(int)) {
		times := make([]time.Duration, 0, count)
		for i := range warmup + count {
			start := time.Now()
			one(i)
			if i >= warmup {
				times = append(times, time.Since(start))
			}
		}
		slices.Sort(times)
		var total time.Duration
		for _, d := range times {
			total += d
		}
		fmt.Printf("SPEED %s %s median_us=%d mean_us=%d p95_us=%d\n", mode, name,
			times[count/2].Microseconds(), (total / count).Microseconds(), times[count*95/100].Microseconds())
	}
	base := "/api/v1/projects/speed/files"
	content := make([]byte, 4096)
	measure("upload", func(i int) {
		req := multipartObjectWrite(t, base, fmt.Sprintf("upload-%d.bin", i), content)
		req.Header.Set("Authorization", "Bearer "+token)
		if res := sendStorageRequest(env, req); res.Code != http.StatusCreated {
			t.Fatalf("upload: %d %s", res.Code, res.Body)
		}
	})
	rows, err := env.DB.Pool.Query(t.Context(), `SELECT id::text FROM files WHERE folder_id = $1 ORDER BY id`, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	measure("delete", func(i int) {
		if res := env.Request(http.MethodDelete, base+"/"+ids[i], nil, token); res.Code != http.StatusNoContent {
			t.Fatalf("delete: %d %s", res.Code, res.Body)
		}
	})
	var events int
	_ = env.DB.Pool.QueryRow(t.Context(), `SELECT count(*) FROM file_events`).Scan(&events)
	fmt.Printf("EVENTS %s %d\n", mode, events)
}
