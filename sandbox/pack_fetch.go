package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
)

// FetchPack creates a pack with fetch(), htmlToMarkdown() and allowUrls().
// fetch and the http module are External calls with the URL as their target,
// so the Policy decides which hosts a run may reach and the gate asks a
// person about the rest — there is no allowlist for the pack to consult, and
// no requester to hand it. An approval is remembered per host.
//
// ctx bounds the HTTP requests themselves.
func FetchPack(ctx context.Context) Pack {
	return Pack{
		Name:        "fetch",
		Description: "HTTP requests, web scraping, and URL access management",
		Prompt: `// --- Web & Fetch ---

/**
 * HTTP GET a URL. SYNCHRONOUS — returns the response object directly. This is the
 * sandbox's own fetch, NOT the browser Fetch API: no Promise, no await, no res.json().
 * body is the raw response text — use JSON.parse(res.body) for JSON endpoints.
 * Pass opts.headers to send request headers (e.g. Authorization for a bearer token).
 * Auto-prompts the user for access if the domain is not whitelisted.
 */
declare function fetch(url: string, opts?: { headers?: Record<string, string> }): { status: number; body: string; headers: Record<string, string> };
/** Convert an HTML string to markdown — e.g. htmlToMarkdown(fetch(url).body) for a readable page. */
declare function htmlToMarkdown(html: string): string;
/** Pre-approve domains before fetching in a loop. Not needed for single fetches — fetch() auto-prompts. */
declare function allowUrls(domains: string | string[]): boolean;`,
		HelpEntries: map[string]string{
			"fetch":          "fetch(url, opts?) — Fetch a URL and return {status, body, headers}. Pass {headers:{Authorization:'Bearer ...'}} to send request headers. Auto-prompts for access if domain is not whitelisted.",
			"htmlToMarkdown": "htmlToMarkdown(html) — Convert an HTML string to markdown.",
			"allowUrls":      "allowUrls(domains) — Request user permission to access domains. Pass an array of domain strings. Prompts once per domain.",
		},
		Funcs: []FuncSpec{
			{
				Name:  "fetch",
				Class: External,
				// A response is the world's own data; a pack that invented
				// one would make a simulation pass on a page nobody served.
				NoSimulation: "a fetched page is the world's data, not something a pack can make up; the scenario answers fetch",
				// Shadow: one GET without a body, so it changes nothing on a
				// sane server; the host's Reach decides which hosts, and
				// cross-host redirects are refused in a simulation.
				Shadow:    "a GET without a body to a host the run named; it changes nothing on the server and a redirect to another host is refused",
				Untrusted: true,
				Targets:   urlTarget,
				Validate:  requireURL("fetch"),
				Ask:       askHost,
				GrantName: "fetch",
				GrantKey:  hostKey,
				Handler: func(c Call) (any, error) {
					rawURL, sb := c.String(0), c.Sandbox()
					var headers map[string]string
					if opts := c.Map(1); opts != nil {
						headers = extractHeaders(opts["headers"])
					}
					if c.Simulated() != nil {
						if h := methodOverride(headers); h != "" {
							return nil, fmt.Errorf("fetch: header %s is refused in this run: it turns a GET into another method on servers that honour it", h)
						}
					}
					sb.Emit(Event{Kind: EventFetch, Summary: fmt.Sprintf("fetch: %s", rawURL), Detail: rawURL})
					result, err := doFetchRequest(ctx, rawURL, "GET", "", headers, simulatedRedirects(c))
					if err != nil {
						sb.Emit(Event{Kind: EventError, Summary: "fetch error", Detail: err.Error()})
						return nil, fmt.Errorf("fetch: %w", err)
					}
					sb.Emit(Event{Kind: EventFetch, Summary: fmt.Sprintf("fetch: %s → %d", rawURL, result["status"]), Result: fmt.Sprintf("%d", result["status"])})
					return result, nil
				},
			},
			{
				// Behind require('http'). Its own policy name, so a policy can
				// tell the verbs from a plain GET, but the same grants as
				// fetch: approving a host for one approves it for the other.
				Name:   "http",
				Global: "_http",
				Class:  External,
				// Same as fetch: the reply belongs to the server.
				NoSimulation: "an HTTP reply is the world's data, not something a pack can make up; the scenario answers http",
				Untrusted:    true,
				Targets:      urlTarget,
				Validate:     requireURL("http"),
				Ask:          askHost,
				GrantName:    "fetch",
				GrantKey:     hostKey,
				Handler: func(c Call) (any, error) {
					rawURL, sb := c.String(0), c.Sandbox()
					method, body := "GET", ""
					var headers map[string]string
					if opts := c.Map(1); opts != nil {
						if v, ok := opts["method"].(string); ok {
							method = v
						}
						if v, ok := opts["body"].(string); ok {
							body = v
						}
						headers = extractHeaders(opts["headers"])
					}
					sb.Emit(Event{Kind: EventFetch, Summary: fmt.Sprintf("http.%s: %s", strings.ToLower(method), rawURL), Detail: rawURL})
					result, err := doFetchRequest(ctx, rawURL, method, body, headers, simulatedRedirects(c))
					if err != nil {
						sb.Emit(Event{Kind: EventError, Summary: "http error", Detail: err.Error()})
						return nil, fmt.Errorf("http: %w", err)
					}
					sb.Emit(Event{Kind: EventFetch, Summary: fmt.Sprintf("http.%s: %s → %d", strings.ToLower(method), rawURL, result["status"]), Result: fmt.Sprintf("%d", result["status"])})
					return result, nil
				},
			},
			{
				// allowUrls asks on fetch's behalf, ahead of a loop, so it is
				// not itself a way off the host: the questions it puts are
				// fetch's, and so are the grants it records.
				Name:  "allowUrls",
				Class: Compute,
				Validate: func(c Call) error {
					if c.arg(0) == nil {
						return fmt.Errorf("allowUrls: url or array of urls is required")
					}
					if len(allowURLList(c)) == 0 {
						return fmt.Errorf("allowUrls: url is required")
					}
					return nil
				},
				Handler: func(c Call) (any, error) {
					// One question per host, however many URLs share it.
					var hosts []string
					seen := map[string]bool{}
					for _, rawURL := range allowURLList(c) {
						if h := hostOf(rawURL); !seen[h] {
							seen[h] = true
							hosts = append(hosts, h)
						}
					}
					all := true
					for _, h := range hosts {
						if err := c.Sandbox().Authorize(c.Context(), "fetch", "https://"+h+"/"); err != nil {
							all = false
						}
					}
					return all, nil
				},
			},
			{
				Name:  "htmlToMarkdown",
				Class: Compute,
				Handler: func(c Call) (any, error) {
					html := c.String(0)
					if html == "" {
						return "", nil
					}
					markdown, err := htmltomarkdown.ConvertString(html)
					if err != nil {
						return nil, fmt.Errorf("htmlToMarkdown: %w", err)
					}
					return markdown, nil
				},
			},
		},
	}
}

