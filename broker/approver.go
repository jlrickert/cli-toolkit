package broker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

// Prompt is what the person is asked.
type Prompt struct {
	// Title names who asks. Text says what would be done.
	Title, Text string
}

// Approver asks the person whether a request may go. It returns true only
// for a clear yes. [ErrUnavailable] means it has no way to ask here, which
// lets [First] try the next one; any other error is a refusal.
type Approver interface {
	Approve(ctx context.Context, p Prompt) (bool, error)
}

// ApproverFunc makes a function an [Approver].
type ApproverFunc func(ctx context.Context, p Prompt) (bool, error)

// Approve calls f.
func (f ApproverFunc) Approve(ctx context.Context, p Prompt) (bool, error) { return f(ctx, p) }

// ErrUnavailable means an approver has no way to ask the person here.
var ErrUnavailable = errors.New("broker: no way to ask the person here")

// First returns an approver that asks with the first of the given ones
// that is available. When none is, it is unavailable itself.
func First(approvers ...Approver) Approver {
	return ApproverFunc(func(ctx context.Context, p Prompt) (bool, error) {
		for _, a := range approvers {
			if a == nil {
				continue
			}
			ok, err := a.Approve(ctx, p)
			if errors.Is(err, ErrUnavailable) {
				continue
			}
			return ok, err
		}
		return false, ErrUnavailable
	})
}

// Terminal returns an approver that asks in a terminal: it writes the
// question to out and reads a line from in. Only "y" or "yes" approves.
// What was typed before the question was shown is thrown away, so a key
// pressed early approves nothing.
//
// It reads in for as long as the program runs, so give it a terminal that
// nothing else reads. A nil in or out makes it unavailable.
func Terminal(in io.Reader, out io.Writer) Approver {
	t := &terminal{in: in, out: out}
	return t
}

type terminal struct {
	in   io.Reader
	out  io.Writer
	once sync.Once

	mu     sync.Mutex
	typed  []string
	closed bool
	wake   chan struct{}
}

// read takes lines from the terminal as they are typed, for as long as it
// is open. It never waits for anyone to want one, so a line is always
// taken when it was typed and not when it was asked for.
func (t *terminal) read() {
	scan := bufio.NewScanner(t.in)
	for scan.Scan() {
		t.mu.Lock()
		t.typed = append(t.typed, scan.Text())
		t.mu.Unlock()
		t.notify()
	}
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	t.notify()
}

func (t *terminal) notify() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

func (t *terminal) Approve(ctx context.Context, p Prompt) (bool, error) {
	if t.in == nil || t.out == nil {
		return false, ErrUnavailable
	}
	t.once.Do(func() {
		t.wake = make(chan struct{}, 1)
		go t.read()
	})
	if _, err := fmt.Fprintf(t.out, "\n%s\n  %s\nApprove? [y/N] ", p.Title, p.Text); err != nil {
		return false, ErrUnavailable
	}
	// Lines typed before the question was shown are not answers to it.
	t.mu.Lock()
	t.typed = nil
	t.mu.Unlock()
	for {
		t.mu.Lock()
		var (
			line   string
			have   = len(t.typed) > 0
			closed = t.closed
		)
		if have {
			line, t.typed = t.typed[0], nil
		}
		t.mu.Unlock()
		switch {
		case have:
			answer := strings.ToLower(strings.TrimSpace(line))
			return answer == "y" || answer == "yes", nil
		case closed:
			return false, ErrUnavailable
		}
		select {
		case <-t.wake:
		case <-ctx.Done():
			_, _ = fmt.Fprintln(t.out, "\n(not answered in time: refused)")
			return false, ctx.Err()
		}
	}
}

// Dialog returns an approver that asks with a dialog of the operating
// system, on the person's screen:
//
//   - macOS: osascript, which every Mac has.
//   - Linux and other Unix systems: zenity, or else kdialog, when a
//     display is there (DISPLAY or WAYLAND_DISPLAY is set). A display that
//     is named and cannot be opened is no display.
//   - Windows: a message box shown through PowerShell.
//
// It is unavailable when the program it needs is missing or there is no
// screen to show a dialog on, as over SSH.
func Dialog() Approver {
	return dialog{goos: runtime.GOOS, getenv: os.Getenv, look: exec.LookPath, run: run}
}

// dialog is the OS dialog with its surroundings named, so a test can stand
// in for them.
type dialog struct {
	goos   string
	getenv func(string) string
	look   func(string) (string, error)
	run    func(ctx context.Context, c command) (stdout string, exit int, err error)
}

// command is a program to run for a dialog. The prompt's words are passed
// as single arguments or in the environment, never inside a script, so
// they are shown and not run.
type command struct {
	path string
	args []string
	env  []string
	// answer reads the program's result.
	answer func(stdout string, exit int) (bool, error)
}

