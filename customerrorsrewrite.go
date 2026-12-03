package customerrorsrewrite

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"time"
)

// maxBufferedBody caps how much of a request body is kept so the request can be replayed to
// TargetService. Larger bodies skip the fallback and are passed through untouched.
const maxBufferedBody = 1 << 20

// fallbackTimeout bounds the request to TargetService (it bypasses Traefik's own service timeouts).
const fallbackTimeout = 60 * time.Second

// hopHeaders are connection-scoped and must not be copied between requests/responses (RFC 9110 §7.6.1).
var hopHeaders = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Proxy-Connection": true, "Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
}

type Config struct {
	TargetService string `json:"targetService" yaml:"targetService" toml:"targetService"`
	MatchPattern  string `json:"matchPattern" yaml:"matchPattern" toml:"matchPattern"`
	ReplaceRule   string `json:"replaceRule" yaml:"replaceRule" toml:"replaceRule"`
	ResponseCode  int    `json:"responseCode" yaml:"responseCode" toml:"responseCode"`
}

type CustomErrorsRewrite struct {
	name   string
	config *Config
	next   http.Handler
	regex  *regexp.Regexp // nil when MatchPattern is empty
	client *http.Client
}

func CreateConfig() *Config {
	return &Config{
		TargetService: "",
		MatchPattern:  "",
		ReplaceRule:   "",
		ResponseCode:  0,
	}
}

// ServeHTTP passes the request through and, only when the response status equals ResponseCode
// and the path matches MatchPattern, replaces that response with the one from TargetService.
// Non-matching responses are streamed as-is (no buffering). Nothing is logged on the hot path:
// Traefik records plugin stderr as ERROR lines.
func (c *CustomErrorsRewrite) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	// Without a MatchPattern no fallback can happen (same as before), and the pattern is checked
	// up front so non-candidate requests skip all interception.
	// MatchPattern and ReplaceRule both apply to the path as this middleware sees it: an inner
	// middleware (e.g. replacePathRegex) may rewrite req.URL.Path in place.
	path := req.URL.Path
	if c.regex == nil || !c.regex.MatchString(path) {
		c.next.ServeHTTP(rw, req)
		return
	}

	body, ok := bufferBody(req)
	if !ok {
		c.next.ServeHTTP(rw, req)
		return
	}

	outer := rw.Header().Clone() // set by outer middlewares before us; the fallback response keeps them
	ic := &interceptor{rw: rw, code: c.config.ResponseCode}
	c.next.ServeHTTP(ic, req)
	if !ic.matched {
		return
	}
	// Drop the intercepted response's headers (nothing has been sent yet), keep the outer ones.
	h := rw.Header()
	for k := range h {
		delete(h, k)
	}
	for k, vs := range outer {
		h[k] = vs
	}
	c.fallback(rw, req, path, body)
}

// bufferBody reads a request body (if any, up to maxBufferedBody) so it can be replayed.
// It returns ok=false, with req.Body restored, when the body is too large or unreadable.
func bufferBody(req *http.Request) ([]byte, bool) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, true
	}
	b, err := io.ReadAll(io.LimitReader(req.Body, maxBufferedBody+1))
	if err != nil || len(b) > maxBufferedBody {
		req.Body = io.NopCloser(io.MultiReader(bytes.NewReader(b), req.Body))
		return nil, false
	}
	req.Body = io.NopCloser(bytes.NewReader(b))
	return b, true
}

func (c *CustomErrorsRewrite) fallback(rw http.ResponseWriter, req *http.Request, path string, body []byte) {
	// The original query string is intentionally not forwarded (unchanged behaviour).
	targetURL := c.config.TargetService + c.regex.ReplaceAllString(path, c.config.ReplaceRule)

	var reqBody io.Reader
	if body != nil {
		reqBody = bytes.NewReader(body)
	}
	out, err := http.NewRequestWithContext(req.Context(), req.Method, targetURL, reqBody)
	if err != nil {
		log.Printf("[customerrorsrewrite] %s: building fallback request: %v", c.name, err)
		internalError(rw)
		return
	}
	copyHeaders(out.Header, req.Header)

	resp, err := c.client.Do(out)
	if err != nil {
		if req.Context().Err() == nil { // client went away: not worth a log line
			log.Printf("[customerrorsrewrite] %s: fallback request failed: %v", c.name, err)
		}
		internalError(rw)
		return
	}
	defer resp.Body.Close()

	copyHeaders(rw.Header(), resp.Header)
	rw.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(rw, resp.Body); err != nil {
		// The status is already out: drop the connection so the client sees a truncated response
		// instead of a cleanly terminated chunked one. Not panic(http.ErrAbortHandler): Yaegi wraps
		// the panic value, so Traefik logs a crash and v3.0 appends an error body to the response.
		// shortcut: HTTP/2 and inner layers of stacked instances can't hijack, so there it stays a
		// clean end; Content-Length responses are still caught by net/http (short body).
		if hj, ok := rw.(http.Hijacker); ok {
			if conn, _, herr := hj.Hijack(); herr == nil {
				_ = conn.Close()
			}
		}
	}
}

func internalError(rw http.ResponseWriter) {
	rw.WriteHeader(http.StatusInternalServerError)
	_, _ = rw.Write([]byte("Internal Server Error"))
}

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		if hopHeaders[http.CanonicalHeaderKey(k)] {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// interceptor forwards a response unchanged unless its status equals code; a matching response
// is swallowed (status, and body discarded) so the fallback response can be written instead.
type interceptor struct {
	rw          http.ResponseWriter
	code        int
	matched     bool
	wroteHeader bool
}

func (i *interceptor) Header() http.Header { return i.rw.Header() }

func (i *interceptor) WriteHeader(code int) {
	if i.wroteHeader {
		return
	}
	i.wroteHeader = true
	if code == i.code {
		i.matched = true
		return
	}
	i.rw.WriteHeader(code)
}

func (i *interceptor) Write(b []byte) (int, error) {
	if !i.wroteHeader {
		i.WriteHeader(http.StatusOK)
	}
	if i.matched {
		return len(b), nil
	}
	return i.rw.Write(b)
}

func (i *interceptor) Flush() {
	if i.matched {
		return
	}
	if f, ok := i.rw.(http.Flusher); ok {
		f.Flush()
	}
}

func New(_ context.Context, next http.Handler, config *Config, name string) (http.Handler, error) {
	if len(config.TargetService) == 0 {
		return nil, fmt.Errorf("TargetService is required")
	}
	if len(config.MatchPattern) > 0 && len(config.ReplaceRule) == 0 {
		return nil, fmt.Errorf("ReplaceRule is required")
	}
	var re *regexp.Regexp
	if len(config.MatchPattern) > 0 {
		var err error
		re, err = regexp.Compile(config.MatchPattern)
		if err != nil {
			return nil, fmt.Errorf("invalid MatchPattern regex: %v", err)
		}
	}
	if config.ResponseCode == 0 {
		return nil, fmt.Errorf("ResponseCode must be non-zero")
	}

	return &CustomErrorsRewrite{
		name:   name,
		config: config,
		next:   next,
		regex:  re,
		client: &http.Client{Timeout: fallbackTimeout},
	}, nil
}
