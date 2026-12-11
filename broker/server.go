package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Decision is what a [Policy] says of a request.
type Decision int

const (
	// Deny refuses the request. It is the zero value, so a policy that
	// forgets a case refuses it.
	Deny Decision = iota
	// Allow forwards the request.
	Allow
	// Ask forwards the request only once the person approves it.
	Ask
)

// Policy decides what the broker does with a request. It sees the request
// as the caller sent it, less any credential, with a path that has been
// checked to be in its plain form. The body has not been read.
type Policy func(r *http.Request) Decision

// InfoPath is the one path the broker answers itself. A GET of it returns
// an [Info] as JSON, so a client can tell what is behind a socket before
// it sends anything there.
const InfoPath = "/.broker"

// Info is what a broker says of itself.
type Info struct {
	// Name is the program that runs the broker.
	Name string `json:"name"`
	// Upstream is the address of the server it forwards to.
	Upstream string `json:"upstream"`
}

// Defaults of a [Server].
const (
	DefaultMaxAskBody = 1 << 20
	DefaultAskTimeout = 2 * time.Minute
	DefaultMaxWaiting = 4
	maxPromptText     = 600
)

// Server forwards HTTP requests to one upstream server with a credential
// that only it holds. The zero value refuses everything: set at least
// Upstream, Authorize and Policy.
type Server struct {
	// Name is the program that runs the broker, shown in the title of a
	// prompt and returned at [InfoPath].
	Name string
	// Upstream is the server requests are forwarded to. A request's own
	// host is ignored: nothing a caller sends chooses where it goes.
	Upstream *url.URL
	// Authorize attaches the credential to a request that is about to be
	// sent upstream. An error stops the request.
	Authorize func(out *http.Request) error
	// Policy decides each request. Nil denies everything.
	Policy Policy
	// Describe says in words, for the person, what a request that needs
	// approval would do. It is given the body, which has been read. It
	// must build the text from the request itself. An empty answer means
	// the request cannot be described, and it is denied without asking.
	Describe func(r *http.Request, body []byte) string
	// Approver asks the person. Nil refuses every request that needs
	// approval.
	Approver Approver
	// Transport sends requests upstream. Nil means
	// [http.DefaultTransport].
	Transport http.RoundTripper
	// MaxAskBody bounds the body of a request that needs approval, since
	// it is read into memory to be described. Zero means
	// [DefaultMaxAskBody].
	MaxAskBody int64
	// AskTimeout bounds how long the person is waited for. Zero means
	// [DefaultAskTimeout].
	AskTimeout time.Duration
	// MaxWaiting bounds how many requests may wait for the person at
	// once, the one being asked about included. Further ones are refused,
	// so a caller cannot queue an endless row of prompts. Zero means
	// [DefaultMaxWaiting].
	MaxWaiting int

	once    sync.Once
	proxy   *httputil.ReverseProxy
	asking  sync.Mutex
	waiting chan struct{}
}

// credentialHeaders are dropped from what a caller sends: the broker's
// credential is the only one that goes upstream.
var credentialHeaders = []string{"Authorization", "Proxy-Authorization", "Cookie"}

func (s *Server) init() {
	s.once.Do(func() {
		n := s.MaxWaiting
		if n <= 0 {
			n = DefaultMaxWaiting
		}
		s.waiting = make(chan struct{}, n)
		base := s.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		s.proxy = &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(s.Upstream)
				for _, h := range credentialHeaders {
					pr.Out.Header.Del(h)
				}
			},
			// The credential goes on last, on the request as it is sent.
			Transport: authorizing{base: base, authorize: s.Authorize},
			// An answer is passed on as it arrives, so a stream stays one.
			FlushInterval: -1,
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
				// Why is not said: an error may quote what was sent.
				refuse(w, http.StatusBadGateway, "the server could not be reached")
			},
		}
	})
}

// authorizing is a transport that attaches the credential. A redirect is
// never followed, since a transport sends one request: the credential goes
// to the upstream and nowhere else.
type authorizing struct {
	base      http.RoundTripper
	authorize func(*http.Request) error
}

func (t authorizing) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.authorize == nil {
		return nil, errors.New("broker: no credential")
	}
	if err := t.authorize(r); err != nil {
		return nil, err
	}
	return t.base.RoundTrip(r)
}

