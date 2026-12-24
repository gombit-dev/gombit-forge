// Package githubexport is the GitHub side of Forge's optional "export to a
// GitHub repository" target (DESIGN.md §4.9, §32; M7 #85). It is a thin,
// well-scoped client over GitHub's OAuth and REST APIs: build the OAuth
// authorize URL, exchange the callback code for a token, create a repository,
// and push the exported project tree as a single commit via the Git Data API.
//
// Every network call takes an injectable *http.Client and reads its base URLs
// from Config, so the whole integration is exercised against an httptest server
// with no real GitHub credentials. The control-plane wiring (the OAuth connect
// flow, token storage and the export endpoint) consumes this package.
package githubexport

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// requestTimeout bounds each GitHub call, including reading the answer. Without
// it a call GitHub never answers would hold the export worker, and every job
// queued behind it, forever. A variable so tests can shorten it.
var requestTimeout = time.Minute

// ErrMaybeCreated is a CreateRepository that failed without GitHub saying whether
// it created the repository. GitHub creates it before it answers, so it may exist.
var ErrMaybeCreated = errors.New("githubexport: GitHub may have created the repository")

// Config carries the OAuth app credentials and the API/OAuth base URLs. The base
// URLs default to public GitHub when empty and are overridable for tests and for
// GitHub Enterprise.
type Config struct {
	ClientID     string
	ClientSecret string
	RedirectURL  string
	// OAuthBaseURL is the OAuth host (default https://github.com); APIBaseURL is
	// the REST host (default https://api.github.com).
	OAuthBaseURL string
	APIBaseURL   string
}

func (c Config) oauthBase() string {
	if c.OAuthBaseURL != "" {
		return strings.TrimRight(c.OAuthBaseURL, "/")
	}
	return "https://github.com"
}

func (c Config) apiBase() string {
	if c.APIBaseURL != "" {
		return strings.TrimRight(c.APIBaseURL, "/")
	}
	return "https://api.github.com"
}

// File is one file to push: a forward-slash repo-relative path, its content, and
// whether it is executable (so an exec bit survives the push, matching the ZIP
// export's mode handling).
type File struct {
	Path       string
	Content    []byte
	Executable bool
}

// Repo is the created repository, as much of it as callers need.
type Repo struct {
	// Name is the name GitHub created the repository under, which is not always
	// the requested one: it replaces characters it doesn't allow ("my app"
	// becomes "my-app"). Later calls must address the repository by it.
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	HTMLURL       string `json:"html_url"`
	Owner         Owner  `json:"owner"`
	DefaultBranch string `json:"default_branch"`
}

// Owner is a repository owner (the authenticated user), as much as callers need.
type Owner struct {
	Login string `json:"login"`
}

// AuthorizeURL builds the GitHub OAuth authorize URL for the connect flow. The
// state is an opaque anti-CSRF token the caller mints and later verifies on the
// callback; scope is "repo" so the token can create and push to a repository. It
// can't delete one: "delete_repo" would let it delete any repository of the user.
func AuthorizeURL(cfg Config, state string) string {
	q := url.Values{
		"client_id":    {cfg.ClientID},
		"redirect_uri": {cfg.RedirectURL},
		"scope":        {"repo"},
		"state":        {state},
	}
	return cfg.oauthBase() + "/login/oauth/authorize?" + q.Encode()
}

// ExchangeCode exchanges the OAuth callback code for an access token.
func ExchangeCode(ctx context.Context, client *http.Client, cfg Config, code string) (string, error) {
	form := url.Values{
		"client_id":     {cfg.ClientID},
		"client_secret": {cfg.ClientSecret},
		"code":          {code},
		"redirect_uri":  {cfg.RedirectURL},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		cfg.oauthBase()+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	var body struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
		ErrorDesc   string `json:"error_description"`
	}
	if err := do(client, req, http.StatusOK, &body); err != nil {
		return "", err
	}
	if body.Error != "" {
		return "", fmt.Errorf("githubexport: token exchange failed: %s (%s)", body.Error, body.ErrorDesc)
	}
	if body.AccessToken == "" {
		return "", fmt.Errorf("githubexport: token exchange returned no access token")
	}
	return body.AccessToken, nil
}

