package broker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// upstream is the server behind a broker. It records what reached it.
type upstream struct {
	*httptest.Server
	mu   sync.Mutex
	seen []seen
}

type seen struct {
	Method, Path, Authorization, Cookie, Body string
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	u := &upstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.seen = append(u.seen, seen{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("Cookie"), string(body)})
		u.mu.Unlock()
		switch r.URL.Path {
		case "/moved":
			http.Redirect(w, r, "http://elsewhere.example.com/", http.StatusFound)
		case "/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: first\n\n")
			w.(http.Flusher).Flush()
			// The rest comes only once the caller has read the first part.
			<-r.Context().Done()
		default:
			w.Header().Set("X-Upstream", "yes")
			_, _ = io.WriteString(w, "answer to "+r.URL.Path)
		}
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) all() []seen {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]seen(nil), u.seen...)
}

// asked is an approver that answers as a test says and records what it
// was asked.
type asked struct {
	mu      sync.Mutex
	prompts []Prompt
	answer  func(Prompt) (bool, error)
}

func (a *asked) Approve(_ context.Context, p Prompt) (bool, error) {
	a.mu.Lock()
	a.prompts = append(a.prompts, p)
	a.mu.Unlock()
	return a.answer(p)
}

const secret = "Bearer the-secret"

// socketDir is a private directory with a path short enough for a socket,
// which a test's own temporary directory may not be.
func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "brk")
	if runtime.GOOS == "windows" {
		dir, err = os.MkdirTemp("", "brk")
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// start runs a broker in front of u and returns a client that goes
// through it.
func start(t *testing.T, u *upstream, approver Approver, set ...func(*Server)) (*http.Client, *Server) {
	t.Helper()
	target, err := url.Parse(u.URL)
	require.NoError(t, err)
	s := &Server{
		Name:     "tool",
		Upstream: target,
		Authorize: func(out *http.Request) error {
			out.Header.Set("Authorization", secret)
			return nil
		},
		Policy: func(r *http.Request) Decision {
			switch {
			case strings.HasPrefix(r.URL.Path, "/open/"), r.URL.Path == "/moved", r.URL.Path == "/stream":
				return Allow
			case strings.HasPrefix(r.URL.Path, "/guarded/"):
				return Ask
			}
			return Deny
		},
		Describe: func(r *http.Request, body []byte) string {
			if r.URL.Path == "/guarded/unknown" {
				return ""
			}
			return fmt.Sprintf("%s %s with %s", r.Method, r.URL.Path, body)
		},
		Approver: approver,
	}
	for _, f := range set {
		f(s)
	}
	s.init()
	path := filepath.Join(socketDir(t), "b.sock")
	l, err := Listen(path)
	require.NoError(t, err)
	go func() { _ = s.Serve(t.Context(), l) }()
	return &http.Client{Transport: Transport(path)}, s
}

func do(t *testing.T, c *http.Client, method, address, body string, header ...string) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, address, strings.NewReader(body))
	require.NoError(t, err)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := c.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	got, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, string(got), res.Header
}

// Rule: a request the policy allows reaches the upstream with the broker's
// credential and none of the caller's, whatever host the caller named, and
// the answer comes back as the upstream gave it. The caller never sees the
// credential.
func TestAnAllowedRequestGoesUpstreamWithTheBrokersCredential(t *testing.T) {
	u := newUpstream(t)
	c, _ := start(t, u, nil)

	status, body, header := do(t, c, http.MethodPost, "http://anything.example.com/open/thing?q=1", "payload",
		"Authorization", "Bearer the-callers-own", "Cookie", "session=theirs")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "answer to /open/thing", body)
	require.Equal(t, "yes", header.Get("X-Upstream"))
	require.Empty(t, header.Get(RefusedHeader))
	require.NotContains(t, fmt.Sprint(header, body), "the-secret")
	require.Equal(t, []seen{{http.MethodPost, "/open/thing?q=1", secret, "", "payload"}}, u.all())

	// A redirect is handed back, never followed with the credential.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	status, _, header = do(t, c, http.MethodGet, "http://x/moved", "")
	require.Equal(t, http.StatusFound, status)
	require.Equal(t, "http://elsewhere.example.com/", header.Get("Location"))
}

