package octopus_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mattoddie/octopus-mcp/internal/config"
	"github.com/mattoddie/octopus-mcp/internal/octopus"
	"github.com/mattoddie/octopus-mcp/internal/octopus/octopustest"
)

func TestRedirectsAreNotFollowed(t *testing.T) {
	var reached atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		w.Write([]byte(`{}`))
	}))
	defer other.Close()
	same := httptest.NewServer(nil)
	defer same.Close()
	same.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/accounts/A-1234ABCD/" {
			// Even a same-host redirect isn't followed (it could downgrade to http).
			http.Redirect(w, r, same.URL+"/v1/elsewhere/", http.StatusFound)
			return
		}
		if r.URL.Path == "/v1/products/" {
			http.Redirect(w, r, other.URL+"/v1/products/", http.StatusMovedPermanently)
			return
		}
		reached.Add(1)
		w.Write([]byte(`{}`))
	})
	c := octopus.New(config.Octopus{APIKey: octopustest.APIKey, APIURL: same.URL, GraphQLURL: same.URL + "/v1/graphql/", Timeout: 5 * time.Second})
	for _, p := range []string{"/accounts/A-1234ABCD/", "/products/"} {
		err := c.Get(context.Background(), p, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "redirect") {
			t.Errorf("%s: %v", p, err)
		}
	}
	if reached.Load() != 0 {
		t.Errorf("a redirect was followed %d times", reached.Load())
	}
}

func TestOversizedResponsesAreRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"results":"`))
		chunk := []byte(strings.Repeat("a", 1<<20))
		for i := 0; i <= octopus.MaxResponseBytes>>20; i++ {
			w.Write(chunk)
		}
		w.Write([]byte(`"}`))
	}))
	defer srv.Close()
	c := octopus.New(config.Octopus{APIKey: octopustest.APIKey, APIURL: srv.URL, Timeout: 30 * time.Second})
	var out any
	if err := c.GetPublic(context.Background(), "/products/", nil, &out); err == nil || !strings.Contains(err.Error(), "larger than 64 MiB") {
		t.Errorf("oversized: %v", err)
	}
}

// gqlServer issues a token and answers every other GraphQL request with status.
func gqlServer(t *testing.T, status int, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "obtainKrakenToken") {
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"obtainKrakenToken": map[string]any{"token": "token-abcdefghijk", "refreshToken": "refresh-abcdefghijk"}}})
			return
		}
		calls.Add(1)
		w.WriteHeader(status)
		w.Write([]byte(`{"detail":"busy"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestMutationsAreNotRetriedOn503(t *testing.T) {
	var calls atomic.Int32
	srv := gqlServer(t, http.StatusServiceUnavailable, &calls)
	c := octopus.New(config.Octopus{APIKey: octopustest.APIKey, APIURL: srv.URL, GraphQLURL: srv.URL + "/v1/graphql/", Timeout: 5 * time.Second})
	err := c.GraphQL(context.Background(), `mutation { updateBoostCharge(input: {}) { id } }`, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "HTTP 503") || calls.Load() != 1 {
		t.Errorf("503 on POST: %v after %d calls", err, calls.Load())
	}

	// GET is still retried on 503.
	var gets atomic.Int32
	rest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gets.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{}`))
	}))
	defer rest.Close()
	c = octopus.New(config.Octopus{APIURL: rest.URL, Timeout: 5 * time.Second})
	if err := c.GetPublic(context.Background(), "/products/", nil, nil); err != nil || gets.Load() != 2 {
		t.Errorf("503 on GET: %v after %d calls", err, gets.Load())
	}
}

