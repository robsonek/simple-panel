package agent

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/rpc"
)

// Check the actual request types, including those of newly registered operations.
// A map or a custom JSON decoder could accept fields the agent does not know.
func TestEveryOperationRejectsUnknownFields(t *testing.T) {
	var log strings.Builder
	server := rpc.NewServer(990, slog.New(slog.NewTextHandler(&log, nil)))
	s := newServer(t)
	s.Register(server)
	for _, op := range server.Operations() {
		t.Run(op, func(t *testing.T) {
			log.Reset()
			const value = "private-request-value"
			line := fmt.Appendf(nil, `{"op":%q,"req":{"unexpected_field":%q}}`, op, value)
			result, err := server.Answer(t.Context(), line)
			wantError(t, err, rpc.CodeInvalid, `unknown field "unexpected_field"`)
			if len(result) != 0 || err != nil && strings.Contains(err.Error(), value) {
				t.Error("the agent returned data from the rejected request")
			}
			if strings.Contains(log.String(), value) {
				t.Error("the agent logged the value of the unknown field")
			}
			if calls := s.Calls(); len(calls) != 0 {
				t.Errorf("the agent ran %s for an invalid request", calls[0].Path)
				s.reset()
			}
		})
	}
}
