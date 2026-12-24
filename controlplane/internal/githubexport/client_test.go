package githubexport

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestAuthorizeURL(t *testing.T) {
	cfg := Config{ClientID: "cid", RedirectURL: "https://forge.example/cb", OAuthBaseURL: "https://gh.test"}
	got := AuthorizeURL(cfg, "state-xyz")

	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("authorize url not a url: %v", err)
	}
	if u.Host != "gh.test" || u.Path != "/login/oauth/authorize" {
		t.Errorf("authorize endpoint = %s%s, want gh.test/login/oauth/authorize", u.Host, u.Path)
	}
	q := u.Query()
	if q.Get("client_id") != "cid" || q.Get("redirect_uri") != "https://forge.example/cb" ||
		q.Get("scope") != "repo" || q.Get("state") != "state-xyz" {
		t.Errorf("authorize query missing/wrong: %v", q)
	}
}

func TestExchangeCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/login/oauth/access_token" || r.Method != http.MethodPost {
			t.Errorf("unexpected token request %s %s", r.Method, r.URL.Path)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		if r.Form.Get("code") != "the-code" || r.Form.Get("client_secret") != "secret" {
			t.Errorf("token exchange form wrong: %v", r.Form)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "gho_token123"})
	}))
	defer srv.Close()

	cfg := Config{ClientID: "cid", ClientSecret: "secret", RedirectURL: "https://forge.example/cb", OAuthBaseURL: srv.URL}
	token, err := ExchangeCode(context.Background(), srv.Client(), cfg, "the-code")
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if token != "gho_token123" {
		t.Errorf("token = %q, want gho_token123", token)
	}
}

func TestExchangeCodeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "bad_verification_code", "error_description": "expired"})
	}))
	defer srv.Close()
	cfg := Config{OAuthBaseURL: srv.URL}
	if _, err := ExchangeCode(context.Background(), srv.Client(), cfg, "x"); err == nil {
		t.Error("ExchangeCode must error when GitHub returns an error payload")
	}
}

func TestCreateRepository(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user/repos" || r.Method != http.MethodPost {
			t.Errorf("unexpected repo request %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("missing bearer token: %q", r.Header.Get("Authorization"))
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["name"] != "my app" || body["auto_init"] != true {
			t.Errorf("create-repo body wrong: %v", body)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name": "my-app", "full_name": "octo/my-app", "html_url": "https://gh.test/octo/my-app",
			"owner": map[string]string{"login": "octo"}, "default_branch": "main",
		})
	}))
	defer srv.Close()

	cfg := Config{APIBaseURL: srv.URL}
	repo, err := CreateRepository(context.Background(), srv.Client(), cfg, "tok", "my app", true)
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	// The created name, which GitHub normalized, not the requested one.
	if repo.Name != "my-app" || repo.FullName != "octo/my-app" || repo.Owner.Login != "octo" {
		t.Errorf("repo = %+v", repo)
	}
}

// TestPushFiles creates a repository and drives the whole Git Data API sequence
// against a fake GitHub. It asserts blobs → tree → commit → ref, with the tree
// referencing the pushed files and the branch moved to the created commit.
//
// Like GitHub, the fake answers 409 to every Git Data call while the repository
// has no commits, which it has only if it was created with auto_init (#251).
func TestPushFiles(t *testing.T) {
	hasCommits := false
	var treeEntries []map[string]any
	var refSHA string
	blobContents := map[string]string{} // decoded content -> sha

	mux := http.NewServeMux()
	mux.HandleFunc("POST /user/repos", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			AutoInit bool `json:"auto_init"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		hasCommits = body.AutoInit
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "my-app", "owner": map[string]string{"login": "octo"}, "default_branch": "main"})
	})
	mux.HandleFunc("/repos/octo/my-app/git/blobs", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Content, Encoding string
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Encoding != "base64" {
			t.Errorf("blob encoding = %q, want base64", body.Encoding)
		}
		dec, _ := base64.StdEncoding.DecodeString(body.Content)
		sha := "blob-" + string(dec) // deterministic fake sha keyed on content
		blobContents[string(dec)] = sha
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"sha": sha})
	})
	mux.HandleFunc("/repos/octo/my-app/git/trees", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tree     []map[string]any
			BaseTree string `json:"base_tree"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		treeEntries = body.Tree
		if body.BaseTree != "" {
			t.Errorf("base_tree = %q, want none: it would keep GitHub's generated README", body.BaseTree)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"sha": "tree-sha"})
	})
	mux.HandleFunc("/repos/octo/my-app/git/commits", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["tree"] != "tree-sha" {
			t.Errorf("commit tree = %v, want tree-sha", body["tree"])
		}
		if parents, _ := body["parents"].([]any); len(parents) != 0 {
			t.Errorf("commit parents = %v, want none: the export is the repository's only commit", parents)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"sha": "commit-sha"})
	})
	mux.HandleFunc("PATCH /repos/octo/my-app/git/refs/heads/main", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		// The commit doesn't descend from the branch's, so GitHub needs force.
		if body["force"] != true {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"message":"Update is not a fast forward"}`)
			return
		}
		refSHA, _ = body["sha"].(string)
		_ = json.NewEncoder(w).Encode(map[string]string{})
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/git/") && !hasCommits {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"message":"Git Repository is empty."}`)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	cfg := Config{APIBaseURL: srv.URL}
	files := []File{
		{Path: "go.mod", Content: []byte("module x")},
		{Path: "cmd/server/main.go", Content: []byte("package main")},
		{Path: "run.sh", Content: []byte("#!/bin/sh"), Executable: true},
	}
	repo, err := CreateRepository(context.Background(), srv.Client(), cfg, "tok", "my-app", true)
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	if err := PushFiles(context.Background(), srv.Client(), cfg, "tok", repo.Owner.Login, repo.Name, repo.DefaultBranch, files, "Initial export"); err != nil {
		t.Fatalf("push: %v", err)
	}

	if len(treeEntries) != 3 {
		t.Fatalf("tree has %d entries, want 3", len(treeEntries))
	}
	// The tree references files as blobs, by their created blob shas, with the
	// executable's mode preserved as 100755 and regular files as 100644.
	paths := map[string]string{}
	modes := map[string]string{}
	for _, e := range treeEntries {
		paths[e["path"].(string)] = e["sha"].(string)
		modes[e["path"].(string)] = e["mode"].(string)
		if e["type"] != "blob" {
			t.Errorf("tree entry type wrong: %v", e)
		}
	}
	if modes["go.mod"] != "100644" {
		t.Errorf("go.mod mode = %q, want 100644", modes["go.mod"])
	}
	if modes["run.sh"] != "100755" {
		t.Errorf("executable run.sh mode = %q, want 100755", modes["run.sh"])
	}
	if paths["go.mod"] != "blob-module x" || paths["cmd/server/main.go"] != "blob-package main" {
		t.Errorf("tree entries don't reference the pushed blobs: %v", paths)
	}
	if refSHA != "commit-sha" {
		t.Errorf("branch ref sha = %q, want commit-sha", refSHA)
	}
}