// CreateRepository creates a repository for the authenticated user. GitHub
// starts it with a commit holding a generated README (auto_init), because the
// Git Data API that PushFiles uses answers 409 on a repository without commits.
// PushFiles replaces that commit. When GitHub may have created the repository
// although the call failed, the error is ErrMaybeCreated.
func CreateRepository(ctx context.Context, client *http.Client, cfg Config, token, name string, private bool) (Repo, error) {
	payload := map[string]any{"name": name, "private": private, "auto_init": true}
	req, err := jsonRequest(ctx, http.MethodPost, cfg.apiBase()+"/user/repos", token, payload)
	if err != nil {
		return Repo{}, err
	}
	var repo Repo
	if err := do(client, req, http.StatusCreated, &repo); err != nil {
		var refused *statusError
		var network *net.OpError
		switch {
		case errors.As(err, &refused) && refused.code >= 400 && refused.code < 500:
			return Repo{}, err
		case errors.As(err, &network) && network.Op == "dial": // never sent
			return Repo{}, err
		}
		return Repo{}, fmt.Errorf("%w: %w", ErrMaybeCreated, err)
	}
	return repo, nil
}

// PushFiles pushes files to owner/repo as a single commit on branch via the Git
// Data API: a blob per file, one tree, one commit with no parent, then the
// branch moved to it. The branch must exist, as CreateRepository leaves it.
// Moving it is forced, since the new commit replaces the branch's history: the
// export ends up as the repository's only commit, without GitHub's README.
func PushFiles(ctx context.Context, client *http.Client, cfg Config, token, ownerName, repo, branch string, files []File, message string) error {
	if len(files) == 0 {
		return fmt.Errorf("githubexport: refusing to push an empty file set")
	}
	base := cfg.apiBase() + "/repos/" + ownerName + "/" + repo + "/git"

	type treeEntry struct {
		Path string `json:"path"`
		Mode string `json:"mode"`
		Type string `json:"type"`
		SHA  string `json:"sha"`
	}
	entries := make([]treeEntry, 0, len(files))
	for _, f := range files {
		var blob struct {
			SHA string `json:"sha"`
		}
		req, err := jsonRequest(ctx, http.MethodPost, base+"/blobs", token, map[string]any{
			"content":  base64.StdEncoding.EncodeToString(f.Content),
			"encoding": "base64",
		})
		if err != nil {
			return err
		}
		if err := do(client, req, http.StatusCreated, &blob); err != nil {
			return fmt.Errorf("githubexport: create blob %s: %w", f.Path, err)
		}
		mode := "100644"
		if f.Executable {
			mode = "100755"
		}
		entries = append(entries, treeEntry{Path: f.Path, Mode: mode, Type: "blob", SHA: blob.SHA})
	}

	var tree struct {
		SHA string `json:"sha"`
	}
	req, err := jsonRequest(ctx, http.MethodPost, base+"/trees", token, map[string]any{"tree": entries})
	if err != nil {
		return err
	}
	if err := do(client, req, http.StatusCreated, &tree); err != nil {
		return fmt.Errorf("githubexport: create tree: %w", err)
	}

	var commit struct {
		SHA string `json:"sha"`
	}
	req, err = jsonRequest(ctx, http.MethodPost, base+"/commits", token, map[string]any{
		"message": message,
		"tree":    tree.SHA,
		"parents": []string{},
	})
	if err != nil {
		return err
	}
	if err := do(client, req, http.StatusCreated, &commit); err != nil {
		return fmt.Errorf("githubexport: create commit: %w", err)
	}

	req, err = jsonRequest(ctx, http.MethodPatch, base+"/refs/heads/"+branch, token, map[string]any{
		"sha":   commit.SHA,
		"force": true,
	})
	if err != nil {
		return err
	}
	if err := do(client, req, http.StatusOK, nil); err != nil {
		return fmt.Errorf("githubexport: update ref: %w", err)
	}
	return nil
}

// jsonRequest builds a request with a JSON payload and the GitHub auth headers.
func jsonRequest(ctx context.Context, method, u, token string, payload any) (*http.Request, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	return req, nil
}

// statusError is an answer with another status than the expected one.
type statusError struct {
	code int
	msg  string
}

func (e *statusError) Error() string { return e.msg }

// do sends req, checks the status, and decodes the JSON body into out (nil to
// discard). A non-expected status is a *statusError carrying GitHub's message. The
// whole exchange has requestTimeout to finish.
func do(client *http.Client, req *http.Request, wantStatus int, out any) error {
	if client == nil {
		client = http.DefaultClient
	}
	ctx, cancel := context.WithTimeout(req.Context(), requestTimeout)
	defer cancel()
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != wantStatus {
		return &statusError{resp.StatusCode, fmt.Sprintf("githubexport: %s %s: unexpected status %d: %s",
			req.Method, req.URL.Path, resp.StatusCode, strings.TrimSpace(string(data)))}
	}
	if out == nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("githubexport: read response: %w", err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("githubexport: decode response: %w", err)
	}
	return nil
}
