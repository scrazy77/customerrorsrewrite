package customerrorsrewrite

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newMW(t *testing.T, next http.Handler, target string) http.Handler {
	t.Helper()
	h, err := New(context.Background(), next, &Config{
		TargetService: target,
		MatchPattern:  `^/img/(.*)`,
		ReplaceRule:   `/fallback/$1`,
		ResponseCode:  404,
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// A non-matching response must pass through unchanged, including multi-valued headers
// (the old code collapsed them with Header().Set) and without the fallback being contacted.
func TestNonMatchingResponsePassesThroughUnchanged(t *testing.T) {
	var targetHits int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&targetHits, 1)
	}))
	defer target.Close()

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Set-Cookie", "a=1")
		w.Header().Add("Set-Cookie", "b=2")
		w.Header().Set("Content-Length", "5")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("hello"))
	})
	rec := httptest.NewRecorder()
	newMW(t, next, target.URL).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/img/x.png", nil))

	if rec.Code != 200 || rec.Body.String() != "hello" {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Values("Set-Cookie"); len(got) != 2 {
		t.Errorf("multi-valued header collapsed: %v", got)
	}
	if rec.Header().Get("Content-Length") != "5" {
		t.Errorf("content-length not preserved: %q", rec.Header().Get("Content-Length"))
	}
	if atomic.LoadInt64(&targetHits) != 0 {
		t.Error("fallback must not be contacted")
	}
}

// A matching response is replaced: its headers and body must not leak into the fallback response,
// and hop-by-hop headers must not be forwarded either way.
func TestMatchingResponseIsReplaced(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/fallback/x.png" {
			t.Errorf("fallback path = %q", r.URL.Path)
		}
		if r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("X-Hop") != "" {
			t.Error("hop-by-hop request header forwarded")
		}
		if r.Header.Get("X-Keep") != "1" {
			t.Error("end-to-end request header not forwarded")
		}
		w.Header().Add("Vary", "Accept")
		w.Header().Add("Vary", "Origin")
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Connection", "X-Hop-Resp")
		w.Header().Set("X-Hop-Resp", "1")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("from-fallback"))
	}))
	defer target.Close()

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Original", "leak")
		w.WriteHeader(404)
		_, _ = w.Write([]byte("original 404 body"))
	})
	req := httptest.NewRequest(http.MethodGet, "/img/x.png", nil)
	req.Header.Set("Proxy-Authorization", "secret")
	req.Header.Set("X-Keep", "1")
	req.Header.Set("Connection", "X-Hop")
	req.Header.Set("X-Hop", "1")
	rec := httptest.NewRecorder()
	rec.Header().Set("X-Outer", "kept") // as an outer middleware would, before calling us
	rec.Header().Set("Content-Type", "text/plain")
	newMW(t, next, target.URL).ServeHTTP(rec, req)

	if rec.Code != 200 || rec.Body.String() != "from-fallback" {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Original") != "" {
		t.Error("intercepted response header leaked")
	}
	if rec.Header().Get("X-Hop-Resp") != "" {
		t.Error("response header named in Connection forwarded")
	}
	if rec.Header().Get("X-Outer") != "kept" {
		t.Error("header set by an outer middleware was dropped")
	}
	if got := rec.Header().Values("Vary"); len(got) != 2 {
		t.Errorf("fallback multi-valued header collapsed: %v", got)
	}
	if got := rec.Header().Values("Content-Type"); len(got) != 1 || got[0] != "image/png" {
		t.Errorf("fallback header must replace the outer one: Content-Type=%v", got)
	}
}

// As in v0.0.8, MatchPattern is checked against req.URL.Path once the status matches: an inner
// middleware (e.g. replacePathRegex) may have rewritten it in place.
func TestPathRewrittenByInnerMiddleware(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("fallback:" + r.URL.Path))
	}))
	defer target.Close()

	for _, tc := range []struct {
		name, in, rewritten string
		code                int
		body                string
	}{
		{"rewritten into the pattern", "/other/x.png", "/img/x.png", 200, "fallback:/fallback/x.png"},
		{"rewritten out of the pattern", "/img/x.png", "/other/x.png", 404, "original"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.URL.Path = tc.rewritten
				w.WriteHeader(404)
				_, _ = w.Write([]byte("original"))
			})
			rec := httptest.NewRecorder()
			newMW(t, next, target.URL).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.in, nil))
			if rec.Code != tc.code || rec.Body.String() != tc.body {
				t.Fatalf("got %d %q, want %d %q", rec.Code, rec.Body.String(), tc.code, tc.body)
			}
		})
	}
}

