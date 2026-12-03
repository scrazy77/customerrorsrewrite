package customerrorsrewrite

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"strings"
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
	// Without a MatchPattern no fallback can happen (same as before).
	if c.regex == nil {
		c.next.ServeHTTP(rw, req)
		return
	}

	body, ok := bufferBody(req)
	if !ok {
		c.next.ServeHTTP(rw, req)
		return
	}

	outer := rw.Header().Clone() // set by outer middlewares before us; the fallback response keeps them
	ic := &interceptor{rw: rw, code: c.config.ResponseCode, req: req, re: c.regex}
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
	c.fallback(rw, req, body)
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

func (c *CustomErrorsRewrite) fallback(rw http.ResponseWriter, req *http.Request, body []byte) {
	// The original query string is intentionally not forwarded (unchanged behaviour).
	targetURL := c.config.TargetService + c.regex.ReplaceAllString(req.URL.Path, c.config.ReplaceRule)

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
	if _, err := io.Copy(rw, resp.Body); err != nil && !swallowed(rw) {
		// The status is already out: make the client see a truncated response, not one that ends
		// cleanly. A write deadline in the past resets an HTTP/2 stream and fails the rest of an
		// HTTP/1 response; where that isn't supported (Traefik v3.0's writers, and its Yaegi hides the
		// interceptor's Unwrap), hijack and close the connection. Not panic(http.ErrAbortHandler):
		// Yaegi wraps the panic value, so Traefik logs a crash and v3.0 appends an error body.
		// shortcut: HTTP/2 on Traefik v3.0 still ends cleanly; Content-Length responses are caught by
		// net/http anyway (short body).
		if http.NewResponseController(rw).SetWriteDeadline(time.Unix(1, 0)) != nil {
			if hj, ok := rw.(http.Hijacker); ok {
				if conn, _, herr := hj.Hijack(); herr == nil {
					_ = conn.Close()
				}
			}
		}
	}
}

func internalError(rw http.ResponseWriter) {
	rw.WriteHeader(http.StatusInternalServerError)
	_, _ = rw.Write([]byte("Internal Server Error"))
}

// copyHeaders replaces each src header in dst (multiple values kept), so a fallback header wins
// over a same-name one an outer middleware set. Hop-by-hop headers are skipped, including the ones
// named in Connection (RFC 9110 §7.6.1). Only runs when a fallback happens.
func copyHeaders(dst, src http.Header) {
	var named map[string]bool
	for _, v := range src.Values("Connection") {
		for _, f := range strings.Split(v, ",") {
			if named == nil {
				named = map[string]bool{}
			}
			named[http.CanonicalHeaderKey(strings.TrimSpace(f))] = true
		}
	}
	for k, vs := range src {
		if ck := http.CanonicalHeaderKey(k); !hopHeaders[ck] && !named[ck] {
			dst[k] = vs
		}
	}
}

// interceptor forwards a response unchanged unless its status equals code and req's path matches
// re; such a response is swallowed (status, and body discarded) so the fallback can be written
// instead. The path is read at that point, as in v0.0.8: an inner middleware such as
// replacePathRegex may have rewritten it in place.
type interceptor struct {
	rw          http.ResponseWriter
	code        int
	req         *http.Request
	re          *regexp.Regexp
	matched     bool
	wroteHeader bool
}

func (i *interceptor) Header() http.Header { return i.rw.Header() }

// Unwrap and Hijack let an inner layer reach the real writer, to abort a truncated fallback.
func (i *interceptor) Unwrap() http.ResponseWriter { return i.rw }

func (i *interceptor) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := i.rw.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

// swallowed reports whether an outer layer of this plugin is replacing the response written to rw:
// then a broken body in it must not abort the client connection. It follows Unwrap through
// Traefik's wrappers (v3.7 wraps the writer a plugin passes on, and lets deadlines and hijacking
// get past it), via reflect because Yaegi can't assert compiled values to an Unwrap interface.
func swallowed(rw http.ResponseWriter) bool {
	for rw != nil {
		if ic, ok := rw.(*interceptor); ok {
			if ic.matched {
				return true
			}
			rw = ic.rw
			continue
		}
		m := reflect.ValueOf(rw).MethodByName("Unwrap")
		if !m.IsValid() || m.Type().NumIn() != 0 || m.Type().NumOut() != 1 {
			return false
		}
		rw, _ = m.Call(nil)[0].Interface().(http.ResponseWriter)
	}
	return false
}

func (i *interceptor) WriteHeader(code int) {
	if i.wroteHeader {
		return
	}
	i.wroteHeader = true
	if code == i.code && i.re.MatchString(i.req.URL.Path) {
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