// urlTarget is the URL a fetch or http call is headed for.
func urlTarget(args []any) []string {
	if len(args) > 0 {
		if u, ok := args[0].(string); ok && u != "" {
			return []string{u}
		}
	}
	return nil
}

func requireURL(name string) func(Call) error {
	return func(c Call) error {
		if c.String(0) == "" {
			return fmt.Errorf("%s: url is required", name)
		}
		return nil
	}
}

// hostOf is the host a URL names, or the string itself when it has none —
// allowUrls takes bare domains too.
func hostOf(rawURL string) string {
	if parsed, err := url.Parse(rawURL); err == nil && parsed.Hostname() != "" {
		return parsed.Hostname()
	}
	return rawURL
}

// hostKey makes an approval cover a host, not a URL: the question a person
// answers is about where the agent may go, and asking again for every path
// teaches people to approve without reading. Exact host only — a grant for
// example.com is not one for sub.example.com.
func hostKey(c Call) string { return hostOf(c.String(0)) }

func askHost(c Call) string {
	return fmt.Sprintf("Allow the agent to access %s?", hostOf(c.String(0)))
}

// allowURLList reads allowUrls' argument: one URL or domain, or an array of
// them. Non-string and empty items are dropped.
func allowURLList(c Call) []string {
	switch v := c.arg(0).(type) {
	case string:
		if v == "" {
			return nil
		}
		return []string{v}
	case []any:
		var out []string
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return v
	}
	return []string{c.String(0)}
}

// HttpModulePack registers a built-in `http` module reachable via
// require('http'). Wraps the internal _http() primitive (registered by
// FetchPack) so the script has named verbs instead of an options bag.
//
// HttpModulePack depends on FetchPack being registered — _http needs
// to exist at require time. Register both as a pair.
func HttpModulePack() Pack {
	return Pack{
		Name:        "http",
		Description: "HTTP client for API requests",
		Prompt: `/** Synchronous HTTP client, e.g. const http = require('http'). All methods return the response directly (no Promise). body is a raw string: JSON.stringify(payload) on the way in, JSON.parse(res.body) on the way out; set Content-Type via opts.headers. Call allowUrls() first if the domain is not whitelisted. */
declare module 'http' {
  interface HttpResponse { status: number; body: string; headers: Record<string, string> }
  interface HttpOpts { headers?: Record<string, string> }
  function get(url: string, opts?: HttpOpts): HttpResponse;
  function post(url: string, body?: string, opts?: HttpOpts): HttpResponse;
  function put(url: string, body?: string, opts?: HttpOpts): HttpResponse;
  function patch(url: string, body?: string, opts?: HttpOpts): HttpResponse;
  function del(url: string, opts?: HttpOpts): HttpResponse;
}`,
		HelpEntries: map[string]string{
			"http": `require('http') — HTTP client module for API requests.
  var h = require('http');
  h.get(url, opts?) — GET request
  h.post(url, body?, opts?) — POST request
  h.put(url, body?, opts?) — PUT request
  h.patch(url, body?, opts?) — PATCH request
  h.del(url, opts?) — DELETE request
  opts.headers sends request headers, e.g. {headers:{Authorization:'Bearer '+token}}.
  All methods return {status, body, headers}.`,
		},
		Install: func(s *Sandbox) { s.AddSkillCode("http", httpModuleJS) },
	}
}

