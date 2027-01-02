// Package rpc carries requests from the web process to the root agent over a
// Unix socket.
//
// Each connection carries one request. Client and server exchange lines of JSON:
//
//	-> {"op":"site.apply","req":{...}}
//	<- {"progress":"Reloading nginx"}     any number of times
//	<- {"result":...}                     or {"error":{"code":"...","message":"..."}}
//
// The client keeps the connection open until it has the answer; closing it,
// even in one direction, means that nobody waits for the operation any more. A
// client that closes only its own direction still gets the answer, from which it
// learns whether the operation had started, see CallWithin.
//
// Anything after the request line makes the request invalid as long as the
// operation has not started. Bytes that arrive later cannot undo that: like the
// client leaving, they do not affect a running Handle operation, whose result
// is sent as usual, and they cancel a running HandleRead operation.
//
// The server assumes that the client may be hostile. It answers one user only,
// runs nothing but registered operations, and bounds what a client can make it
// store or wait for.
package rpc

import (
	"encoding/json"
	"time"
)

const (
	// The largest request has all cron jobs of a site: 50 commands of 4 KiB,
	// each byte of which JSON may write as six.
	maxRequest = 2 << 20 // bytes in a request line, without the newline
	maxConns   = 64      // connections served at once; more wait to be accepted

	// A few bytes of JSON can decode into a large struct, so maxRequest alone
	// does not bound the memory a request takes.
	maxValues   = 10_000 // JSON values in a request, including nested ones
	maxDecoding = 4      // requests decoded at once

	readTimeout  = 10 * time.Second // to receive the whole request
	writeTimeout = 10 * time.Second // to send the result, and all progress messages together

	shutdownGrace = 30 * time.Second // for running Handle operations when Serve is stopped
)

// Progress reports a step of an operation to the client, which gets it as one
// line. It never fails and may be called from several goroutines. Messages for a
// client that has left or does not keep up are dropped.
type Progress func(msg string)

// Values of Error.Code.
const (
	CodeInvalid   = "invalid"    // the request is wrong, nothing was changed
	CodeConflict  = "conflict"   // the request does not fit the present state
	CodeFailed    = "failed"     // the operation went wrong
	CodeUnknownOp = "unknown_op" // no such operation

	// CodeNotStarted means that the operation was not started, and never will be:
	// the client took the request back in time, or the agent is stopping.
	CodeNotStarted = "not_started"

	// CodeGoesOn means that the agent stops, but what it has started goes on without it.
	// The same request, sent again later, returns the outcome.
	CodeGoesOn = "goes_on"

	// CodeInForce means that something went wrong, but what the request asks for is in force, see InForce.
	CodeInForce = "in_force"

	// CodeNoServer means that the server for this kind of databases is not installed. Otherwise the request is fine, and nothing
	// was changed.
	CodeNoServer = "no_server"
)

// Error is an error reported by the agent. Its message is meant for the user.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`

	cause error
}

// Error leaves the cause out, so that it cannot end up in front of a user.
func (e *Error) Error() string { return e.Code + ": " + e.Message }

func (e *Error) Unwrap() error { return e.cause }

// Invalid rejects a request.
func Invalid(message string) *Error { return &Error{Code: CodeInvalid, Message: message} }

// Conflict refuses a request that does not fit the present state.
func Conflict(message string) *Error { return &Error{Code: CodeConflict, Message: message} }

// Failed reports that an operation went wrong. The client sees the message and
// a reference to the agent's log, where the cause is. The cause may be nil and
// must not contain secrets.
func Failed(message string, cause error) *Error {
	return &Error{Code: CodeFailed, Message: message, cause: cause}
}

// InForce says of an error that what the request asks for is in force all the same, so nobody may take it back. For the log it is
// still the same error, and the client gets its message with CodeInForce.
func InForce(err error) error { return &inForce{err} }

type inForce struct{ error }

func (e *inForce) Unwrap() error { return e.error }

type request struct {
	Op  string          `json:"op"`
	Req json.RawMessage `json:"req"`
}

// response is one line from the server. Exactly one field is set.
type response struct {
	Progress *string         `json:"progress,omitempty"`
	Result   json.RawMessage `json:"result,omitempty"`
	Error    *Error          `json:"error,omitempty"`
}
