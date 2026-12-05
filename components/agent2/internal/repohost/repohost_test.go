package repohost

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type recorded struct {
	method, path, query, auth string
	body                      map[string]any
}

// fakeHost records requests and answers them with handle.
func fakeHost(t *testing.T, handle func(r recorded) (int, string)) (*httptest.Server, *[]recorded) {
	var mu sync.Mutex
	var reqs []recorded
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rec := recorded{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, auth: r.Header.Get("Authorization")}
		_ = json.Unmarshal(b, &rec.body)
		mu.Lock()
		reqs = append(reqs, rec)
		mu.Unlock()
		code, body := handle(rec)
		w.WriteHeader(code)
		io.WriteString(w, body)
	}))
	t.Cleanup(ts.Close)
	return ts, &reqs
}

func opts(host, api, repoURL string) Options {
	return Options{Host: host, APIBase: api, RepoURL: repoURL, Token: "pat", Source: "feature-1-x", Target: "staging", Title: "AI Implementation feature(1): T", Sleep: func(time.Duration) {}}
}

func TestGitHubCreateAndMergeWithRetry(t *testing.T) {
	merges := 0
	ts, reqs := fakeHost(t, func(r recorded) (int, string) {
		switch {
		case r.method == "GET":
			return 200, `[]`
		case r.method == "POST" && r.path == "/repos/acme/app/pulls":
			return 201, `{"number":12}`
		case r.method == "PUT" && r.path == "/repos/acme/app/pulls/12/merge":
			merges++
			if merges == 1 {
				return 405, `{"message":"Required status checks are pending"}`
			}
			return 200, `{"merged":true}`
		}
		return 500, "unexpected"
	})
	pr, err := CreateAndMerge(context.Background(), opts("github", ts.URL, "https://token:pat@github.com/acme/app.git"))
	if err != nil || pr != 12 || merges != 2 {
		t.Fatalf("pr %d err %v merges %d", pr, err, merges)
	}
	r := *reqs
	if r[0].auth != "token pat" || !strings.Contains(r[0].query, "head=acme%3Afeature-1-x") {
		t.Fatalf("list request %+v", r[0])
	}
	if r[1].body["head"] != "feature-1-x" || r[1].body["base"] != "staging" {
		t.Fatalf("create body %v", r[1].body)
	}
	if r[2].body["merge_method"] != "squash" {
		t.Fatalf("merge body %v", r[2].body)
	}
}

func TestGitHubConflictAndReuse(t *testing.T) {
	ts, reqs := fakeHost(t, func(r recorded) (int, string) {
		if r.method == "GET" {
			return 200, `[{"number":5}]`
		}
		return 409, `{"message":"Merge conflict"}`
	})
	_, err := CreateAndMerge(context.Background(), opts("", ts.URL, "https://github.com/acme/app"))
	if err == nil || !strings.Contains(err.Error(), "merge conflicts") {
		t.Fatalf("err %v", err)
	}
	if len(*reqs) != 2 || (*reqs)[1].path != "/repos/acme/app/pulls/5/merge" {
		t.Fatalf("existing PR should be reused: %+v", *reqs)
	}
}

func TestGiteaAndBitbucket(t *testing.T) {
	ts, reqs := fakeHost(t, func(r recorded) (int, string) {
		switch r.method {
		case "GET":
			return 200, `[]`
		case "POST":
			if strings.HasSuffix(r.path, "/merge") {
				return 200, ``
			}
			return 201, `{"number":3}`
		}
		return 500, ""
	})
	if pr, err := CreateAndMerge(context.Background(), opts("gitea", ts.URL, "http://u:pat@gitea.local/org/repo.git")); err != nil || pr != 3 {
		t.Fatalf("gitea %d %v", pr, err)
	}
	if m := (*reqs)[2]; m.path != "/repos/org/repo/pulls/3/merge" || m.body["Do"] != "squash" || m.body["delete_branch_after_merge"] != true {
		t.Fatalf("gitea merge %+v", m)
	}

	bb, breqs := fakeHost(t, func(r recorded) (int, string) {
		switch {
		case r.method == "GET":
			return 200, `{"values":[]}`
		case r.path == "/repositories/ws/slug/pullrequests":
			return 201, `{"id":9}`
		case r.path == "/repositories/ws/slug/pullrequests/9/merge":
			return 200, `{}`
		}
		return 500, ""
	})
	if pr, err := CreateAndMerge(context.Background(), opts("bitbucket", bb.URL, "https://x-token-auth:pat@bitbucket.org/ws/slug.git")); err != nil || pr != 9 {
		t.Fatalf("bitbucket %d %v", pr, err)
	}
	if (*breqs)[0].auth != "Bearer pat" || !strings.Contains((*breqs)[0].query, "source.branch.name") {
		t.Fatalf("bitbucket list %+v", (*breqs)[0])
	}
}

func TestAzureDevOps(t *testing.T) {
	polls := 0
	ts, reqs := fakeHost(t, func(r recorded) (int, string) {
		switch {
		case r.method == "GET" && strings.HasSuffix(r.path, "/pullrequests"):
			return 200, `{"count":0,"value":[]}`
		case r.method == "POST":
			return 201, `{"pullRequestId":44}`
		case strings.HasSuffix(r.path, "/connectionData"):
			return 200, `{"authenticatedUser":{"id":"user-1"}}`
		case r.method == "PATCH":
			return 200, `{}`
		case r.method == "GET" && strings.HasSuffix(r.path, "/pullrequests/44"):
			polls++
			if polls < 2 {
				return 200, `{"status":"active","mergeStatus":"queued"}`
			}
			return 200, `{"status":"completed"}`
		}
		return 500, ""
	})
	pr, err := CreateAndMerge(context.Background(), opts("azure-devops", ts.URL, "https://pat@dev.azure.com/org/proj/_git/repo"))
	if err != nil || pr != 44 {
		t.Fatalf("ado %d %v", pr, err)
	}
	var patch recorded
	for _, r := range *reqs {
		if r.method == "PATCH" {
			patch = r
		}
	}
	if patch.path != "/org/proj/_apis/git/repositories/repo/pullrequests/44" || patch.body["autoCompleteSetBy"].(map[string]any)["id"] != "user-1" {
		t.Fatalf("auto-complete %+v", patch)
	}
	if !strings.HasPrefix((*reqs)[0].auth, "Basic ") {
		t.Fatal("ADO uses basic auth")
	}
}

func TestErrors(t *testing.T) {
	if _, err := CreateAndMerge(context.Background(), Options{Host: "github", RepoURL: "x"}); err == nil || !strings.Contains(err.Error(), "repo_pat") {
		t.Fatalf("missing token: %v", err)
	}
	if _, err := CreateAndMerge(context.Background(), Options{Host: "svn", Token: "t"}); err == nil {
		t.Fatal("unknown host accepted")
	}
	_, _, err := ownerRepo("https://user:secret@host/")
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("ownerRepo error must not leak credentials: %v", err)
	}
}
