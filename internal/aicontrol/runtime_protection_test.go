package aicontrol

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"dont/internal/apicontract"
)

func TestRuntimeProtectionMCPKeepsDuplicateKeysForValidation(t *testing.T) {
	calls := 0
	s, store := fixture(t, apiBackendFunc(func(context.Context, Principal, *apicontract.Operation, apicontract.Input) (json.RawMessage, error) {
		calls++
		return json.RawMessage(`{"httpStatus":200,"data":{}}`), nil
	}))
	catalog, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	s.ConfigureAPI(catalog)
	_, key, err := store.CreateToken(TokenInput{Name: "protection", Days: 1, Profile: ProfilePanelManage})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		tool, args string
	}{
		{"api_updateRoomRuntimeProtection", `{"path":{"roomId":"example"},"body":{"settingsRevision":"initial","autoRecover":false,"autoRecover":true,"restoreOnBoot":false,"alerts":false},"requestId":"example-duplicate-001"}`},
		{dispatchAPI, `{"operationId":"updateRoomRuntimeProtection","arguments":{},"arguments":{"path":{"roomId":"example"},"body":{"settingsRevision":"initial","autoRecover":true,"restoreOnBoot":false,"alerts":false},"requestId":"example-duplicate-002"}}`},
	} {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tc.tool + `","arguments":` + tc.args + `}}`
		req := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
		out := httptest.NewRecorder()
		s.MCP(out, req)
		if out.Code != 200 || !strings.Contains(out.Body.String(), ErrInvalid.Error()) || calls != 0 {
			t.Fatalf("MCP failed to reject duplicate keys for %s: %s, backend calls=%d", tc.tool, out.Body, calls)
		}
	}
}

func TestRuntimeProtectionMCPDiscoveryAndAuthorization(t *testing.T) {
	calls := 0
	s, _ := fixture(t, apiBackendFunc(func(_ context.Context, _ Principal, _ *apicontract.Operation, in apicontract.Input) (json.RawMessage, error) {
		calls++
		if in.Path["roomId"] != "example" {
			t.Fatalf("unauthorized room: %v", in.Path)
		}
		return json.RawMessage(`{"httpStatus":200,"data":{"roomId":"example","settingsRevision":"initial","autoRecover":false,"restoreOnBoot":false,"alerts":false,"worlds":[],"alertsActive":[]}}`), nil
	}))
	catalog, err := apicontract.Default()
	if err != nil {
		t.Fatal(err)
	}
	s.ConfigureAPI(catalog)
	panel := Principal{ID: "synthetic-panel", Profile: ProfilePanelManage, RoomIDs: []string{"example"}}
	for _, tc := range []struct {
		id, query, arguments string
		read                 bool
	}{
		{"getRoomRuntimeProtection", "查看运行保护", `{"path":{"roomId":"example"}}`, true},
		{"updateRoomRuntimeProtection", "开启崩服自动重启", `{"path":{"roomId":"example"},"body":{"settingsRevision":"initial","autoRecover":false,"restoreOnBoot":false,"alerts":false},"requestId":"example-settings-001"}`, false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			op, ok := catalog.Operation(tc.id)
			if !ok || !op.Callable() || op.Scope() != "roomId" || op.ExecutionPolicy().Profile != ProfilePanelManage {
				t.Fatal("missing room-scoped panel operation")
			}
			tool, ok := s.tool(op.ToolName())
			if !ok {
				t.Fatal("typed tool is unavailable")
			}
			annotations := s.mcpDefinition(tool).Annotations
			if annotations.ReadOnlyHint != tc.read || annotations.DestructiveHint == nil || *annotations.DestructiveHint == tc.read {
				t.Fatalf("unexpected MCP hints: %+v", annotations)
			}
			discovery, err := s.discoverFor(panel, json.RawMessage(`{"query":"`+tc.query+`","limit":3}`))
			if err != nil || !strings.Contains(string(discovery), op.ToolName()) {
				t.Fatalf("missing Chinese discovery: %s %v", discovery, err)
			}
			before := calls
			raw := json.RawMessage(tc.arguments)
			dispatch := json.RawMessage(`{"operationId":"` + tc.id + `","arguments":` + tc.arguments + `}`)
			for _, p := range []Principal{
				{ID: "reader", Profile: ProfileGameRead, RoomIDs: []string{"example"}},
				{ID: "manager", Profile: ProfileGameManage, RoomIDs: []string{"example"}},
				{ID: "other", Profile: ProfilePanelManage, RoomIDs: []string{"other"}},
			} {
				if p.Profile != ProfilePanelManage {
					items, err := s.discoverFor(p, json.RawMessage(`{"query":"`+tc.id+`","includeResultSchema":true}`))
					if err != nil || strings.Contains(string(items), tc.id) {
						t.Fatalf("forbidden discovery: %s %v", items, err)
					}
				}
				if _, err := s.Invoke(context.Background(), p, op.ToolName(), raw); !errors.Is(err, ErrDenied) {
					t.Fatalf("typed scope bypass: %v", err)
				}
				if _, err := s.dispatchMCP(context.Background(), p, dispatch); !errors.Is(err, ErrDenied) {
					t.Fatalf("dispatcher scope bypass: %v", err)
				}
			}
			if calls != before {
				t.Fatal("forbidden calls reached backend")
			}
			if !tc.read {
				for _, body := range []string{
					`{"autoRecover":true,"restoreOnBoot":false,"alerts":false}`,
					`{"settingsRevision":"","autoRecover":true,"restoreOnBoot":false,"alerts":false}`,
					`{"settingsRevision":"initial","autoRecover":true,"alerts":false}`,
					`{"settingsRevision":"initial","autoRecover":true,"restoreOnBoot":null,"alerts":false}`,
					`{"settingsRevision":"initial","autoRecover":true,"restoreOnBoot":true,"alerts":false,"readOnly":true}`,
					`{"settingsRevision":"initial","autoRecover":true,"restoreOnBoot":true,"alerts":false,"alerts":true}`,
				} {
					args := `{"path":{"roomId":"example"},"body":` + body + `,"requestId":"example-reject-001"}`
					if _, err := s.Invoke(context.Background(), panel, op.ToolName(), json.RawMessage(args)); !errors.Is(err, ErrInvalid) {
						t.Fatalf("typed invalid settings accepted: %s %v", args, err)
					}
					if _, err := s.dispatchMCP(context.Background(), panel, json.RawMessage(`{"operationId":"`+tc.id+`","arguments":`+args+`}`)); !errors.Is(err, ErrInvalid) {
						t.Fatalf("dispatcher invalid settings accepted: %s %v", args, err)
					}
				}
			}
			if result, err := s.dispatchMCP(context.Background(), panel, dispatch); err != nil || result.Status != "succeeded" || calls != before+1 {
				t.Fatalf("panel call failed: %v %v", result, err)
			}
		})
	}
}
