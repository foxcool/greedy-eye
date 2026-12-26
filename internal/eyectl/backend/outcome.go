package backend

import (
	"context"
	"errors"
	"net/http/httptrace"
	"strings"
	"sync/atomic"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// UnknownOutcomeError is a write that was sent and whose answer never came: the
// time ran out, the connection broke, a proxy gave up. The backend does not stop
// when its caller hangs up, so the write may be done, and an error that reads as
// "failed" invites a second one.
type UnknownOutcomeError struct{ cause error }

func (e *UnknownOutcomeError) Error() string {
	return "OUTCOME UNKNOWN: no answer came back, and the backend may have written this or still be writing it. " +
		"Check the current state before repeating the call. (" + e.cause.Error() + ")"
}

func (e *UnknownOutcomeError) Unwrap() error { return e.cause }

// outcomeInterceptor tells a write that failed from one nobody knows about.
func outcomeInterceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if !isWrite(req) {
				return next(ctx, req)
			}
			// Without a connection nothing was sent, so nothing was written.
			var connected atomic.Bool
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
				GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
			})
			resp, err := next(ctx, req)
			if err != nil && connected.Load() && !refused(err) {
				return nil, &UnknownOutcomeError{err}
			}
			return resp, err
		}
	}
}

// refused reports whether err says that the write did not happen.
func refused(err error) bool {
	var redirect *redirectError
	if errors.As(err, &redirect) {
		return true
	}
	switch connect.CodeOf(err) {
	case connect.CodeDeadlineExceeded, connect.CodeCanceled:
		return false // whoever says it, the work was cut short somewhere
	case connect.CodeUnauthenticated, connect.CodePermissionDenied, connect.CodeUnimplemented:
		return true // a proxy says these before it passes the request on
	}
	return connect.IsWireError(err) // the backend's own answer
}

// isWrite reports whether a request can change anything. An RPC with a name this
// does not know counts as a write.
func isWrite(req connect.AnyRequest) bool {
	procedure := req.Spec().Procedure
	method := procedure[strings.LastIndex(procedure, "/")+1:]
	for _, read := range []string{"Get", "List", "Calculate", "Simulate"} {
		if strings.HasPrefix(method, read) {
			return false
		}
	}
	msg, ok := req.Any().(proto.Message)
	if !ok {
		return true
	}
	m := msg.ProtoReflect()
	dry := m.Descriptor().Fields().ByName("dry_run")
	planned := dry != nil && dry.Kind() == protoreflect.BoolKind && m.Get(dry).Bool()
	return !planned
}
