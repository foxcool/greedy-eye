//go:build integration

package postgres

import (
	"bytes"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/foxcool/greedy-eye/internal/middleware"
)

// TestRPC_ImpossibleTimeIsRefused sends every RPC a time no calendar has, in every
// field that holds one. The binary encoding carries it where JSON cannot; one such
// request to a report once took all of the server's memory.
func TestRPC_ImpossibleTimeIsRefused(t *testing.T) {
	w := newIsolationWorld(t)
	client := http.Client{Timeout: 10 * time.Second}
	asked := 0
	protoregistry.GlobalFiles.RangeFilesByPackage("eye.v1", func(file protoreflect.FileDescriptor) bool {
		for i := range file.Services().Len() {
			methods := file.Services().Get(i).Methods()
			for j := range methods.Len() {
				m := methods.Get(j)
				rpc := string(m.Parent().Name()) + "/" + string(m.Name())
				for _, path := range timeFields(m.Input(), nil) {
					for _, seconds := range []int64{-288230376151711744, 9223372036854775807} {
						msg := dynamicpb.NewMessage(m.Input())
						field := setSeconds(msg, path, seconds)
						body, err := proto.Marshal(msg)
						require.NoError(t, err)
						req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, w.url+"/eye.v1."+rpc, bytes.NewReader(body))
						require.NoError(t, err)
						req.Header.Set("Content-Type", "application/proto")
						req.Header.Set(middleware.HeaderUserID, w.admin.ID)
						req.Header.Set(middleware.HeaderUserRoles, "admin")
						resp, err := client.Do(req)
						require.NoError(t, err, "%s %s", rpc, field)
						answer, err := io.ReadAll(resp.Body)
						require.NoError(t, err)
						require.NoError(t, resp.Body.Close())
						assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "%s %s: %s", rpc, field, answer)
						assert.Contains(t, string(answer), field+": not a time", rpc)
						asked++
					}
				}
			}
		}
		return true
	})
	assert.Greater(t, asked, 100, "the walk over the contract found the fields")
}

// timeFields lists the ways to a time in a request, a few messages deep.
func timeFields(m protoreflect.MessageDescriptor, at []protoreflect.FieldDescriptor) (out [][]protoreflect.FieldDescriptor) {
	for i := range m.Fields().Len() {
		f := m.Fields().Get(i)
		if f.Message() == nil || f.IsMap() {
			continue
		}
		path := append(append([]protoreflect.FieldDescriptor{}, at...), f)
		switch {
		case f.Message().FullName() == "google.protobuf.Timestamp":
			out = append(out, path)
		case f.Message().ParentFile().Package() == "eye.v1" && len(at) < 4:
			out = append(out, timeFields(f.Message(), path)...)
		}
	}
	return out
}

// setSeconds sets the time at the end of path and returns how a refusal names it.
func setSeconds(m protoreflect.Message, path []protoreflect.FieldDescriptor, seconds int64) (name string) {
	for i, f := range path {
		if i > 0 {
			name += ": "
		}
		name += string(f.Name())
		if f.IsList() {
			m = m.Mutable(f).List().AppendMutable().Message()
		} else {
			m = m.Mutable(f).Message()
		}
	}
	m.Set(m.Descriptor().Fields().ByName("seconds"), protoreflect.ValueOfInt64(seconds))
	return name
}