// Rule: a request the policy does not allow never reaches the upstream,
// and neither does one whose path can be read two ways. The refusal is
// marked as the broker's own.
func TestADeniedRequestNeverLeaves(t *testing.T) {
	u := newUpstream(t)
	c, _ := start(t, u, nil)

	status, body, header := do(t, c, http.MethodGet, "http://x/closed", "")
	require.Equal(t, http.StatusForbidden, status)
	require.Equal(t, "1", header.Get(RefusedHeader))
	require.Contains(t, body, "broker: this is not offered here")

	for _, path := range []string{
		"/open/../closed", "/open/./x", "/open//x", "/open/%2e%2e/closed", "/open/%2E%2E%2Fclosed",
		"/open/a%2Fb", "/open/a%5Cb", "/open/a\\b", "//",
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://x/", nil)
		require.NoError(t, err)
		// As a caller that writes its own request line would send it.
		req.URL.Opaque = path
		res, err := c.Do(req)
		require.NoError(t, err, path)
		_ = res.Body.Close()
		require.Equal(t, http.StatusBadRequest, res.StatusCode, path)
	}
	require.Empty(t, u.all())

	// A connection is never upgraded to another protocol, on a path that
	// is offered too: Serve could not close it when told to stop.
	status, body, header = do(t, c, http.MethodGet, "http://x/open/socket", "", "Connection", "Upgrade", "Upgrade", "websocket")
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, "1", header.Get(RefusedHeader))
	require.Contains(t, body, "cannot be upgraded")
	require.Empty(t, u.all())

	// A broker with nothing set refuses everything.
	rec := httptest.NewRecorder()
	(&Server{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/open/x", nil))
	require.Equal(t, http.StatusForbidden, rec.Code)
}

// Rule: a request that needs approval goes only on the person's yes. They
// are shown what the embedding program says of the request, as one line
// of plain text. A refusal, an approver that cannot ask, a request that
// cannot be described and one too large to show all stop it.
func TestAGuardedRequestWaitsForThePerson(t *testing.T) {
	u := newUpstream(t)
	a := &asked{answer: func(Prompt) (bool, error) { return true, nil }}
	c, _ := start(t, u, a, func(s *Server) { s.MaxAskBody = 64 })

	status, body, _ := do(t, c, http.MethodPost, "http://x/guarded/raise", "line one\nline two\x1b[2J")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "answer to /guarded/raise", body)
	require.Equal(t, []Prompt{{Title: "tool: approve?", Text: "POST /guarded/raise with line one line two [2J"}}, a.prompts)
	require.Equal(t, []seen{{http.MethodPost, "/guarded/raise", secret, "", "line one\nline two\x1b[2J"}}, u.all(), "the body goes on as it was sent")

	refusals := map[string]func(Prompt) (bool, error){
		"refused by the person":  func(Prompt) (bool, error) { return false, nil },
		"no way to ask here":     func(Prompt) (bool, error) { return false, ErrUnavailable },
		"nobody approved this":   func(Prompt) (bool, error) { return false, errors.New("the dialog broke") },
		"nobody approved this i": func(Prompt) (bool, error) { return true, context.DeadlineExceeded },
	}
	for want, answer := range refusals {
		a.answer = answer
		status, body, header := do(t, c, http.MethodPost, "http://x/guarded/raise", "x")
		require.Equal(t, http.StatusForbidden, status, want)
		require.Contains(t, body, want)
		require.Equal(t, "1", header.Get(RefusedHeader))
	}

	// Nothing to show: nothing is asked.
	a.answer = func(Prompt) (bool, error) { return true, nil }
	before := len(a.prompts)
	status, _, _ = do(t, c, http.MethodPost, "http://x/guarded/unknown", "x")
	require.Equal(t, http.StatusForbidden, status)
	status, _, _ = do(t, c, http.MethodPost, "http://x/guarded/raise", strings.Repeat("x", 65))
	require.Equal(t, http.StatusRequestEntityTooLarge, status)
	require.Len(t, a.prompts, before)
	require.Len(t, u.all(), 1, "only the approved request reached the upstream")

	// A long description is cut, so a prompt stays readable.
	require.LessOrEqual(t, len([]rune(clean(strings.Repeat("word ", 500)))), maxPromptText)
}