// ServeHTTP decides one request and, when it may go, forwards it.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.init()
	if !plainPath(r.URL) || r.Method == http.MethodConnect {
		refuse(w, http.StatusBadRequest, "the address is not in its plain form")
		return
	}
	if r.Header.Get("Upgrade") != "" {
		// A connection that changes protocol leaves the HTTP server's
		// hands, and Serve could no longer close it when told to stop.
		refuse(w, http.StatusBadRequest, "a connection cannot be upgraded here")
		return
	}
	if r.URL.Path == InfoPath {
		s.info(w, r)
		return
	}
	if s.Upstream == nil || s.Policy == nil {
		refuse(w, http.StatusForbidden, "this is not offered here")
		return
	}
	// A policy never sees a credential, so it cannot come to depend on one.
	for _, h := range credentialHeaders {
		r.Header.Del(h)
	}
	switch s.Policy(r) {
	case Allow:
	case Ask:
		if !s.ask(w, r) {
			return
		}
	default:
		refuse(w, http.StatusForbidden, "this is not offered here")
		return
	}
	s.proxy.ServeHTTP(w, r)
}

func (s *Server) info(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		refuse(w, http.StatusMethodNotAllowed, "only GET")
		return
	}
	info := Info{Name: s.Name}
	if s.Upstream != nil {
		info.Upstream = s.Upstream.String()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(info)
}

// ask reads the request's body, describes the request, and asks the
// person. It reports whether the request may go; when not, it has
// answered.
func (s *Server) ask(w http.ResponseWriter, r *http.Request) bool {
	if s.Approver == nil || s.Describe == nil {
		refuse(w, http.StatusForbidden, "this needs approval, and there is no way to ask here")
		return false
	}
	limit := s.MaxAskBody
	if limit <= 0 {
		limit = DefaultMaxAskBody
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		refuse(w, http.StatusBadRequest, "the request could not be read")
		return false
	}
	if int64(len(body)) > limit {
		refuse(w, http.StatusRequestEntityTooLarge, "the request is too large to be shown for approval")
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	text := clean(s.Describe(r, body))
	if text == "" {
		// Never a prompt that does not say what it is for.
		refuse(w, http.StatusForbidden, "this is not offered here")
		return false
	}

	select {
	case s.waiting <- struct{}{}:
		defer func() { <-s.waiting }()
	default:
		refuse(w, http.StatusTooManyRequests, "too many requests are waiting for approval")
		return false
	}
	timeout := s.AskTimeout
	if timeout <= 0 {
		timeout = DefaultAskTimeout
	}
	// One question at a time: the person answers the one they read.
	s.asking.Lock()
	defer s.asking.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	if ctx.Err() != nil {
		refuse(w, http.StatusForbidden, "nobody approved this in time")
		return false
	}
	title := "Approve?"
	if s.Name != "" {
		title = s.Name + ": approve?"
	}
	ok, err := s.Approver.Approve(ctx, Prompt{Title: title, Text: text})
	switch {
	case errors.Is(err, ErrUnavailable):
		refuse(w, http.StatusForbidden, "this needs approval, and there is no way to ask here")
	case err != nil, ctx.Err() != nil:
		refuse(w, http.StatusForbidden, "nobody approved this in time")
	case !ok:
		refuse(w, http.StatusForbidden, "this was refused by the person asked")
	default:
		return true
	}
	return false
}

// Serve answers requests on l until ctx ends or l is closed. When ctx
// ends it closes l and every connection, one in the middle of a request
// included, so nothing is forwarded after a broker was told to stop, and
// returns nil. It can, because a request to upgrade a connection to
// another protocol is refused: such a connection would be out of its reach.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-ctx.Done():
			_ = srv.Close()
		case <-stopped:
		}
	}()
	err := srv.Serve(l)
	if ctx.Err() != nil || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Refusal is the body of an answer the broker gives itself, as JSON. Such
// an answer carries the header [RefusedHeader], which tells it from one
// the upstream server gave.
type Refusal struct {
	Error string `json:"error"`
}

// RefusedHeader marks an answer as the broker's own.
const RefusedHeader = "Broker-Refused"

func refuse(w http.ResponseWriter, status int, why string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(RefusedHeader, "1")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(Refusal{Error: "broker: " + why})
}

// plainPath reports whether a request's path means what it reads as: it
// is absolute, has no "." or ".." or empty part, and escapes nothing that
// could become one. A policy matches on the path, so a path with two
// readings would let a request past it.
func plainPath(u *url.URL) bool {
	p := u.Path
	if !strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.Contains(p, "//") {
		return false
	}
	trimmed := strings.TrimSuffix(p, "/")
	if trimmed != "" && path.Clean(trimmed) != trimmed {
		return false
	}
	escaped := strings.ToLower(u.EscapedPath())
	for _, bad := range []string{"%2f", "%2e", "%5c", "%00"} {
		if strings.Contains(escaped, bad) {
			return false
		}
	}
	return true
}

// clean makes a description safe to show: one run of plain characters, of
// a bounded length, so a request cannot lay out a prompt of its own.
func clean(text string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.TrimSpace(text) {
		if unicode.IsSpace(r) || unicode.IsControl(r) || !unicode.IsPrint(r) {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	out := []rune(b.String())
	if len(out) > maxPromptText {
		out = append(out[:maxPromptText-1], '…')
	}
	return string(out)
}