func TestPushFilesRejectsEmpty(t *testing.T) {
	if err := PushFiles(context.Background(), http.DefaultClient, Config{}, "t", "o", "r", "main", nil, "m"); err == nil {
		t.Error("PushFiles must reject an empty file set")
	}
}

// TestDoSurfacesGitHubError: a non-expected status returns GitHub's message.
func TestDoSurfacesGitHubError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"message":"name already exists on this account"}`)
	}))
	defer srv.Close()
	cfg := Config{APIBaseURL: srv.URL}
	_, err := CreateRepository(context.Background(), srv.Client(), cfg, "tok", "dup", false)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("error must surface GitHub's message; got %v", err)
	}
}

// TestCreateRepositoryReportsAnUnclearOutcome: GitHub creates the repository
// before it answers, so a request it may have acted on, with no usable answer, is
// ErrMaybeCreated. A refusal, or a request that never reached GitHub, is not.
func TestCreateRepositoryReportsAnUnclearOutcome(t *testing.T) {
	defer func(d time.Duration) { requestTimeout = d }(requestTimeout)
	requestTimeout = 50 * time.Millisecond

	status := func(code int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
		}
	}
	for name, tc := range map[string]struct {
		answer  http.HandlerFunc // nil: nothing listens
		unclear bool
	}{
		"no answer in time":   {func(_ http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body); <-r.Context().Done() }, true},
		"connection dropped":  {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, true},
		"answer cut off":      {status(http.StatusCreated, `{"name":`), true},
		"gateway error":       {status(http.StatusBadGateway, "bad gateway"), true},
		"name already taken":  {status(http.StatusUnprocessableEntity, `{"message":"name already exists"}`), false},
		"GitHub not reached":  {nil, false},
		"repository created":  {status(http.StatusCreated, `{"name":"my-app"}`), false},
		"credentials refused": {status(http.StatusUnauthorized, "{}"), false},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(tc.answer)
			defer srv.Close()
			if tc.answer == nil {
				srv.Close()
			}
			_, err := CreateRepository(context.Background(), nil, Config{APIBaseURL: srv.URL}, "tok", "my-app", true)
			if errors.Is(err, ErrMaybeCreated) != tc.unclear {
				t.Errorf("err = %v; want ErrMaybeCreated = %v", err, tc.unclear)
			}
		})
	}
}

// TestRequestsTimeOut: a GitHub that accepts a request and never finishes
// answering fails the call, though neither the caller's context nor its client
// has a deadline. The export worker's have none (#253).
func TestRequestsTimeOut(t *testing.T) {
	defer func(d time.Duration) { requestTimeout = d }(requestTimeout)
	requestTimeout = 50 * time.Millisecond

	for name, answer := range map[string]func(http.ResponseWriter){
		"no answer": func(http.ResponseWriter) {},
		"unfinished answer": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"name":`)
			w.(http.Flusher).Flush()
		},
	} {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				answer(w)
				<-release
			}))
			defer srv.Close()
			defer close(release)

			done := make(chan error, 1)
			go func() {
				_, err := CreateRepository(context.Background(), nil, Config{APIBaseURL: srv.URL}, "tok", "my-app", true)
				done <- err
			}()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("err = %v, want the deadline", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("still waiting for GitHub after 5s")
			}
		})
	}
}
