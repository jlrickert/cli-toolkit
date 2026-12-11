package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// ErrInUse means a broker is already answering on the socket.
var ErrInUse = errors.New("broker: a broker is already running on this socket")

// maxSocketPath is the longest path a Unix socket can have on every
// system this package runs on.
const maxSocketPath = 103

// Listen makes the socket at path and listens on it. The socket's
// directory is made when it is missing, for the user alone. A directory
// that is already there must be the user's own and closed to everyone
// else, since that is what keeps other users from the socket: Listen
// refuses a shared one, and never changes its permissions.
//
// A socket left behind by a broker that is gone is replaced. One that
// still answers is [ErrInUse]. Anything else at the path is left alone and
// is an error. Closing the listener removes the socket.
func Listen(path string) (net.Listener, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if len(path) > maxSocketPath {
		return nil, fmt.Errorf("broker: the socket's path is %d bytes, and a socket's path can have %d: %s", len(path), maxSocketPath, path)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := private(dir); err != nil {
		return nil, err
	}
	switch info, err := os.Lstat(path); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	case Running(path):
		return nil, ErrInUse
	case !socket(info):
		// Not a socket this package made: it is somebody's file.
		return nil, fmt.Errorf("broker: %s is there and is not a socket", path)
	default:
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	// The directory already keeps others out; this says so on the socket.
	if err := os.Chmod(path, 0o600); err != nil && runtime.GOOS != "windows" {
		_ = l.Close()
		return nil, err
	}
	return l, nil
}

// socket reports whether info is of a socket's file. Windows does not
// always say so, and there an empty file that is nothing else is taken
// for one.
func socket(info os.FileInfo) bool {
	if info.Mode()&os.ModeSocket != 0 {
		return true
	}
	return runtime.GOOS == "windows" && info.Mode().IsRegular() && info.Size() == 0
}

// dial connects to a broker's socket.
func dial(ctx context.Context, path string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", path)
}

// Running reports whether something answers on the socket at path.
func Running(path string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c, err := dial(ctx, path)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// Transport returns a transport that sends every request to the broker on
// the socket at path, whatever host the request names. An HTTP client
// given it works as it does against the server itself, with no credential
// of its own.
func Transport(path string) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx, path)
		},
		// The broker is one hop away on this machine: nothing to tune,
		// and no proxy of the environment's is ever in between.
		Proxy:               nil,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
	}
}

// Probe asks the broker on the socket at path what it is. An error means
// there is no broker there to use.
func Probe(ctx context.Context, path string) (Info, error) {
	var info Info
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://broker"+InfoPath, nil)
	if err != nil {
		return info, err
	}
	t := Transport(path)
	defer t.CloseIdleConnections()
	res, err := t.RoundTrip(req)
	if err != nil {
		return info, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return info, fmt.Errorf("broker: what answers on %s is not a broker", path)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&info); err != nil {
		return info, fmt.Errorf("broker: what answers on %s is not a broker", path)
	}
	return info, nil
}