func TestPostsAreRetriedWhenRateLimited(t *testing.T) {
	var calls atomic.Int32
	srv := gqlServer(t, http.StatusTooManyRequests, &calls)
	c := octopus.New(config.Octopus{APIKey: octopustest.APIKey, APIURL: srv.URL, GraphQLURL: srv.URL + "/v1/graphql/", Timeout: 5 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := c.GraphQL(ctx, `query { a }`, nil, nil)
	if err == nil || calls.Load() != 4 {
		t.Errorf("429 on POST: %v after %d calls", err, calls.Load())
	}
}

func TestGraphQLErrorExtensionsAreRedacted(t *testing.T) {
	m, c := newClient(t)
	var first atomic.Value
	m.OnGraphQL(`query Leak`, func(r octopustest.GraphQLRequest) (any, []any) {
		first.CompareAndSwap(nil, r.Token)
		old := first.Load().(string)
		return nil, []any{map[string]any{
			"message":    "bad " + r.Token,
			"extensions": map[string]any{"errorCode": "KT-CT-4321", "errorDescription": "current " + r.Token + " old " + old + " key " + octopustest.APIKey, "boostChargeRefusalReasons": []any{"BC_" + r.Token}},
		}}
	})
	ctx := context.Background()
	err := c.GraphQL(ctx, `query Leak { a }`, nil, nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	firstToken := first.Load().(string)
	// After a refresh, the old token is still scrubbed.
	m.ExpireTokens()
	err2 := c.GraphQL(ctx, `query Leak { a }`, nil, nil)
	for _, e := range []error{err, err2} {
		msg := e.Error()
		if strings.Contains(msg, "eyJ") || strings.Contains(msg, firstToken) || strings.Contains(msg, octopustest.APIKey) || !strings.Contains(msg, "[redacted]") {
			t.Errorf("leak: %s", msg)
		}
	}
	if m.TokenRequests != 2 {
		t.Errorf("token requests: %d", m.TokenRequests)
	}
}

func TestRejectedAPIKeyBacksOff(t *testing.T) {
	m := octopustest.New()
	defer m.Server.Close()
	cfg := m.Config()
	cfg.APIKey = "not-the-right-key-0123"
	c := octopus.New(cfg)
	now := time.Now()
	c.Now = func() time.Time { return now }
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := c.GraphQL(ctx, `query { a }`, nil, nil); err == nil || !strings.Contains(err.Error(), "KT-CT-1135") {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if m.TokenRequests != 1 {
		t.Errorf("a rejected key was retried: %d token requests", m.TokenRequests)
	}
	now = now.Add(31 * time.Second)
	_ = c.GraphQL(ctx, `query { a }`, nil, nil)
	if m.TokenRequests != 2 {
		t.Errorf("no retry after the backoff: %d token requests", m.TokenRequests)
	}
}

// The Carbon Intensity API gets the same rules as Octopus: no credentials, and
// redirects are reported rather than followed.
func TestCarbonIntensityRequests(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		if r.URL.Path == "/moved" {
			http.Redirect(w, r, "/regional", http.StatusFound)
			return
		}
		w.Write([]byte(`{"data": {"regionid": 13}}`))
	}))
	defer srv.Close()
	cl := octopus.New(config.Octopus{APIKey: octopustest.APIKey, CarbonIntensityURL: srv.URL, Timeout: 5 * time.Second})
	var out octopus.Obj
	if err := cl.CarbonIntensity(context.Background(), "/regional", &out); err != nil || octopus.Str(out, "data", "regionid") != "13" {
		t.Fatalf("got %v, %v", out, err)
	}
	err := cl.CarbonIntensity(context.Background(), "/moved", &out)
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Errorf("redirect: %v", err)
	}
	if len(auth) != 2 || auth[0] != "" || auth[1] != "" {
		t.Errorf("credentials sent: %q", auth)
	}
}

// Octopus answers some requests with HTTP 410 DOMAIN_MIGRATED while it moves the
// API to a new domain. A public request follows it once to an allowed host; a
// request carrying the API key never does.
func TestDomainMigrated(t *testing.T) {
	var reached atomic.Int32
	var sawAuth atomic.Bool
	moved := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		if r.Header.Get("Authorization") != "" {
			sawAuth.Store(true)
		}
		w.Write([]byte(`{"count":1,"next":null,"results":[{"value_inc_vat":59.26}]}`))
	}))
	defer moved.Close()
	newPath := "" // when set, the notice points at a different path
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.RequestURI()
		if newPath != "" {
			p = newPath
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusGone)
		json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]any{
			"message":    "This API address has changed. Please use " + moved.URL + p,
			"extensions": map[string]any{"errorType": "DOMAIN_MIGRATED", "newUrl": moved.URL + p},
		}}})
	}))
	defer old.Close()
	c := octopus.New(config.Octopus{APIKey: octopustest.APIKey, APIURL: old.URL, GraphQLURL: old.URL + "/v1/graphql/", Timeout: 5 * time.Second})
	c.AllowMove = func(u *url.URL) bool { return "http://"+u.Host == moved.URL }
	ctx := context.Background()
	path := "/products/AGILE-24-10-01/electricity-tariffs/E-1R-AGILE-24-10-01-H/standing-charges/"
	q := url.Values{"period_from": {"2025-12-01T00:00:00Z"}}

	page, err := c.GetPages(ctx, path, q, false, 10)
	if err != nil || len(page.Results) != 1 || reached.Load() != 1 {
		t.Fatalf("public request: %v, %+v, reached %d", err, page, reached.Load())
	}

	reached.Store(0)
	err = c.Get(ctx, "/accounts/A-1234ABCD/", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "OCTOPUS_API_URL") || !strings.Contains(err.Error(), "This API address has changed") {
		t.Errorf("authenticated request: %v", err)
	}
	if reached.Load() != 0 || sawAuth.Load() {
		t.Errorf("an authenticated request followed the move (reached %d, sent key %v)", reached.Load(), sawAuth.Load())
	}

	newPath = "/v1/accounts/A-1234ABCD/"
	if err := c.GetPublic(ctx, path, q, nil); err == nil || reached.Load() != 0 {
		t.Errorf("a move to a different path was followed: %v, reached %d", err, reached.Load())
	}
	newPath = ""

	c.AllowMove = octopus.New(config.Octopus{}).AllowMove
	if err := c.GetPublic(ctx, path, q, nil); err == nil || reached.Load() != 0 {
		t.Errorf("a move to a host off the allowlist was followed: %v, reached %d", err, reached.Load())
	}
}

func TestDefaultAllowMove(t *testing.T) {
	allow := octopus.New(config.Octopus{}).AllowMove
	for raw, want := range map[string]bool{
		"https://api.oegb-kraken.energy/v1/products/":      true,
		"https://api.octopus.energy/v1/products/":          true,
		"http://api.oegb-kraken.energy/v1/products/":       false,
		"https://api.oegb-kraken.energy:8443/v1/products/": false,
		"https://user@api.oegb-kraken.energy/v1/products/": false,
		"https://oegb-kraken.energy.example.com/v1/":       false,
		"https://evil-oegb-kraken.energy/v1/":              false,
		"https://example.com/v1/products/":                 false,
	} {
		u, _ := url.Parse(raw)
		if got := allow(u); got != want {
			t.Errorf("%s: got %v, want %v", raw, got, want)
		}
	}
}