// Rule: the person is asked one thing at a time, and a caller cannot line
// up more prompts than the broker allows.
func TestPromptsComeOneAtATimeAndAreBounded(t *testing.T) {
	u := newUpstream(t)
	release := make(chan struct{})
	var showing, most int
	var mu sync.Mutex
	a := &asked{answer: func(Prompt) (bool, error) {
		mu.Lock()
		showing++
		most = max(most, showing)
		mu.Unlock()
		<-release
		mu.Lock()
		showing--
		mu.Unlock()
		return true, nil
	}}
	c, s := start(t, u, a, func(s *Server) { s.MaxWaiting = 2 })

	statuses := make(chan int, 2)
	for range 2 {
		go func() {
			status, _, _ := do(t, c, http.MethodPost, "http://x/guarded/raise", "x")
			statuses <- status
		}()
	}
	require.Eventually(t, func() bool { return len(s.waiting) == 2 }, 5*time.Second, 5*time.Millisecond)
	status, body, _ := do(t, c, http.MethodPost, "http://x/guarded/raise", "x")
	require.Equal(t, http.StatusTooManyRequests, status)
	require.Contains(t, body, "too many")
	close(release)
	require.Equal(t, http.StatusOK, <-statuses)
	require.Equal(t, http.StatusOK, <-statuses)
	require.Equal(t, 1, most)
}

// Rule: an answer is passed on as it arrives, so a stream through the
// broker is still a stream.
func TestAStreamIsNotHeldBack(t *testing.T) {
	u := newUpstream(t)
	c, _ := start(t, u, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://x/stream", nil)
	require.NoError(t, err)
	res, err := c.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	first := make([]byte, len("data: first\n\n"))
	_, err = io.ReadFull(res.Body, first)
	require.NoError(t, err, "the first part arrives while the upstream is still answering")
	require.Equal(t, "data: first\n\n", string(first))
}

// Rule: the socket is the user's alone, in a directory that is. A socket
// left by a broker that is gone is replaced, one that answers is not, and
// a file that is not a socket is left alone.
func TestTheSocketIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permissions on Windows are an access control list")
	}
	dir := socketDir(t)
	path := filepath.Join(dir, "made", "b.sock")
	l, err := Listen(path)
	require.NoError(t, err)
	info, err := os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	info, err = os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	require.True(t, Running(path))

	_, err = Listen(path)
	require.ErrorIs(t, err, ErrInUse)

	// A broker that died without closing leaves its socket behind.
	l.(interface{ SetUnlinkOnClose(bool) }).SetUnlinkOnClose(false)
	require.NoError(t, l.Close())
	require.FileExists(t, path)
	require.False(t, Running(path))
	l, err = Listen(path)
	require.NoError(t, err)
	require.NoError(t, l.Close())
	require.NoFileExists(t, path, "closing removes the socket")

	// Somebody's file is not a stale socket.
	require.NoError(t, os.WriteFile(path, []byte("notes"), 0o600))
	_, err = Listen(path)
	require.ErrorContains(t, err, "is not a socket")
	require.FileExists(t, path)

	// A directory others can enter is refused, and left as it is.
	shared := filepath.Join(dir, "shared")
	require.NoError(t, os.Mkdir(shared, 0o755))
	require.NoError(t, os.Chmod(shared, 0o755))
	_, err = Listen(filepath.Join(shared, "b.sock"))
	require.ErrorContains(t, err, "open to other users")
	info, err = os.Stat(shared)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm())

	_, err = Listen(filepath.Join(dir, strings.Repeat("long", 30), "b.sock"))
	require.ErrorContains(t, err, "a socket's path can have")
}

// Rule: a client can tell what is behind a socket before it sends
// anything there.
func TestABrokerSaysWhatItIs(t *testing.T) {
	u := newUpstream(t)
	target, err := url.Parse(u.URL)
	require.NoError(t, err)
	path := filepath.Join(socketDir(t), "b.sock")
	l, err := Listen(path)
	require.NoError(t, err)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	s := &Server{Name: "tool", Upstream: target, Policy: func(*http.Request) Decision { return Allow },
		Authorize: func(*http.Request) error { return nil }}
	go func() { done <- s.Serve(ctx, l) }()

	info, err := Probe(t.Context(), path)
	require.NoError(t, err)
	require.Equal(t, Info{Name: "tool", Upstream: u.URL}, info)
	require.Empty(t, u.all(), "asking the broker asks nothing of the upstream")

	// Told to stop, it forwards nothing more, not even on a connection a
	// client already had open.
	c := &http.Client{Transport: Transport(path)}
	status, _, _ := do(t, c, http.MethodGet, "http://x/open/x", "")
	require.Equal(t, http.StatusOK, status)
	stop()
	require.NoError(t, <-done)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://x/open/x", nil)
	require.NoError(t, err)
	_, err = c.Do(req) //nolint:bodyclose // there is no answer
	require.Error(t, err)
	require.Len(t, u.all(), 1)
	require.NoFileExists(t, path)
	_, err = Probe(t.Context(), path)
	require.Error(t, err)
}