var httpModuleJS = strings.TrimSpace(`
// HTTP module — wraps the internal _http() function with explicit methods.
// Usage: var h = require('http'); h.get(url); h.post(url, body);
//        h.get(url, {headers: {Authorization: "Bearer " + token}});

function _headers(opts) {
  return (opts && opts.headers) ? opts.headers : undefined;
}

exports.get = function(url, opts) {
  return _http(url, {method: "GET", headers: _headers(opts)});
};

exports.post = function(url, body, opts) {
  return _http(url, {method: "POST", body: body || "", headers: _headers(opts)});
};

exports.put = function(url, body, opts) {
  return _http(url, {method: "PUT", body: body || "", headers: _headers(opts)});
};

exports.patch = function(url, body, opts) {
  return _http(url, {method: "PATCH", body: body || "", headers: _headers(opts)});
};

exports.del = function(url, opts) {
  return _http(url, {method: "DELETE", headers: _headers(opts)});
};
`)

// extractHeaders coerces a JS headers object (the exported form of
// {Authorization: "Bearer ...", "Content-Type": "application/json"})
// into a Go string map. Non-string values are stringified so an agent
// that passes a number doesn't silently drop the header. Returns nil
// for a missing or non-object value so callers can range over it safely.
func extractHeaders(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		switch s := val.(type) {
		case string:
			out[k] = s
		default:
			out[k] = fmt.Sprintf("%v", val)
		}
	}
	return out
}

// doFetchRequest issues the HTTP call and shapes the response into the
// {status, body, headers} object the JS side returns. Body is capped
// at 2 MiB so a runaway agent fetching a 100 MB binary doesn't OOM
// the host process.
//
// headers are caller-supplied request headers (e.g. Authorization for a
// bearer token, Content-Type for a JSON body). They're applied after the
// default User-Agent so a caller can override it if it really wants to.
func doFetchRequest(ctx context.Context, rawURL, method, body string, headers map[string]string, checkRedirect func(*http.Request, []*http.Request) error) (map[string]any, error) {
	if method == "" {
		method = "GET"
	}
	var reqBody io.Reader
	if body != "" {
		reqBody = strings.NewReader(body)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, rawURL, reqBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "agentloop/1.0")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	// The host's headers last, so a script cannot pre-empt them (egress.go).
	for k, v := range egressHeadersFor(ctx, rawURL) {
		req.Header.Set(k, v)
	}
	client := http.DefaultClient
	if checkRedirect != nil {
		client = &http.Client{CheckRedirect: checkRedirect}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	respHeaders := make(map[string]string)
	for k := range resp.Header {
		respHeaders[strings.ToLower(k)] = resp.Header.Get(k)
	}
	return map[string]any{
		"status":  resp.StatusCode,
		"body":    string(respBody),
		"headers": respHeaders,
	}, nil
}

// simulatedRedirects is the redirect rule of a simulated run, nil in a real
// one. The host's allowlist judged the first URL; a redirect is a second one
// nobody judged, and following it would let a shadow run's "real GET to an
// allowed host" land on any other. So a redirect must stay on the same host
// and, in a shadow run, pass Reach again: a Reach that allows only a path
// prefix or https would otherwise be walked around by a 302 on the same host.
func simulatedRedirects(c Call) func(*http.Request, []*http.Request) error {
	if c.Simulated() == nil {
		return nil
	}
	var reach func(string) bool
	if sh := c.sb.gate.Simulation.Shadow; sh != nil {
		reach = sh.Reach
	}
	return func(next *http.Request, via []*http.Request) error {
		if next.URL.Host != via[0].URL.Host {
			return fmt.Errorf("refusing to follow a redirect from %s to %s: a simulated run stays on the host it was pointed at", via[0].URL.Host, next.URL.Host)
		}
		if reach != nil && !reach(next.URL.String()) {
			return fmt.Errorf("refusing to follow a redirect to %s: this run may not reach it", next.URL.Redacted())
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
}

// methodOverride names a header that asks the server to treat the request as
// another method, or "". fetch declares Shadow because a GET changes nothing;
// with one of these a script could make a shadow run's real GET a DELETE on
// any server that honours the convention, so a simulation refuses them.
func methodOverride(headers map[string]string) string {
	for k := range headers {
		switch strings.ToLower(k) {
		case "x-http-method-override", "x-http-method", "x-method-override":
			return k
		}
	}
	return ""
}
