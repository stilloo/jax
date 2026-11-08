package contract

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestJSONRoundTrips(t *testing.T) {
	cases := []struct {
		value   any
		literal string
	}{
		{ForgeLandedReq{Repo: "/repo", Ref: "feature", Head: "abc", Base: "def"}, `{"repo":"/repo","ref":"feature","head":"abc","base":"def"}`},
		{ForgeLandedResp{State: "open", Head: "abc"}, `{"state":"open","head":"abc"}`},
		{ForgeChecksReq{Repo: "/repo", Ref: "17", Head: "abc"}, `{"repo":"/repo","ref":"17","head":"abc"}`},
		{ForgeChecksResp{State: "green", Detail: "no checks"}, `{"state":"green","detail":"no checks"}`},
		{ForgeVerdictReq{Repo: "/repo", Ref: "17", Head: "abc", Ticket: "T-1", SpecVersion: 2, Result: "pass", Text: "ready"}, `{"repo":"/repo","ref":"17","head":"abc","ticket":"T-1","spec_version":2,"result":"pass","text":"ready"}`},
		{CapabilitiesResp{Version, []string{"spawn", "status"}, false}, `{"contract":1,"ops":["spawn","status"],"hosts":false}`},
		{SpawnReq{"worker-1", "/repo", []string{"worker", "--headless"}, map[string]string{"KEY": "value"}, true}, `{"name":"worker-1","cwd":"/repo","argv":["worker","--headless"],"env":{"KEY":"value"},"headless":true}`},
		{CaptureReq{"h1", 20}, `{"handle":"h1","lines":20}`},
		{CaptureResp{"screen"}, `{"text":"screen"}`},
		{WaitReq{"h1", 40}, `{"handle":"h1","timeout_s":40}`},
		{WaitResp{true, 3}, `{"exited":true,"code":3}`},
		{SpawnResp{"h1"}, `{"handle":"h1"}`},
		{DoorbellReq{"h1", "T-1 assigned"}, `{"handle":"h1","text":"T-1 assigned"}`},
		{StopReq{"h1"}, `{"handle":"h1"}`},
		{StatusReq{"h1"}, `{"handle":"h1"}`},
		{StatusResp{StateIdle, "2026-11-05T00:00:00Z"}, `{"state":"idle","since":"2026-11-05T00:00:00Z"}`},
		{Error{"not_found", "unknown handle"}, `{"code":"not_found","message":"unknown handle"}`},
		{ErrorResp{Error{"not_found", "unknown handle"}}, `{"error":{"code":"not_found","message":"unknown handle"}}`},
	}
	for _, tc := range cases {
		t.Run(reflect.TypeOf(tc.value).Name(), func(t *testing.T) {
			got, err := json.Marshal(tc.value)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.literal {
				t.Fatalf("JSON = %s; want %s", got, tc.literal)
			}
			decoded := reflect.New(reflect.TypeOf(tc.value))
			if err := json.Unmarshal([]byte(tc.literal), decoded.Interface()); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded.Elem().Interface(), tc.value) {
				t.Fatalf("decoded = %#v; want %#v", decoded.Elem().Interface(), tc.value)
			}
		})
	}
}

func TestStateConstants(t *testing.T) {
	got := []string{StateWorking, StateIdle, StateBlocked, StateExited, StateUnknown, StateUnsupported}
	want := []string{"working", "idle", "blocked", "exited", "unknown", "unsupported"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("states = %v; want %v", got, want)
	}
	if Version != 1 {
		t.Fatalf("contract version = %d; want 1", Version)
	}
}
