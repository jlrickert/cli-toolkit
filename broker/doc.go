// Package broker lets one process hold a credential and use it on behalf
// of other programs of the same user, without ever handing it over.
//
// It is the pattern of an SSH agent, for HTTP. A person starts a broker at
// a terminal and signs in. The broker keeps the credential in memory, and
// listens on a socket only that user can reach. A program that connects to
// the socket sends ordinary HTTP requests with no credential; the broker
// decides what to do with each one, attaches the credential, and forwards
// it to the one server it was started for.
//
// The use it was made for is a command line a person controls, next to an
// agent that should reach the same server only in a narrow way. The agent
// can connect to the socket, so the [Policy] is what keeps it narrow:
//
//   - [Allow] forwards the request. Use it for what an agent may do.
//   - [Ask] forwards it only after the person says yes, through an
//     [Approver]: a dialog on their screen, or a question in the broker's
//     own terminal. What they are shown comes from [Server.Describe],
//     which the embedding program writes to read the request itself.
//     Nothing the caller says about its request is shown.
//   - [Deny] refuses it. A request the policy does not recognize should be
//     denied.
//
// A [Server] is an [http.Handler]. [Listen] makes the socket, and
// [Transport] is the other side: an [http.RoundTripper] that sends every
// request to the socket, so an HTTP client works through a broker
// unchanged.
//
// # What it protects, and what it does not
//
// A program that can only reach the socket gets what the policy allows it
// and no more. It never sees the credential: the broker drops any
// credential a caller sends, adds its own on the way out, never follows a
// redirect, and returns the server's answer as it is.
//
// The socket is private to the user, not to one program. Every program the
// user runs can connect, the agent included, so the policy and the
// approval are the whole of the protection. In particular:
//
//   - A program that can control the person's screen can press the button
//     of a dialog. On Linux under X11, any program of the same user can.
//   - The superuser can read the memory of any process.
//   - [Harden] asks the system to keep other processes of the same user
//     out of the broker's memory. It is a best effort, it differs by
//     system, and on Windows it does nothing.
//   - A credential that is also saved in a file is as safe as that file.
//     A broker is of most use when there is no such file.
package broker