// Rule: in a terminal only a clear yes approves, and only one typed after
// the question was shown.
func TestTheTerminalTakesOnlyAnAnswerToItsQuestion(t *testing.T) {
	in, typing := io.Pipe()
	out := &shown{}
	a := Terminal(in, out)
	ask := func(typed string) (bool, error) {
		t.Helper()
		before := out.count("Approve? [y/N]")
		done := make(chan struct{})
		var (
			ok  bool
			err error
		)
		go func() {
			defer close(done)
			ok, err = a.Approve(t.Context(), Prompt{Title: "tool: approve?", Text: "Raise a tool"})
		}()
		require.Eventually(t, func() bool { return out.count("Approve? [y/N]") > before }, 5*time.Second, time.Millisecond)
		// Past the question, and past the clearing that follows it.
		time.Sleep(50 * time.Millisecond)
		_, werr := io.WriteString(typing, typed)
		require.NoError(t, werr)
		<-done
		return ok, err
	}

	ok, err := ask("y\n")
	require.NoError(t, err)
	require.True(t, ok)
	require.Contains(t, out.String(), "Raise a tool")
	for _, typed := range []string{"\n", "n\n", "yes please\n", "Y E S\n"} {
		ok, err = ask(typed)
		require.NoError(t, err)
		require.False(t, ok, typed)
	}
	ok, err = ask(" YES \n")
	require.NoError(t, err)
	require.True(t, ok)

	// Keys pressed before the question approve nothing.
	_, err = io.WriteString(typing, "y\ny\n")
	require.NoError(t, err)
	time.Sleep(50 * time.Millisecond)
	ok, err = ask("n\n")
	require.NoError(t, err)
	require.False(t, ok)

	// Nobody answers: refused when the wait ends.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	ok, err = a.Approve(ctx, Prompt{Title: "t", Text: "x"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, ok)

	// A terminal that is gone cannot be asked.
	require.NoError(t, typing.Close())
	require.Eventually(t, func() bool {
		_, err := a.Approve(t.Context(), Prompt{Title: "t", Text: "x"})
		return errors.Is(err, ErrUnavailable)
	}, 5*time.Second, 5*time.Millisecond)
	_, err = Terminal(nil, nil).Approve(t.Context(), Prompt{})
	require.ErrorIs(t, err, ErrUnavailable)
}

// shown is what a terminal approver wrote, read while it writes.
type shown struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *shown) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *shown) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *shown) count(text string) int { return strings.Count(s.String(), text) }

// Rule: the first approver that can ask is the one that asks, and its
// answer stands, a refusal included.
func TestTheFirstApproverThatCanAskDoes(t *testing.T) {
	no := ApproverFunc(func(context.Context, Prompt) (bool, error) { return false, ErrUnavailable })
	yes := ApproverFunc(func(context.Context, Prompt) (bool, error) { return true, nil })
	refuses := ApproverFunc(func(context.Context, Prompt) (bool, error) { return false, nil })

	ok, err := First(no, nil, yes, refuses).Approve(t.Context(), Prompt{})
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = First(refuses, yes).Approve(t.Context(), Prompt{})
	require.NoError(t, err)
	require.False(t, ok, "a refusal is an answer, and nobody else is asked")
	_, err = First(no, no).Approve(t.Context(), Prompt{})
	require.ErrorIs(t, err, ErrUnavailable)
	_, err = First().Approve(t.Context(), Prompt{})
	require.ErrorIs(t, err, ErrUnavailable)
}