func (d dialog) Approve(ctx context.Context, p Prompt) (bool, error) {
	c, err := d.command(p)
	if err != nil {
		return false, err
	}
	stdout, exit, err := d.run(ctx, c)
	if err != nil {
		return false, err
	}
	return c.answer(stdout, exit)
}

// Names of the buttons, and of the variables the prompt is passed in.
//
// The variables are not settings. Nothing reads them from the broker's own
// environment, so setting them changes nothing. They are set only in the
// environment of the PowerShell process started for the dialog on Windows,
// whose fixed script reads the prompt's words from them. That keeps the
// words out of the script, so they are shown and never run. The other
// systems are given the words as arguments.
const (
	approveLabel = "Approve"
	refuseLabel  = "Refuse"
	envTitle     = "BROKER_PROMPT_TITLE"
	envText      = "BROKER_PROMPT_TEXT"
)

// appleScript shows the dialog. The words are its arguments, so they are
// text to it and never part of the script.
var appleScript = []string{
	"-e", "on run argv",
	"-e", `display dialog (item 1 of argv) with title (item 2 of argv) buttons {"` + refuseLabel + `", "` + approveLabel + `"} default button "` + refuseLabel + `" cancel button "` + refuseLabel + `" with icon caution`,
	"-e", "end run",
	"--",
}

const powerShell = `Add-Type -AssemblyName PresentationFramework; $r = [System.Windows.MessageBox]::Show($env:` + envText + ` + [Environment]::NewLine + [Environment]::NewLine + 'Approve?', $env:` + envTitle + `, 'YesNo', 'Warning', 'No'); if ($r -eq 'Yes') { exit 0 } else { exit 1 }`

func (d dialog) command(p Prompt) (command, error) {
	env := []string{envTitle + "=" + p.Title, envText + "=" + p.Text}
	byExit := func(_ string, exit int) (bool, error) { return exit == 0, nil }
	switch d.goos {
	case "darwin":
		path, err := d.look("osascript")
		if err != nil {
			return command{}, ErrUnavailable
		}
		return command{path: path, args: append(append([]string{}, appleScript...), p.Text, p.Title), answer: func(stdout string, exit int) (bool, error) {
			// Without a screen to ask on, osascript fails and says so.
			if exit != 0 && strings.Contains(stdout, "-1713") {
				return false, ErrUnavailable
			}
			return exit == 0 && strings.Contains(stdout, "button returned:"+approveLabel), nil
		}}, nil
	case "windows":
		path, err := d.look("powershell.exe")
		if err != nil {
			return command{}, ErrUnavailable
		}
		return command{path: path, args: []string{"-NoProfile", "-NonInteractive", "-Command", powerShell}, env: env, answer: byExit}, nil
	}
	if d.getenv("DISPLAY") == "" && d.getenv("WAYLAND_DISPLAY") == "" {
		return command{}, ErrUnavailable
	}
	byExit = onDisplay
	if path, err := d.look("zenity"); err == nil {
		return command{path: path, args: []string{
			"--question", "--no-markup", "--default-cancel",
			"--title=" + p.Title, "--text=" + p.Text,
			"--ok-label=" + approveLabel, "--cancel-label=" + refuseLabel,
		}, answer: byExit}, nil
	}
	if path, err := d.look("kdialog"); err == nil {
		return command{path: path, args: []string{
			"--title", p.Title, "--yes-label", approveLabel, "--no-label", refuseLabel,
			"--warningyesno", p.Text,
		}, answer: byExit}, nil
	}
	return command{}, ErrUnavailable
}

// noDisplay is what zenity and kdialog say when the display they were
// given cannot be opened, as in a terminal that outlived its session.
var noDisplay = []string{"cannot open display", "could not connect to display", "failed to open display", "no qt platform plugin could be initialized"}

// onDisplay reads the result of a dialog program on a Unix display. A program
// that could not open the display, or that was killed, asked nobody: that
// is no way to ask, and not the person's refusal.
func onDisplay(stdout string, exit int) (bool, error) {
	if exit == 0 {
		return true, nil
	}
	said := strings.ToLower(stdout)
	for _, words := range noDisplay {
		if strings.Contains(said, words) {
			return false, ErrUnavailable
		}
	}
	if exit < 0 || exit > 128 {
		return false, ErrUnavailable
	}
	return false, nil
}

// run runs a dialog's program and returns what it printed, on either
// stream, and how it ended. A program that could not be started is
// unavailable.
func run(ctx context.Context, c command) (string, int, error) {
	cmd := exec.CommandContext(ctx, c.path, c.args...)
	cmd.Env = append(os.Environ(), c.env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	var ended *exec.ExitError
	switch {
	case err == nil:
		return out.String(), 0, nil
	case ctx.Err() != nil:
		return "", -1, ctx.Err()
	case errors.As(err, &ended):
		return out.String(), ended.ExitCode(), nil
	}
	return "", -1, ErrUnavailable
}
