package middleware

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TimestampInterceptor refuses a request with a time outside the years 1 to 9999
// anywhere in it. JSON cannot carry one, the binary encoding can, and a period that
// begins billions of years ago costs whoever walks it all of the memory.
func TimestampInterceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if msg, ok := req.Any().(proto.Message); ok {
				if err := checkTimestamps(msg.ProtoReflect()); err != nil {
					return nil, connect.NewError(connect.CodeInvalidArgument, err)
				}
			}
			return next(ctx, req)
		}
	}
}

func checkTimestamps(m protoreflect.Message) (err error) {
	if ts, ok := m.Interface().(*timestamppb.Timestamp); ok {
		if !ts.IsValid() {
			return fmt.Errorf("not a time between the years 1 and 9999: seconds %d, nanos %d", ts.GetSeconds(), ts.GetNanos())
		}
		return nil
	}
	m.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case f.IsMap():
			if f.MapValue().Message() != nil {
				v.Map().Range(func(_ protoreflect.MapKey, v protoreflect.Value) bool {
					err = checkTimestamps(v.Message())
					return err == nil
				})
			}
		case f.Message() == nil:
		case f.IsList():
			for i := 0; i < v.List().Len() && err == nil; i++ {
				err = checkTimestamps(v.List().Get(i).Message())
			}
		default:
			err = checkTimestamps(v.Message())
		}
		if err != nil {
			err = fmt.Errorf("%s: %w", f.Name(), err)
		}
		return err == nil
	})
	return err
}