// If the fallback body breaks off after the status was sent, the client must see a truncated
// response, not a chunked one that ends cleanly (a cache would store it as complete).
func TestFallbackCopyErrorAbortsConnection(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n")
		_ = buf.Flush()
		_ = conn.Close() // no terminating chunk
	}))
	defer target.Close()

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	inner := newMW(t, next, target.URL)
	outer, err := New(context.Background(), inner, &Config{
		TargetService: target.URL, MatchPattern: `^/img/`, ReplaceRule: `/unused`, ResponseCode: 500,
	}, "outer")
	if err != nil {
		t.Fatal(err)
	}
	hijackOnlyWriter := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { inner.ServeHTTP(hijackOnly{w}, r) })
	hijackOnlyTwoLayers := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { outer.ServeHTTP(hijackOnly{w}, r) })

	for _, tc := range []struct {
		name string
		h2   bool
		h    http.Handler
	}{
		{"http1", false, inner},
		{"http1, writer without write deadlines (hijack)", false, hijackOnlyWriter},
		{"http1, two layers", false, outer},
		{"http1, two layers, writer without write deadlines (hijack)", false, hijackOnlyTwoLayers},
		{"http2", true, inner},
		{"http2, two layers", true, outer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(tc.h)
			srv.EnableHTTP2 = tc.h2
			srv.StartTLS()
			defer srv.Close()

			ok, err := srv.Client().Get(srv.URL + "/other") // setup check: a normal response gets through
			if err != nil {
				t.Fatal(err)
			}
			ok.Body.Close()
			if tc.h2 != (ok.ProtoMajor == 2) {
				t.Fatalf("got %s", ok.Proto)
			}

			resp, err := srv.Client().Get(srv.URL + "/img/x.png")
			if err != nil {
				return // aborted before the status went out: also not a complete response
			}
			defer resp.Body.Close()
			if b, err := io.ReadAll(resp.Body); err == nil {
				t.Fatalf("truncated fallback looked complete: %d %q", resp.StatusCode, b)
			}
		})
	}
}

// Two layers: the inner layer's fallback answers 404 with a body that breaks off. The outer layer
// swallows that 404 and serves its own fallback, so the client must get that, not a dead connection.
func TestSwallowedBrokenResponseDoesNotAbort(t *testing.T) {
	broken404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 404 Not Found\r\nTransfer-Encoding: chunked\r\n\r\n7\r\npartial\r\n")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer broken404.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("outer fallback"))
	}))
	defer good.Close()

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
	inner, err := New(context.Background(), next, &Config{
		TargetService: broken404.URL, MatchPattern: `(.+)(png)`, ReplaceRule: `$1$2@$2`, ResponseCode: 500,
	}, "inner")
	if err != nil {
		t.Fatal(err)
	}
	outerCfg := &Config{TargetService: good.URL, MatchPattern: `^/img/(.*)`, ReplaceRule: `/f/$1`, ResponseCode: 404}
	outer, err := New(context.Background(), inner, outerCfg, "outer")
	if err != nil {
		t.Fatal(err)
	}
	// Like Traefik v3.7, which wraps the writer the outer plugin passes on (exitLike).
	type entryKey struct{}
	outer37, err := New(context.Background(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(exitLike{w, r.Context().Value(entryKey{}).(http.ResponseWriter)}, r)
	}), outerCfg, "outer")
	if err != nil {
		t.Fatal(err)
	}
	via37 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outer37.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), entryKey{}, w)))
	})

	for _, tc := range []struct {
		name string
		h2   bool
		h    http.Handler
	}{
		{"http1", false, outer},
		{"http1, Traefik v3.7 plugin writer wrapping", false, via37},
		{"http2, Traefik v3.7 plugin writer wrapping", true, via37},
		{"http1, writer without write deadlines (hijack)", false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { outer.ServeHTTP(hijackOnly{w}, r) })},
		{"http2", true, outer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(tc.h)
			srv.EnableHTTP2 = tc.h2
			srv.StartTLS()
			defer srv.Close()
			resp, err := srv.Client().Get(srv.URL + "/img/x.png")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != 200 || string(b) != "outer fallback" {
				t.Fatalf("got %d %q, err %v", resp.StatusCode, b, err)
			}
		})
	}
}

