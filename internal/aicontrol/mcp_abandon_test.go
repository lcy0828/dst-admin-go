package aicontrol

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dont/internal/apicontract"
)

// mcpCall sends one tools/call through the real stateless HTTP handler.
func mcpCall(ctx context.Context, s *Service, key, name string, arguments any) string {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "x", "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments}})
	r := httptest.NewRequest("POST", "http://localhost/mcp?view=bot", strings.NewReader(string(body))).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", "2025-06-18")
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	s.MCP(w, r)
	return w.Body.String()
}

func TestMCPAbandonedReadStopsWhileWritesAndBotQueriesFinish(t *testing.T) {
	entered := make(chan string, 3)
	var cancelled, finished atomic.Int32
	s, store := botFixture(t, apiBackendFunc(func(ctx context.Context, _ Principal, op *apicontract.Operation, _ apicontract.Input) (json.RawMessage, error) {
		job := json.RawMessage(`{"httpStatus":202,"data":{"id":"job-1","status":"queued","roomId":"room-a"}}`)
		if op.ID == "getJob" { // the later receipt read, not one of the abandoned calls
			return job, nil
		}
		// The plain read only ends early if its abandonment reaches it; the
		// write and the bot query must reach their natural end.
		natural := 300 * time.Millisecond
		if op.ID == "listRoomMods" {
			natural = 10 * time.Second
		}
		entered <- op.ID
		select {
		case <-ctx.Done():
			cancelled.Add(1)
			return nil, ctx.Err()
		case <-time.After(natural):
			finished.Add(1)
		}
		if op.ID == "runRoomAction" {
			return job, nil
		}
		return json.RawMessage(`{"httpStatus":200,"data":{"items":[],"roomId":"room-a"}}`), nil
	}))
	_, key, err := store.CreateToken(TokenInput{Name: "plugin", Days: 1})
	if err != nil {
		t.Fatal(err)
	}
	revision := func(id string) string {
		for _, c := range BotCapabilities() {
			if c.ID == id {
				return c.SchemaRevision
			}
		}
		t.Fatal("unknown capability", id)
		return ""
	}
	abandon := func(name string, arguments any) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() { mcpCall(ctx, s, key, name, arguments); close(done) }()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("tool did not start", name)
		}
		cancel() // the client stops waiting
		<-done
	}
	room := map[string]any{"roomId": "room-a"}
	// A plain read stops, which gives its execution slot back.
	if abandon("api_listRoomMods", map[string]any{"path": room}); cancelled.Load() != 1 || finished.Load() != 0 {
		t.Fatal("abandoned read kept running", cancelled.Load(), finished.Load())
	}
	// A write runs to its recorded result, and the original request reads it back.
	write := map[string]any{"path": map[string]any{"roomId": "room-a", "capabilityId": "room.restart"},
		"body":      map[string]any{"contractVersion": 1, "schemaRevision": revision("room.restart"), "parameters": map[string]any{}},
		"requestId": "abandoned-write-0001"}
	abandon("api_runBotCapability", write)
	// A bot query keeps running too: its caller reads the original request later.
	abandon("api_queryBotCapability", map[string]any{"path": map[string]any{"roomId": "room-a", "capabilityId": "room.status"},
		"query": map[string]any{"contractVersion": 1, "schemaRevision": revision("room.status"), "requestId": "abandoned-query-0001", "parameters": "{}"}})
	if cancelled.Load() != 1 || finished.Load() != 2 {
		t.Fatal("write or bot query was interrupted", cancelled.Load(), finished.Load())
	}
	receipt := mcpCall(context.Background(), s, key, "api_getBotCapabilityResult", map[string]any{"path": map[string]any{"roomId": "room-a", "requestId": "abandoned-write-0001"}})
	if !strings.Contains(receipt, "job-1") || !strings.Contains(receipt, "pending") {
		t.Fatal("abandoned write lost its original result", receipt)
	}
}

func TestMCPArgumentSchemaRefusalCarriesThePanelValidationCode(t *testing.T) {
	var executed atomic.Int32
	s, store := botFixture(t, apiBackendFunc(func(context.Context, Principal, *apicontract.Operation, apicontract.Input) (json.RawMessage, error) {
		executed.Add(1)
		return json.RawMessage(`{"httpStatus":200,"data":{"items":[]}}`), nil
	}))
	_, key, err := store.CreateToken(TokenInput{Name: "plugin", Days: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, arguments := range []any{
		map[string]any{"path": map[string]any{}},
		map[string]any{"path": map[string]any{"roomId": "room-a"}, "unexpected": true},
	} {
		var reply struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		raw := mcpCall(context.Background(), s, key, "api_listRoomMods", arguments)
		if json.Unmarshal([]byte(raw), &reply) != nil || !reply.Result.IsError || len(reply.Result.Content) != 1 || !strings.HasPrefix(reply.Result.Content[0].Text, "AI_INVALID: ") {
			// If this fails after an SDK upgrade, its refusal text changed.
			t.Fatal("schema refusal is not typed", raw)
		}
	}
	if executed.Load() != 0 {
		t.Fatal("refused arguments reached the handler", executed.Load())
	}
	if raw := mcpCall(context.Background(), s, key, "api_listRoomMods", map[string]any{"path": map[string]any{"roomId": "room-a"}}); executed.Load() != 1 || strings.Contains(raw, "AI_INVALID") {
		t.Fatal("valid call changed", raw)
	}
}

func TestGenericFailureAfterDispatchStaysUnconfirmed(t *testing.T) {
	var s *Service
	var store *Store
	var writes atomic.Int32
	s, store = fixture(t, apiBackendFunc(func(context.Context, Principal, *apicontract.Operation, apicontract.Input) (json.RawMessage, error) {
		writes.Add(1)
		// The operation ran, but its receipt can no longer be stored.
		if e := store.db.Exec("ALTER TABLE " + store.callTable + " RENAME TO lost_receipts").Error; e != nil {
			t.Error(e)
		}
		return json.RawMessage(`{"httpStatus":204}`), nil
	}))
	s.ConfigureAPI(newGenericCatalog(t, ""))
	request := GenericInput{Actor: genericActor(ProfileGameManage), Mode: "run", Operation: "adjustNebula", RequestID: "post-dispatch-failure-001",
		Arguments: map[string]any{"path": map[string]any{"roomId": "room-test"}, "body": map[string]any{"count": 0}}}
	_, err := s.Generic(context.Background(), Principal{ID: "gateway-service"}, request)
	if writes.Load() != 1 || !errors.Is(err, ErrUncertain) || errors.Is(err, ErrInvalid) {
		t.Fatal("an executed write must not read as a rejection", writes.Load(), err)
	}
}