// Rule: a dialog is shown by the system's own program, with the prompt's
// words passed as words and never as script. Only the approving button is
// a yes. Without the program or a screen, the dialog is unavailable.
func TestTheDialogOfEachSystem(t *testing.T) {
	prompt := Prompt{Title: `tool: approve?`, Text: `Raise "x"; do shell script "rm -rf ~" $(id) -e`}
	have := func(names ...string) func(string) (string, error) {
		return func(name string) (string, error) {
			for _, n := range names {
				if n == name {
					return "/bin/" + name, nil
				}
			}
			return "", errors.New("not found")
		}
	}
	env := func(pairs ...string) func(string) string {
		return func(name string) string {
			for i := 0; i+1 < len(pairs); i += 2 {
				if pairs[i] == name {
					return pairs[i+1]
				}
			}
			return ""
		}
	}
	type result struct {
		stdout string
		exit   int
	}
	type want struct {
		ok          bool
		unavailable bool
	}
	cases := []struct {
		name    string
		d       dialog
		program string
		results map[result]want
	}{
		{"macOS", dialog{goos: "darwin", getenv: env(), look: have("osascript")}, "/bin/osascript", map[result]want{
			{"button returned:Approve\n", 0}:                               {ok: true},
			{"button returned:Refuse\n", 0}:                                {},
			{"execution error: User canceled. (-128)\n", 1}:                {},
			{"button returned:Approve\n", 1}:                               {},
			{"execution error: No user interaction allowed. (-1713)\n", 1}: {unavailable: true},
		}},
		{"Windows", dialog{goos: "windows", getenv: env(), look: have("powershell.exe")}, "/bin/powershell.exe", map[result]want{
			{"", 0}: {ok: true}, {"", 1}: {}, {"Yes", 1}: {},
		}},
		{"Linux with zenity", dialog{goos: "linux", getenv: env("DISPLAY", ":0"), look: have("zenity", "kdialog")}, "/bin/zenity", map[result]want{
			{"", 0}: {ok: true}, {"", 1}: {}, {"", 5}: {},
			// The display it was given is gone: nobody was asked.
			{"\n(zenity:4822): Gtk-WARNING **: cannot open display: :99\n", 1}: {unavailable: true},
		}},
		{"Linux with kdialog", dialog{goos: "linux", getenv: env("WAYLAND_DISPLAY", "wayland-0"), look: have("kdialog")}, "/bin/kdialog", map[result]want{
			{"", 0}: {ok: true}, {"", 1}: {}, {"", 2}: {},
			{"qt.qpa.xcb: could not connect to display :99\n", 134}: {unavailable: true},
			{"", -1}: {unavailable: true},
		}},
	}
	for _, tc := range cases {
		for res, want := range tc.results {
			var ran command
			tc.d.run = func(_ context.Context, c command) (string, int, error) {
				ran = c
				return res.stdout, res.exit, nil
			}
			ok, err := tc.d.Approve(t.Context(), prompt)
			if want.unavailable {
				require.ErrorIs(t, err, ErrUnavailable, tc.name)
			} else {
				require.NoError(t, err, tc.name)
			}
			require.Equal(t, want.ok, ok, "%s: %q exit %d", tc.name, res.stdout, res.exit)
			require.Equal(t, tc.program, ran.path)

			// The words are whole arguments or environment values of
			// their own, and no script holds them.
			carried := 0
			for _, arg := range append(append([]string{}, ran.args...), ran.env...) {
				switch {
				case arg == prompt.Text, arg == "--text="+prompt.Text, arg == envText+"="+prompt.Text:
					carried++
				default:
					require.NotContains(t, arg, "rm -rf", tc.name)
				}
			}
			require.Equal(t, 1, carried, tc.name)
		}
	}

	for name, d := range map[string]dialog{
		"macOS without osascript": {goos: "darwin", getenv: env(), look: have()},
		"Windows without a shell": {goos: "windows", getenv: env(), look: have()},
		"Linux without a display": {goos: "linux", getenv: env(), look: have("zenity")},
		"Linux without a program": {goos: "linux", getenv: env("DISPLAY", ":0"), look: have()},
	} {
		d.run = func(context.Context, command) (string, int, error) {
			t.Fatalf("%s: nothing is run", name)
			return "", 0, nil
		}
		_, err := d.Approve(t.Context(), prompt)
		require.ErrorIs(t, err, ErrUnavailable, name)
	}

	// A program that cannot be started is no way to ask.
	_, _, err := run(t.Context(), command{path: filepath.Join(t.TempDir(), "absent")})
	require.ErrorIs(t, err, ErrUnavailable)
}

// Rule: without a credential nothing goes upstream.
func TestNothingGoesWithoutACredential(t *testing.T) {
	u := newUpstream(t)
	target, err := url.Parse(u.URL)
	require.NoError(t, err)
	for _, authorize := range []func(*http.Request) error{nil, func(*http.Request) error { return errors.New("signed out") }} {
		s := &Server{Upstream: target, Authorize: authorize, Policy: func(*http.Request) Decision { return Allow }}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/open/x", nil))
		require.Equal(t, http.StatusBadGateway, rec.Code)
		require.NotContains(t, rec.Body.String(), "signed out")
	}
	require.Empty(t, u.all())
}