// exitLike mimics the writer Traefik v3.7 gives to the next handler of a plugin: write deadlines
// go through the plugin's writer, or past it (entry) when that doesn't support them.
type exitLike struct {
	http.ResponseWriter
	entry http.ResponseWriter
}

func (w exitLike) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w exitLike) SetWriteDeadline(d time.Time) error {
	if err := http.NewResponseController(w.ResponseWriter).SetWriteDeadline(d); !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return http.NewResponseController(w.entry).SetWriteDeadline(d)
}

// hijackOnly hides SetWriteDeadline and Unwrap, like the response writers of Traefik v3.0.
type hijackOnly struct{ http.ResponseWriter }

func (h hijackOnly) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.ResponseWriter.(http.Hijacker).Hijack()
}

// Nested chain: a 404 fallback layer wrapping a 500 fallback layer.
// When the inner @ext retry also 404s, the outer layer must fetch from its own target, and no header
// from the earlier responses may leak (both layers clear the same header map).
func TestNestedFallbackChain(t *testing.T) {
	ec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Stage", "ec")
		_, _ = w.Write([]byte("ec:" + r.URL.Path))
	}))
	defer ec.Close()
	retry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/themes/34/a.jpg@jpg" {
			t.Errorf("retry path = %q", r.URL.Path)
		}
		w.Header().Set("X-Stage", "retry")
		w.WriteHeader(404)
	}))
	defer retry.Close()
	imgproxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Stage", "imgproxy")
		w.WriteHeader(500)
		_, _ = w.Write([]byte("imgproxy 500"))
	})

	inner, err := New(context.Background(), imgproxy, &Config{
		TargetService: retry.URL, MatchPattern: `(.+)(jpg|jpeg|png|gif)`, ReplaceRule: `$1$2@$2`, ResponseCode: 500,
	}, "retry-on-500")
	if err != nil {
		t.Fatal(err)
	}
	outer, err := New(context.Background(), inner, &Config{
		TargetService: ec.URL, MatchPattern: `/themes/([0-9]+)(.*)`, ReplaceRule: `/theme/$1$2`, ResponseCode: 404,
	}, "fallback-on-404")
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	outer.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/themes/34/a.jpg", nil))

	if rec.Code != 200 || rec.Body.String() != "ec:/theme/34/a.jpg" {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Values("X-Stage"); len(got) != 1 || got[0] != "ec" {
		t.Errorf("headers from earlier responses leaked: X-Stage=%v", got)
	}
}

// A path that doesn't match MatchPattern must not be intercepted even on the configured code.
func TestNonMatchingPathIsNotIntercepted(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		_, _ = w.Write([]byte("nope"))
	})
	rec := httptest.NewRecorder()
	newMW(t, next, "http://127.0.0.1:1").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/other/x.png", nil))
	if rec.Code != 404 || rec.Body.String() != "nope" {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
}

// Bodies above maxBufferedBody are not held in memory: the request passes through intact and
// the fallback is skipped.
func TestOversizedBodySkipsFallback(t *testing.T) {
	var targetHits int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&targetHits, 1)
	}))
	defer target.Close()

	payload := bytes.Repeat([]byte("x"), maxBufferedBody+10)
	var seen int
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = len(b)
		w.WriteHeader(404)
	})
	rec := httptest.NewRecorder()
	newMW(t, next, target.URL).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/img/x.png", bytes.NewReader(payload)))

	if seen != len(payload) {
		t.Errorf("next saw %d bytes, want %d", seen, len(payload))
	}
	if rec.Code != 404 || atomic.LoadInt64(&targetHits) != 0 {
		t.Errorf("want original 404 and no fallback, got %d hits=%d", rec.Code, targetHits)
	}
}

// The fallback request follows the client's context: if the client goes away, it is cancelled
// instead of running to completion.
func TestFallbackHonoursClientCancellation(t *testing.T) {
	release := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer target.Close()
	defer close(release)

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/img/x.png", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		newMW(t, next, target.URL).ServeHTTP(rec, req)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("fallback request not cancelled with the client")
	}
}

// Nothing is written to the log on the normal path (Traefik turns plugin stderr into ERROR lines).
func TestNoLoggingOnHotPath(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer target.Close()
	codes := []int{200, 404}
	for _, code := range codes {
		code := code
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) })
		newMW(t, next, target.URL).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/img/x.png", nil))
		newMW(t, next, target.URL).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/other", nil))
	}
	if strings.TrimSpace(buf.String()) != "" {
		t.Errorf("unexpected log output:\n%s", buf.String())
	}
}
